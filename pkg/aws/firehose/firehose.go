// Package firehose emulates Amazon Data Firehose (awsJson 1.1). Records
// collect per delivery stream and are written to S3 as one object when the
// buffer reaches its size or interval, checked on the clock in Tick. Streams
// with other destination types are stored and described but not delivered.
//
// The package doesn't depend on S3: whoever wires the stack gives it an
// ObjectWriter. Until then a flush fails, the records stay buffered and the
// stream's description reports the failure, as AWS reports delivery errors.
package firehose

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"gcp-local/pkg/aws/awslocal"
	"gcp-local/pkg/aws/protocol"
)

// TargetPrefix is the X-Amz-Target prefix of Firehose.
const TargetPrefix = "Firehose_20150804"

const kinesisSource = "KinesisStreamAsSource"

// ObjectWriter stores a delivered batch as an S3 object.
type ObjectWriter interface {
	PutObject(ctx context.Context, account, region, bucket, key string, body []byte) error
}

var steps = []string{
	`CREATE TABLE firehose_streams (
		region TEXT NOT NULL,
		name TEXT NOT NULL,
		data TEXT NOT NULL,
		PRIMARY KEY (region, name)
	)`,
	`CREATE TABLE firehose_buffer (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		region TEXT NOT NULL,
		stream TEXT NOT NULL,
		ts INTEGER NOT NULL,
		data BLOB NOT NULL
	)`,
	`CREATE INDEX firehose_buffer_by_stream ON firehose_buffer (region, stream, id)`,
	`CREATE TABLE firehose_kinesis_checkpoints (
		region TEXT NOT NULL,
		stream TEXT NOT NULL,
		shard TEXT NOT NULL,
		sequence TEXT NOT NULL,
		drained BOOLEAN NOT NULL,
		PRIMARY KEY (region, stream, shard)
	)`,
}

type object = map[string]any

type destRec struct {
	ID string `json:"id"`
	// Key is the member of DestinationDescription that holds it, like
	// "ExtendedS3DestinationDescription".
	Key    string `json:"key"`
	Config object `json:"config"`
}

// failureType is the one DeliveryStreamFailureType that fits a delivery
// problem; AWS reports delivery errors to CloudWatch Logs, not in the stream
// description, so there is no S3-specific value.
const failureType = "UNKNOWN_ERROR"

type failure struct {
	Type    string `json:"type"`
	Details string `json:"details"`
}

type streamRec struct {
	ID         string            `json:"id,omitempty"`
	Type       string            `json:"type"`
	Version    int               `json:"version"`
	Created    int64             `json:"created"`
	Updated    int64             `json:"updated"`
	Dests      []destRec         `json:"dests"`
	Tags       map[string]string `json:"tags,omitempty"`
	Encryption object            `json:"encryption,omitempty"`
	Source     object            `json:"source,omitempty"`
	Failure    *failure          `json:"failure,omitempty"`
}

// Service is Firehose.
type Service struct {
	dbs   *awslocal.DBs
	state string
	now   func() time.Time
	table *protocol.Table

	mu      sync.Mutex
	writer  ObjectWriter
	kinesis KinesisReader
	tickMu  sync.Mutex
}

// Open opens the service's state.
func Open(stateDir string, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{dbs: awslocal.NewDBs(stateDir, "firehose", steps), state: stateDir, now: now, table: protocol.NewTable("firehose")}
	s.register()
	return s
}

// SetObjectWriter says where S3 deliveries go.
func (s *Service) SetObjectWriter(w ObjectWriter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writer = w
}

func (s *Service) objectWriter() ObjectWriter {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writer
}

// Close closes the databases.
func (s *Service) Close() error { return s.dbs.Close() }

// Table is the service's operations.
func (s *Service) Table() *protocol.Table { return s.table }

// Handler serves Firehose over awsJson 1.1.
func (s *Service) Handler() http.Handler {
	return protocol.JSONHandler(s.table, TargetPrefix, "1.1")
}

func (s *Service) db(account string) (*sql.DB, error) { return s.dbs.For(account) }

// --- errors ---

func notFound(name, account string) *protocol.Error {
	return protocol.Errorf(http.StatusBadRequest, "ResourceNotFoundException", "Firehose %s under account %s not found.", name, account)
}

func invalidArg(format string, args ...any) *protocol.Error {
	return protocol.Errorf(http.StatusBadRequest, "InvalidArgumentException", format, args...)
}

// --- storage ---

type querier interface {
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
}

type execer interface {
	ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
}

func getStream(ctx context.Context, q querier, region, name string) (streamRec, bool, error) {
	var data string
	var r streamRec
	err := q.QueryRowContext(ctx, `SELECT data FROM firehose_streams WHERE region = ? AND name = ?`, region, name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	if err != nil {
		return r, false, err
	}
	return r, true, json.Unmarshal([]byte(data), &r)
}

func putStream(ctx context.Context, q execer, region, name string, r streamRec) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `INSERT OR REPLACE INTO firehose_streams (region, name, data) VALUES (?, ?, ?)`, region, name, string(data))
	return err
}

func (s *Service) requireStream(ctx context.Context, q querier, account, region, name string) (streamRec, error) {
	r, ok, err := getStream(ctx, q, region, name)
	if err != nil {
		return r, err
	}
	if !ok {
		return r, notFound(name, account)
	}
	return r, nil
}

func streamARN(region, account, name string) string {
	return awslocal.MakeARN("firehose", region, account, "deliverystream/"+name)
}

var namePattern = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,64}$`)

func destKeyFor(configKey string) string {
	return strings.TrimSuffix(configKey, "Configuration") + "Description"
}

func str(o object, key string) string {
	s, _ := o[key].(string)
	return s
}

// s3Dest finds the destination this service delivers to.
func (r streamRec) s3Dest() (destRec, bool) {
	for _, d := range r.Dests {
		if d.Key == "ExtendedS3DestinationDescription" || d.Key == "S3DestinationDescription" {
			return d, true
		}
	}
	return destRec{}, false
}

func hintsOf(cfg object) Hints {
	h := Hints{SizeMB: DefaultSizeMB, IntervalSec: DefaultIntervalSec}
	if b, ok := cfg["BufferingHints"].(object); ok {
		if v, ok := b["SizeInMBs"].(float64); ok && v > 0 {
			h.SizeMB = int(v)
		}
		if v, ok := b["IntervalInSeconds"].(float64); ok && v >= 0 {
			h.IntervalSec = int(v)
		}
	}
	return h
}

// bucketName reads a bucket out of arn:aws:s3:::name.
func bucketName(arn string) string {
	a, err := awslocal.ParseARN(arn)
	if err != nil {
		return ""
	}
	name, _, _ := strings.Cut(a.Resource, "/")
	return name
}

// --- operations ---

type tagEntry struct {
	Key   string `json:"Key"`
	Value string `json:"Value"`
}

type nameIn struct {
	DeliveryStreamName string `json:"DeliveryStreamName"`
}

type empty struct{}

type describeIn struct {
	DeliveryStreamName string `json:"DeliveryStreamName"`
}

type describeOut struct {
	DeliveryStreamDescription object `json:"DeliveryStreamDescription"`
}

type listIn struct {
	Limit                            *int32 `json:"Limit"`
	DeliveryStreamType               string `json:"DeliveryStreamType"`
	ExclusiveStartDeliveryStreamName string `json:"ExclusiveStartDeliveryStreamName"`
}

type listOut struct {
	DeliveryStreamNames    []string `json:"DeliveryStreamNames"`
	HasMoreDeliveryStreams bool     `json:"HasMoreDeliveryStreams"`
}

type deleteIn struct {
	DeliveryStreamName string `json:"DeliveryStreamName"`
	AllowForceDelete   bool   `json:"AllowForceDelete"`
}

type recordIn struct {
	Data []byte `json:"Data"`
}

type putRecordIn struct {
	DeliveryStreamName string   `json:"DeliveryStreamName"`
	Record             recordIn `json:"Record"`
}

type putRecordOut struct {
	RecordID  string `json:"RecordId"`
	Encrypted bool   `json:"Encrypted"`
}

type putRecordBatchIn struct {
	DeliveryStreamName string     `json:"DeliveryStreamName"`
	Records            []recordIn `json:"Records"`
}

type batchEntry struct {
	RecordID string `json:"RecordId"`
}

type putRecordBatchOut struct {
	FailedPutCount   int          `json:"FailedPutCount"`
	Encrypted        bool         `json:"Encrypted"`
	RequestResponses []batchEntry `json:"RequestResponses"`
}

type tagIn struct {
	DeliveryStreamName string     `json:"DeliveryStreamName"`
	Tags               []tagEntry `json:"Tags"`
}

type untagIn struct {
	DeliveryStreamName string   `json:"DeliveryStreamName"`
	TagKeys            []string `json:"TagKeys"`
}

type listTagsIn struct {
	DeliveryStreamName   string `json:"DeliveryStreamName"`
	ExclusiveStartTagKey string `json:"ExclusiveStartTagKey"`
	Limit                *int32 `json:"Limit"`
}

type listTagsOut struct {
	Tags        []tagEntry `json:"Tags"`
	HasMoreTags bool       `json:"HasMoreTags"`
}

type encryptionIn struct {
	DeliveryStreamName                         string `json:"DeliveryStreamName"`
	DeliveryStreamEncryptionConfigurationInput object `json:"DeliveryStreamEncryptionConfigurationInput"`
}

type createOut struct {
	DeliveryStreamARN string `json:"DeliveryStreamARN"`
}

func (s *Service) register() {
	t := s.table
	protocol.Register(t, "CreateDeliveryStream", s.create)
	protocol.Register(t, "DescribeDeliveryStream", s.describe)
	protocol.Register(t, "ListDeliveryStreams", s.list)
	protocol.Register(t, "DeleteDeliveryStream", s.delete)
	protocol.Register(t, "UpdateDestination", s.updateDestination)
	protocol.Register(t, "PutRecord", s.putRecord)
	protocol.Register(t, "PutRecordBatch", s.putRecordBatch)
	protocol.Register(t, "TagDeliveryStream", s.tag)
	protocol.Register(t, "UntagDeliveryStream", s.untag)
	protocol.Register(t, "ListTagsForDeliveryStream", s.listTags)
	protocol.Register(t, "StartDeliveryStreamEncryption", s.startEncryption)
	protocol.Register(t, "StopDeliveryStreamEncryption", s.stopEncryption)
}

func (s *Service) create(ctx context.Context, in *object) (*createOut, error) {
	name := str(*in, "DeliveryStreamName")
	if !namePattern.MatchString(name) {
		return nil, invalidArg("1 validation error detected: Value '%s' at 'deliveryStreamName' failed to satisfy constraint: Member must satisfy regular expression pattern: [a-zA-Z0-9_.-]+", name)
	}
	typ := str(*in, "DeliveryStreamType")
	if typ == "" {
		typ = "DirectPut"
	}
	if typ != "DirectPut" && typ != kinesisSource && typ != "MSKAsSource" && typ != "DatabaseAsSource" {
		return nil, invalidArg("1 validation error detected: Value '%s' at 'deliveryStreamType' failed to satisfy constraint: Member must satisfy enum value set: [DirectPut, KinesisStreamAsSource, MSKAsSource, DatabaseAsSource]", typ)
	}
	c := protocol.CallerFrom(ctx)
	now := s.now()
	rec := streamRec{ID: uuid.NewString(), Type: typ, Version: 1, Created: now.UnixMilli(), Updated: now.UnixMilli()}
	keys := make([]string, 0, len(*in))
	for k := range *in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		cfg, isObj := (*in)[k].(object)
		switch {
		case strings.HasSuffix(k, "DestinationConfiguration") && isObj:
			rec.Dests = append(rec.Dests, destRec{ID: fmt.Sprintf("destinationId-%09d", len(rec.Dests)+1), Key: destKeyFor(k), Config: cfg})
		case k == "KinesisStreamSourceConfiguration" && isObj:
			rec.Source = object{"KinesisStreamSourceDescription": withTimestamp(cfg, now)}
		case k == "MSKSourceConfiguration" && isObj:
			rec.Source = object{"MSKSourceDescription": withTimestamp(cfg, now)}
		case k == "DeliveryStreamEncryptionConfigurationInput" && isObj:
			rec.Encryption = encryptionOf("ENABLED", cfg)
		}
	}
	if len(rec.Dests) == 0 {
		return nil, invalidArg("A destination configuration is required, like ExtendedS3DestinationConfiguration.")
	}
	if typ == kinesisSource && rec.Source == nil {
		return nil, invalidArg("KinesisStreamSourceConfiguration is required for a KinesisStreamAsSource stream.")
	}
	if tags, ok := (*in)["Tags"].([]any); ok {
		rec.Tags = map[string]string{}
		for _, t := range tags {
			if m, ok := t.(object); ok {
				rec.Tags[str(m, "Key")] = str(m, "Value")
			}
		}
	}
	var checkpoints map[string]string
	if reader := s.kinesisReader(); typ == kinesisSource && reader != nil {
		var err error
		checkpoints, err = latestKinesisCheckpoints(ctx, reader, rec)
		if err != nil {
			return nil, err
		}
	}
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, ok, err := getStream(ctx, tx, c.Region, name); err != nil {
		return nil, err
	} else if ok {
		return nil, protocol.Errorf(http.StatusBadRequest, "ResourceInUseException", "Firehose %s under accountId %s already exists", name, c.Account)
	}
	for shard, sequence := range checkpoints {
		if err := saveCheckpoint(ctx, tx, c.Region, name, shard, sequence, false); err != nil {
			return nil, err
		}
	}
	if err := putStream(ctx, tx, c.Region, name, rec); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &createOut{DeliveryStreamARN: streamARN(c.Region, c.Account, name)}, nil
}

func withTimestamp(cfg object, now time.Time) object {
	out := object{}
	for k, v := range cfg {
		out[k] = v
	}
	out["DeliveryStartTimestamp"] = float64(now.Unix())
	return out
}

func encryptionOf(status string, cfg object) object {
	out := object{"Status": status}
	if v := str(cfg, "KeyType"); v != "" {
		out["KeyType"] = v
	}
	if v := str(cfg, "KeyARN"); v != "" {
		out["KeyARN"] = v
	}
	return out
}

func copyObject(o object) object {
	out := make(object, len(o))
	for k, v := range o {
		out[k] = v
	}
	return out
}

// describeDest is a destination as DescribeDeliveryStream returns it: what
// was sent, plus the defaults AWS fills in.
func describeDest(d destRec) object {
	cfg := copyObject(d.Config)
	// Destinations that stage through S3 take it as S3Configuration and
	// describe it as S3DestinationDescription.
	if v, ok := cfg["S3Configuration"]; ok {
		delete(cfg, "S3Configuration")
		cfg["S3DestinationDescription"] = v
	}
	delete(cfg, "Password")
	if d.Key == "ExtendedS3DestinationDescription" || d.Key == "S3DestinationDescription" {
		h := hintsOf(d.Config)
		cfg["BufferingHints"] = object{"SizeInMBs": float64(h.SizeMB), "IntervalInSeconds": float64(h.IntervalSec)}
		setDefault(cfg, "CompressionFormat", "UNCOMPRESSED")
		setDefault(cfg, "EncryptionConfiguration", object{"NoEncryptionConfig": "NoEncryption"})
		setDefault(cfg, "CloudWatchLoggingOptions", object{"Enabled": false})
		if d.Key == "ExtendedS3DestinationDescription" {
			setDefault(cfg, "S3BackupMode", "Disabled")
			setDefault(cfg, "ProcessingConfiguration", object{"Enabled": false, "Processors": []any{}})
			setDefault(cfg, "DataFormatConversionConfiguration", object{"Enabled": false})
		}
	}
	return object{"DestinationId": d.ID, d.Key: cfg}
}

func setDefault(o object, key string, v any) {
	if _, ok := o[key]; !ok && v != nil {
		o[key] = v
	}
}

func (s *Service) describeStream(c protocol.Caller, name string, r streamRec) object {
	dests := make([]object, len(r.Dests))
	for i, d := range r.Dests {
		dests[i] = describeDest(d)
	}
	enc := r.Encryption
	if enc == nil {
		enc = object{"Status": "DISABLED"}
	}
	d := object{
		"DeliveryStreamName": name, "DeliveryStreamARN": streamARN(c.Region, c.Account, name),
		// Creation is instant here, so Terraform never waits for ACTIVE.
		"DeliveryStreamStatus": "ACTIVE", "DeliveryStreamType": r.Type, "VersionId": strconv.Itoa(r.Version),
		"CreateTimestamp": protocol.At(time.UnixMilli(r.Created)), "LastUpdateTimestamp": protocol.At(time.UnixMilli(r.Updated)),
		"Destinations": dests, "HasMoreDestinations": false, "DeliveryStreamEncryptionConfiguration": enc,
	}
	if r.Source != nil {
		d["Source"] = r.Source
	}
	if r.Failure != nil {
		d["FailureDescription"] = object{"Type": r.Failure.Type, "Details": r.Failure.Details}
	}
	return d
}

func (s *Service) describe(ctx context.Context, in *describeIn) (*describeOut, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	r, err := s.requireStream(ctx, db, c.Account, c.Region, in.DeliveryStreamName)
	if err != nil {
		return nil, err
	}
	return &describeOut{DeliveryStreamDescription: s.describeStream(c, in.DeliveryStreamName, r)}, nil
}

func (s *Service) list(ctx context.Context, in *listIn) (*listOut, error) {
	limit := 10
	if in.Limit != nil {
		if *in.Limit < 1 || *in.Limit > 10000 {
			return nil, invalidArg("1 validation error detected: Value '%d' at 'limit' failed to satisfy constraint: Member must have value less than or equal to 10000 and greater than or equal to 1", *in.Limit)
		}
		limit = int(*in.Limit)
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT name, data FROM firehose_streams WHERE region = ? AND name > ? ORDER BY name`, c.Region, in.ExclusiveStartDeliveryStreamName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &listOut{DeliveryStreamNames: []string{}}
	for rows.Next() {
		var name, data string
		var r streamRec
		if err := rows.Scan(&name, &data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(data), &r); err != nil {
			return nil, err
		}
		if in.DeliveryStreamType != "" && r.Type != in.DeliveryStreamType {
			continue
		}
		if len(out.DeliveryStreamNames) == limit {
			out.HasMoreDeliveryStreams = true
			break
		}
		out.DeliveryStreamNames = append(out.DeliveryStreamNames, name)
	}
	return out, rows.Err()
}

func (s *Service) delete(ctx context.Context, in *deleteIn) (*empty, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := s.requireStream(ctx, tx, c.Account, c.Region, in.DeliveryStreamName); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM firehose_streams WHERE region = ? AND name = ?`, c.Region, in.DeliveryStreamName); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM firehose_buffer WHERE region = ? AND stream = ?`, c.Region, in.DeliveryStreamName); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM firehose_kinesis_checkpoints WHERE region = ? AND stream = ?`, c.Region, in.DeliveryStreamName); err != nil {
		return nil, err
	}
	return nil, tx.Commit()
}

func (s *Service) updateDestination(ctx context.Context, in *object) (*empty, error) {
	name := str(*in, "DeliveryStreamName")
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	r, err := s.requireStream(ctx, tx, c.Account, c.Region, name)
	if err != nil {
		return nil, err
	}
	if v := str(*in, "CurrentDeliveryStreamVersionId"); v != strconv.Itoa(r.Version) {
		return nil, protocol.Errorf(http.StatusBadRequest, "ConcurrentModificationException",
			"Could not update the destination of %s: version id %q isn't the current version %d.", name, v, r.Version)
	}
	id := str(*in, "DestinationId")
	idx := -1
	for i, d := range r.Dests {
		if d.ID == id {
			idx = i
		}
	}
	if idx < 0 {
		return nil, invalidArg("Destination %s doesn't exist on %s.", id, name)
	}
	merged := false
	for k, v := range *in {
		upd, isObj := v.(object)
		if !strings.HasSuffix(k, "DestinationUpdate") || !isObj {
			continue
		}
		if want := strings.TrimSuffix(k, "Update") + "Description"; want != r.Dests[idx].Key {
			return nil, invalidArg("%s doesn't match the destination type of %s.", k, name)
		}
		cfg := copyObject(r.Dests[idx].Config)
		for field, val := range upd {
			cfg[field] = val
		}
		r.Dests[idx].Config = cfg
		merged = true
	}
	if !merged {
		return nil, invalidArg("An update for the destination is required, like ExtendedS3DestinationUpdate.")
	}
	r.Version++
	r.Updated = s.now().UnixMilli()
	if err := putStream(ctx, tx, c.Region, name, r); err != nil {
		return nil, err
	}
	return nil, tx.Commit()
}

// --- records ---

const (
	maxRecordBytes  = 1000 << 10
	maxBatchRecords = 500
)

func (s *Service) putRecord(ctx context.Context, in *putRecordIn) (*putRecordOut, error) {
	c := protocol.CallerFrom(ctx)
	enc, err := s.add(ctx, c.Account, c.Region, in.DeliveryStreamName, [][]byte{in.Record.Data})
	if err != nil {
		return nil, err
	}
	return &putRecordOut{RecordID: recordID(), Encrypted: enc}, nil
}

func (s *Service) putRecordBatch(ctx context.Context, in *putRecordBatchIn) (*putRecordBatchOut, error) {
	if len(in.Records) < 1 || len(in.Records) > maxBatchRecords {
		return nil, invalidArg("1 validation error detected: Value at 'records' failed to satisfy constraint: Member must have length less than or equal to %d and greater than or equal to 1", maxBatchRecords)
	}
	c := protocol.CallerFrom(ctx)
	data := make([][]byte, len(in.Records))
	for i, r := range in.Records {
		data[i] = r.Data
	}
	enc, err := s.add(ctx, c.Account, c.Region, in.DeliveryStreamName, data)
	if err != nil {
		return nil, err
	}
	out := &putRecordBatchOut{Encrypted: enc, RequestResponses: make([]batchEntry, len(data))}
	for i := range data {
		out.RequestResponses[i] = batchEntry{recordID()}
	}
	return out, nil
}

func recordID() string { return strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "") }

// add buffers records. A stream with no S3 destination takes the records and
// drops them: nothing here can deliver them.
func (s *Service) add(ctx context.Context, account, region, name string, records [][]byte) (encrypted bool, err error) {
	for _, d := range records {
		if len(d) == 0 {
			return false, invalidArg("1 validation error detected: Value at 'record.data' failed to satisfy constraint: Member must have length greater than or equal to 1")
		}
		if len(d) > maxRecordBytes {
			return false, invalidArg("A record can't be larger than 1000 KiB.")
		}
	}
	db, err := s.db(account)
	if err != nil {
		return false, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	r, err := s.requireStream(ctx, tx, account, region, name)
	if err != nil {
		return false, err
	}
	if r.Type == kinesisSource {
		return false, invalidArg("Direct puts are unavailable for a KinesisStreamAsSource delivery stream.")
	}
	if _, ok := r.s3Dest(); ok {
		now := s.now().UnixMilli()
		for _, d := range records {
			if err := bufferRecord(ctx, tx, region, name, now, d); err != nil {
				return false, err
			}
		}
	}
	return r.Encryption != nil && r.Encryption["Status"] == "ENABLED", tx.Commit()
}

// Receive takes records sent to a delivery stream ARN: an EventBridge target
// or a CloudWatch Logs subscription filter.
func (s *Service) Receive(ctx context.Context, arn string, m awslocal.Message) error {
	a, err := awslocal.ParseARN(arn)
	if err != nil {
		return err
	}
	name, ok := strings.CutPrefix(a.Resource, "deliverystream/")
	if !ok {
		return fmt.Errorf("can't deliver to %s: it isn't a delivery stream ARN", arn)
	}
	_, err = s.add(ctx, a.Account, a.Region, name, [][]byte{m.Body})
	return err
}

// --- tags and encryption ---

func (s *Service) edit(ctx context.Context, name string, f func(r *streamRec)) error {
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	r, err := s.requireStream(ctx, tx, c.Account, c.Region, name)
	if err != nil {
		return err
	}
	f(&r)
	if err := putStream(ctx, tx, c.Region, name, r); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) tag(ctx context.Context, in *tagIn) (*empty, error) {
	return nil, s.edit(ctx, in.DeliveryStreamName, func(r *streamRec) {
		if r.Tags == nil {
			r.Tags = map[string]string{}
		}
		for _, t := range in.Tags {
			r.Tags[t.Key] = t.Value
		}
	})
}

func (s *Service) untag(ctx context.Context, in *untagIn) (*empty, error) {
	return nil, s.edit(ctx, in.DeliveryStreamName, func(r *streamRec) {
		for _, k := range in.TagKeys {
			delete(r.Tags, k)
		}
	})
}

func (s *Service) listTags(ctx context.Context, in *listTagsIn) (*listTagsOut, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	r, err := s.requireStream(ctx, db, c.Account, c.Region, in.DeliveryStreamName)
	if err != nil {
		return nil, err
	}
	limit := 50
	if in.Limit != nil && *in.Limit > 0 {
		limit = int(*in.Limit)
	}
	keys := make([]string, 0, len(r.Tags))
	for k := range r.Tags {
		if k > in.ExclusiveStartTagKey {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := &listTagsOut{Tags: []tagEntry{}}
	for _, k := range keys {
		if len(out.Tags) == limit {
			out.HasMoreTags = true
			break
		}
		out.Tags = append(out.Tags, tagEntry{k, r.Tags[k]})
	}
	return out, nil
}

func (s *Service) startEncryption(ctx context.Context, in *encryptionIn) (*empty, error) {
	return nil, s.edit(ctx, in.DeliveryStreamName, func(r *streamRec) {
		r.Encryption = encryptionOf("ENABLED", in.DeliveryStreamEncryptionConfigurationInput)
	})
}

func (s *Service) stopEncryption(ctx context.Context, in *nameIn) (*empty, error) {
	return nil, s.edit(ctx, in.DeliveryStreamName, func(r *streamRec) {
		keep := object{"Status": "DISABLED"}
		if r.Encryption != nil {
			for _, k := range []string{"KeyType", "KeyARN"} {
				if v, ok := r.Encryption[k]; ok {
					keep[k] = v
				}
			}
		}
		r.Encryption = keep
	})
}

// --- delivery ---

type bufferStats struct {
	region, stream string
	Buffered
}

// Tick reads Kinesis sources and writes out the buffers that are due.
func (s *Service) Tick(ctx context.Context) {
	s.tickMu.Lock()
	defer s.tickMu.Unlock()
	reader := s.kinesisReader()
	now := s.now()
	accounts, _ := awslocal.ListAccounts(s.state)
	for _, account := range accounts {
		db, err := s.db(account)
		if err != nil {
			continue
		}
		if reader != nil {
			pollKinesisSources(ctx, reader, db)
		}
		rows, err := db.QueryContext(ctx, `SELECT region, stream, COUNT(*), SUM(LENGTH(data)), MIN(ts) FROM firehose_buffer GROUP BY region, stream`)
		if err != nil {
			continue
		}
		var all []bufferStats
		for rows.Next() {
			var b bufferStats
			var oldest int64
			if rows.Scan(&b.region, &b.stream, &b.Records, &b.Bytes, &oldest) == nil {
				b.Oldest = time.UnixMilli(oldest)
				all = append(all, b)
			}
		}
		rows.Close()
		for _, b := range all {
			r, ok, err := getStream(ctx, db, b.region, b.stream)
			if err != nil || !ok {
				continue
			}
			dest, ok := r.s3Dest()
			if !ok || !FlushDue(b.Buffered, hintsOf(dest.Config), now) {
				continue
			}
			s.flush(ctx, db, account, b.region, b.stream, r, dest)
		}
	}
}

// flush writes every buffered record of a stream as one object. If that
// fails, the records stay and the stream reports why.
func (s *Service) flush(ctx context.Context, db *sql.DB, account, region, name string, r streamRec, dest destRec) {
	rows, err := db.QueryContext(ctx, `SELECT id, data FROM firehose_buffer WHERE region = ? AND stream = ? ORDER BY id`, region, name)
	if err != nil {
		return
	}
	var body bytes.Buffer
	var lastID int64
	for rows.Next() {
		var id int64
		var data []byte
		if rows.Scan(&id, &data) == nil {
			body.Write(data)
			lastID = id
		}
	}
	rows.Close()
	if lastID == 0 {
		return
	}

	fail := s.deliver(ctx, account, region, name, r, dest, body.Bytes())
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	if fail == nil {
		if _, err := tx.ExecContext(ctx, `DELETE FROM firehose_buffer WHERE region = ? AND stream = ? AND id <= ?`, region, name, lastID); err != nil {
			return
		}
	}
	// Only the failure changes, so a concurrent UpdateDestination isn't lost.
	cur, ok, err := getStream(ctx, tx, region, name)
	if err != nil || !ok {
		return
	}
	if (fail == nil) != (cur.Failure == nil) || (fail != nil && *fail != *cur.Failure) {
		cur.Failure = fail
		if putStream(ctx, tx, region, name, cur) != nil {
			return
		}
	}
	tx.Commit()
}

func (s *Service) deliver(ctx context.Context, account, region, name string, r streamRec, dest destRec, body []byte) *failure {
	w := s.objectWriter()
	if w == nil {
		return &failure{failureType, "aws-local isn't serving S3 yet, so the records stay buffered until it does."}
	}
	bucket := bucketName(str(dest.Config, "BucketARN"))
	if bucket == "" {
		return &failure{failureType, fmt.Sprintf("BucketARN %q isn't a bucket ARN like arn:aws:s3:::my-bucket.", str(dest.Config, "BucketARN"))}
	}
	ext := str(dest.Config, "FileExtension")
	switch str(dest.Config, "CompressionFormat") {
	case "", "UNCOMPRESSED":
	case "GZIP":
		var z bytes.Buffer
		zw := gzip.NewWriter(&z)
		zw.Write(body)
		zw.Close()
		body = z.Bytes()
		if ext == "" {
			ext = ".gz"
		}
	default:
		return &failure{failureType, fmt.Sprintf("aws-local can't write %s compression; use UNCOMPRESSED or GZIP.", str(dest.Config, "CompressionFormat"))}
	}
	key := ObjectKey(str(dest.Config, "Prefix"), name, r.Version, s.now(), uuid.NewString(), ext)
	if err := w.PutObject(ctx, account, region, bucket, key, body); err != nil {
		return &failure{failureType, err.Error()}
	}
	return nil
}
