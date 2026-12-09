// Package lambda implements the Lambda control plane and invokes functions through the Runtime Interface Emulator.
// Streaming invocations run behind a Runtime API that aws-local hosts (runtimeapi.go), so output is live.
package lambda

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/logs"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/aws/sqs"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/local"
)

type LogWriter interface {
	Write(context.Context, string, string, string, string, []logs.Event) error
}
type QueueSource interface {
	ReceiveBatch(context.Context, string, int, time.Duration) ([]sqs.QueueMessage, error)
	DeleteBatch(context.Context, string, []string) error
}
type StreamSource interface {
	CallStreams(context.Context, string, []byte) ([]byte, error)
}
type KinesisSource interface {
	Call(context.Context, string, []byte) ([]byte, error)
	LatestSequence(ctx context.Context, streamARN, shardID string) (string, error)
}
type ObjectReader interface {
	GetObject(context.Context, string, string, string, string, string) ([]byte, error)
}

type Options struct {
	ExecutionCredentials ExecutionCredentials
	MappingAuthorization func(context.Context, string, string, string, string, []string) error
	Runtime              containers.Runtime
	Now                  func() time.Time
	Endpoint             func() string
	Random               io.Reader // nil uses crypto/rand
	Logs                 LogWriter
	Queues               QueueSource
	Streams              StreamSource
	Kinesis              KinesisSource
	Objects              ObjectReader
}

type Service struct {
	destinationTargets *awslocal.Targets
	metricSink         awslocal.MetricSink
	concurrencyMu      sync.Mutex
	running            map[functionRef]int
	opts               Options
	stateDir, stateKey string
	dbs                *awslocal.DBs
	table              *protocol.Table
	pool               containers.Pool
	mu                 sync.Mutex
	closing            bool
	active             sync.WaitGroup
	pollMu             sync.Mutex
	cursors            map[string]*streamCursor
	runners            sync.Map
}

var steps = []string{
	`CREATE TABLE lambda_resources (
  region TEXT NOT NULL,
  kind TEXT NOT NULL,
  owner TEXT NOT NULL,
  id TEXT NOT NULL,
  data TEXT NOT NULL,
  PRIMARY KEY(region, kind, owner, id)
 )`,
	`CREATE INDEX lambda_url_targets ON lambda_resources(id) WHERE kind='url-target'`,
}

func Open(stateDir string, opts Options) (*Service, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Random == nil {
		opts.Random = rand.Reader
	}
	if opts.Runtime == nil {
		opts.Runtime = &containers.Docker{}
	}
	s := &Service{opts: opts, stateDir: stateDir, stateKey: local.StateKey(stateDir),
		dbs: awslocal.NewDBs(stateDir, "lambda", steps), table: protocol.NewTable("lambda"),
		pool: containers.Pool{Runtime: opts.Runtime}, cursors: map[string]*streamCursor{}}
	s.stopContainers() // The control plane can run with Docker offline.
	for _, r := range routes {
		protocol.Register(s.table, r.operation, func(ctx context.Context, in *input) (*doc, error) {
			out, err := s.call(ctx, r.operation, in.fields)
			if out == nil {
				out = doc{}
			}
			return &out, err
		})
	}
	return s, nil
}

func (s *Service) Table() *protocol.Table { return s.table }

func (s *Service) stopContainers() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return s.opts.Runtime.StopAll(ctx, s.labels())
}

func (s *Service) labels() map[string]string {
	return map[string]string{containers.LabelState: s.stateKey, containers.LabelKind: "lambda"}
}

func (s *Service) Close() error {
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	s.active.Wait()
	// Docker can be absent on a control-plane-only run.
	var err error
	played := false
	s.runners.Range(func(_, _ any) bool { played = true; return false })
	if played {
		err = s.stopContainers()
	}
	return errors.Join(err, s.dbs.Close())
}

func (s *Service) begin() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return false
	}
	s.active.Add(1)
	return true
}

// Lambda configuration has nested objects the control plane preserves verbatim.
type input struct{ fields doc }

func (in *input) UnmarshalJSON(data []byte) error {
	if err := json.Unmarshal(data, &in.fields); err != nil {
		return err
	}
	if in.fields == nil {
		return fmt.Errorf("expected a JSON object")
	}
	return nil
}

type doc map[string]any

func (d doc) str(key string) string { v, _ := d[key].(string); return v }
func (d doc) integer(key string) int {
	switch v := d[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	}
	return 0
}
func (d doc) obj(key string) doc {
	switch v := d[key].(type) {
	case doc:
		return v
	case map[string]any:
		return doc(v)
	}
	return nil
}

func (d doc) merge(src doc, omit ...string) {
	copy := maps.Clone(src)
	for _, k := range omit {
		delete(copy, k)
	}
	maps.Copy(d, copy)
}

type resourceDB interface {
	Exec(string, ...any) (sql.Result, error)
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
}

type store struct {
	db     resourceDB
	region string
}

func (s *Service) store(c protocol.Caller) (store, error) {
	db, err := s.dbs.For(c.Account)
	return store{db, c.Region}, err
}

func (s store) transaction(ctx context.Context, write func(store) (doc, error)) (doc, error) {
	tx, err := s.db.(*sql.DB).BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	out, err := write(store{tx, s.region})
	if err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

func (s store) transactionOnly(ctx context.Context, write func(store) error) error {
	_, err := s.transaction(ctx, func(tx store) (doc, error) { return nil, write(tx) })
	return err
}

func (s store) get(kind, owner, id string) (doc, error) {
	var data []byte
	err := s.db.QueryRow(`SELECT data FROM lambda_resources WHERE region=? AND kind=? AND owner=? AND id=?`, s.region, kind, owner, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, missing("Resource not found: " + id)
	}
	if err != nil {
		return nil, err
	}
	var d doc
	err = json.Unmarshal(data, &d)
	return d, err
}

func (s store) put(kind, owner, id string, d doc) error {
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT OR REPLACE INTO lambda_resources VALUES (?,?,?,?,?)`, s.region, kind, owner, id, data)
	return err
}

func (s store) remove(kind, owner, id string) error {
	_, err := s.db.Exec(`DELETE FROM lambda_resources WHERE region=? AND kind=? AND owner=? AND id=?`, s.region, kind, owner, id)
	return err
}

func (s store) list(kind string, owner *string) ([]doc, error) {
	query := `SELECT data FROM lambda_resources WHERE region=? AND kind=?`
	args := []any{s.region, kind}
	if owner != nil {
		query += " AND owner=?"
		args = append(args, *owner)
	}
	rows, err := s.db.Query(query+" ORDER BY owner,id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []doc{}
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var item doc
		if err := json.Unmarshal(data, &item); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func page(in doc, key string, all []doc) (doc, error) {
	start := 0
	if marker := in.str("Marker"); marker != "" {
		var err error
		start, err = strconv.Atoi(marker)
		if err != nil || start < 0 || start > len(all) {
			return nil, invalid("Invalid pagination marker.")
		}
	}
	n := in.integer("MaxItems")
	if n <= 0 || n > 50 {
		n = 50
	}
	end := start + min(n, len(all)-start)
	out := doc{key: all[start:end]}
	if end < len(all) {
		out["NextMarker"] = fmt.Sprint(end)
	}
	return out, nil
}

func invalid(message string, args ...any) error {
	return protocol.Errorf(http.StatusBadRequest, "InvalidParameterValueException", message, args...)
}
func missing(message string) error {
	return protocol.NotFound("ResourceNotFoundException", "%s", message)
}
func conflict(message string) error {
	return protocol.Conflict("ResourceConflictException", "%s", message)
}
func isMissing(err error) bool { return err != nil && protocol.AsError(err).Status == 404 }

func revision() string          { return protocol.RequestID() }
func sortedKeys(d doc) []string { return slices.Sorted(maps.Keys(d)) }
