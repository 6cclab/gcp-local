package firehose

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
)

func (d destRec) s3Config() object {
	switch d.Key {
	case "ExtendedS3DestinationDescription", "S3DestinationDescription":
		return d.Config
	case "RedshiftDestinationDescription":
		cfg, _ := d.Config["S3Configuration"].(object)
		return cfg
	default:
		return nil
	}
}

func (d destRec) endpoint() bool {
	return d.Key == httpDestination || d.Key == splunkDestination
}

func (d destRec) backupConfig() object {
	if cfg := d.s3Config(); cfg != nil {
		return cfg
	}
	for _, key := range []string{"S3Configuration", "S3BackupConfiguration"} {
		if cfg, ok := d.Config[key].(object); ok {
			return cfg
		}
	}
	return nil
}

func (r streamRec) activeDestinations() []destRec {
	var out []destRec
	for _, d := range r.Dests {
		if d.endpoint() || d.s3Config() != nil || processorOf(d).arn != "" {
			out = append(out, d)
		}
	}
	return out
}

func (d destRec) hints() Hints {
	if cfg := d.s3Config(); cfg != nil {
		return hintsOf(cfg)
	}
	hints := hintsOf(d.Config)
	if d.Key == splunkDestination {
		buffer, _ := d.Config["BufferingHints"].(object)
		if _, ok := buffer["IntervalInSeconds"]; !ok {
			hints.IntervalSec = 60
		}
	}
	if d.Key == httpDestination {
		hints.SizeMB = min(64, max(1, hints.SizeMB))
		hints.IntervalSec = min(900, max(60, hints.IntervalSec))
	}
	return hints
}

func (d destRec) validate() error {
	if d.Key != httpDestination {
		return nil
	}
	hints, _ := d.Config["BufferingHints"].(object)
	for _, field := range []struct {
		name     string
		min, max float64
	}{{"SizeInMBs", 1, 64}, {"IntervalInSeconds", 60, 900}} {
		if value, ok := hints[field.name]; ok {
			n, numeric := value.(float64)
			if !numeric || n < field.min || n > field.max || n != float64(int(n)) {
				return invalidArg("BufferingHints.%s must be an integer between %.0f and %.0f.", field.name, field.min, field.max)
			}
		}
	}
	return nil
}

func (d destRec) retryDuration() time.Duration {
	options, _ := d.Config["RetryOptions"].(object)
	if seconds, ok := options["DurationInSeconds"].(float64); ok {
		return time.Duration(max(0, seconds)) * time.Second
	}
	return 300 * time.Second
}

type deliveryBatch struct {
	ID           string
	StreamID     string
	Version      int
	Dest         destRec
	Created      int64
	Records      []bufferedRecord
	Failed       []failedRecord
	Transform    bool
	Partition    bool
	Waiting      bool
	FirstAttempt *int64
	RequestTime  int64
	NextAttempt  int64
	Attempts     int
	Delivered    bool
	Error        string
	// AckID is the Splunk indexer acknowledgment the batch is waiting for,
	// and AckDeadline when to give up on it, in milliseconds on the service
	// clock.
	AckID       *int64
	AckDeadline int64
}

func joinRecords(records []bufferedRecord) []byte {
	var body bytes.Buffer
	for _, record := range records {
		body.Write(record.Data)
	}
	return body.Bytes()
}

func enqueueBatches(ctx context.Context, db *sql.DB, stats bufferStats, r streamRec, now time.Time) error {
	dests := r.activeDestinations()
	if len(dests) == 0 {
		return nil
	}
	// A delivery stream normally has one destination. Share the input batch
	// if a configuration has multiple destinations.
	first := dests[0]
	hints := first.hints()
	size, interval := int64(hints.SizeMB)<<20, hints.IntervalSec
	processor := processorOf(first)
	if processor.arn != "" {
		size, interval = processor.bytes, processor.interval
	}
	if stats.Bytes < size && now.Sub(stats.Oldest) < time.Duration(interval)*time.Second {
		return nil
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, ok, err := getStream(ctx, tx, stats.region, stats.stream)
	if err != nil || !ok || current.ID != r.ID || current.Version != r.Version {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, ts, data, record_id FROM firehose_buffer
		WHERE region = ? AND stream = ? ORDER BY id`, stats.region, stats.stream)
	if err != nil {
		return err
	}
	var lastID, total int64
	var records []bufferedRecord
	for rows.Next() {
		var id int64
		var record bufferedRecord
		if err := rows.Scan(&id, &record.Arrival, &record.Data, &record.ID); err != nil {
			rows.Close()
			return err
		}
		if (first.endpoint() || processor.arn != "") && len(records) != 0 && total+int64(len(record.Data)) > size {
			break
		}
		if record.ID == "" {
			record.ID = recordID()
		}
		total += int64(len(record.Data))
		lastID = id
		records = append(records, record)
	}
	rows.Close()
	if err := rows.Err(); err != nil || lastID == 0 {
		return err
	}
	for _, dest := range dests {
		batchRecords, failed := records, []failedRecord(nil)
		if dest.dynamicPartitioning() {
			batchRecords, failed = processingOf(dest).splitRecords(records)
		}
		batch := deliveryBatch{
			ID: uuid.NewString(), StreamID: r.ID, Version: r.Version, Dest: dest, Created: now.UnixMilli(),
			Records: batchRecords, Failed: failed, Transform: processorOf(dest).arn != "", Partition: dest.dynamicPartitioning(),
		}
		payload, err := json.Marshal(batch)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO firehose_delivery (id, region, stream, data) VALUES (?, ?, ?, ?)`,
			batch.ID, stats.region, stats.stream, payload); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM firehose_buffer WHERE region = ? AND stream = ? AND id <= ?`,
		stats.region, stats.stream, lastID); err != nil {
		return err
	}
	return tx.Commit()
}

type pendingDelivery struct {
	region, stream string
	deliveryBatch
}

func pendingDeliveries(ctx context.Context, db *sql.DB) ([]pendingDelivery, error) {
	rows, err := db.QueryContext(ctx, `SELECT region, stream, data FROM firehose_delivery ORDER BY rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []pendingDelivery
	for rows.Next() {
		var job pendingDelivery
		var data []byte
		if err := rows.Scan(&job.region, &job.stream, &data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &job.deliveryBatch); err != nil {
			return nil, err
		}
		all = append(all, job)
	}
	return all, rows.Err()
}

func (s *Service) runDeliveries(ctx context.Context, db *sql.DB, account string) error {
	jobs, err := pendingDeliveries(ctx, db)
	if err != nil {
		return err
	}
	for i := range jobs {
		job := &jobs[i]
		if job.Transform {
			s.transform(ctx, &job.deliveryBatch, streamARN(job.region, account, job.stream), job.region, processorOf(job.Dest).arn, processorOf(job.Dest).role, str(job.Dest.Config, "RoleARN"))
			job.Transform = false
			job.Waiting = true
			if err := saveDelivery(ctx, db, job); err != nil {
				return err
			}
		}
		if job.Partition {
			s.partition(&job.deliveryBatch)
			job.Partition = false
			if err := saveDelivery(ctx, db, job); err != nil {
				return err
			}
		}
		if len(job.Failed) == 0 {
			continue
		}
		if fail := s.writeFailed(ctx, account, job, job.Dest.backupConfig(), "processing-failed", job.Failed); fail != nil {
			if err := finishDeliveryTick(ctx, db, job, false, fail); err != nil {
				return err
			}
			job.ID = ""
			continue
		}
		job.Failed = nil
		if err := saveDelivery(ctx, db, job); err != nil {
			return err
		}
	}

	for i := range jobs {
		job := &jobs[i]
		if job.ID == "" {
			continue
		}
		if job.Waiting {
			due, err := prepareTransformed(ctx, db, jobs[i:], s.now())
			if err != nil {
				return err
			}
			if !due {
				continue
			}
		}
		done, fail := s.runDelivery(ctx, db, account, job)
		if err := finishDeliveryTick(ctx, db, job, done, fail); err != nil {
			return err
		}
	}
	return nil
}

func saveDelivery(ctx context.Context, q execer, job *pendingDelivery) error {
	payload, err := json.Marshal(job.deliveryBatch)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `UPDATE firehose_delivery SET data = ? WHERE id = ?`, payload, job.ID)
	return err
}

// prepareTransformed combines completed processor batches when the
// destination's separate buffering threshold is reached.
func prepareTransformed(ctx context.Context, db *sql.DB, jobs []pendingDelivery, now time.Time) (bool, error) {
	job := &jobs[0]
	hints := job.Dest.hints()
	size := int64(hints.SizeMB) << 20
	count := len(job.Records)
	var total int64
	for _, record := range job.Records {
		total += int64(len(record.Data))
	}
	due := count == 0 || job.Dest.s3Config() == nil && !job.Dest.endpoint()
	var merged []*pendingDelivery
	for i := 1; i < len(jobs) && !due && total < size; i++ {
		next := &jobs[i]
		if !next.Waiting || next.ID == "" || next.StreamID != job.StreamID || next.Version != job.Version || next.Dest.ID != job.Dest.ID {
			continue
		}
		var extra int64
		for _, record := range next.Records {
			extra += int64(len(record.Data))
		}
		if extra > 0 && total+extra > size {
			due = true
			break
		}
		if extra == 0 {
			continue
		}
		merged = append(merged, next)
		total += extra
		count += len(next.Records)
	}
	if !due && !FlushDue(Buffered{Records: count, Bytes: total, Oldest: time.UnixMilli(job.Records[0].Arrival)}, hints, now) {
		return false, nil
	}
	job.Waiting = false
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	for _, next := range merged {
		job.Records = append(job.Records, next.Records...)
		if _, err := tx.ExecContext(ctx, `DELETE FROM firehose_delivery WHERE id = ?`, next.ID); err != nil {
			return false, err
		}
	}
	if err := saveDelivery(ctx, tx, job); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	for _, next := range merged {
		next.ID = ""
	}
	return true, nil
}

func (s *Service) runDelivery(ctx context.Context, db *sql.DB, account string, job *pendingDelivery) (bool, *failure) {
	backup := job.Dest.backupConfig()
	if len(job.Records) == 0 {
		return true, nil
	}
	if cfg := job.Dest.s3Config(); cfg != nil {
		fail := s.writeBatch(ctx, account, job, cfg)
		return fail == nil, fail
	}
	if !job.Dest.endpoint() {
		return true, nil
	}

	now := s.now().UnixMilli()
	retry := func(err error) {
		if job.FirstAttempt == nil {
			failedAt := now
			job.FirstAttempt = &failedAt
		}
		job.Error = err.Error()
		job.NextAttempt = s.now().Add(time.Second).UnixMilli()
	}
	if job.AckID != nil && !job.Delivered {
		acked, err := pollSplunkAck(ctx, &job.deliveryBatch)
		switch {
		case err == nil && acked:
			job.Delivered, job.AckID = true, nil
			if err := saveDelivery(ctx, db, job); err != nil {
				return false, &failure{failureType, err.Error()}
			}
		case now >= job.AckDeadline:
			// AWS sends the batch again when no acknowledgment arrives in time.
			job.AckID = nil
			retry(fmt.Errorf("Splunk HEC didn't acknowledge the batch within %d seconds", int(ackTimeout(job.Dest.Config).Seconds())))
		default:
			if err := saveDelivery(ctx, db, job); err != nil {
				return false, &failure{failureType, err.Error()}
			}
			return false, nil
		}
	}
	if !job.Delivered && job.AckID == nil && (job.FirstAttempt == nil || now < *job.FirstAttempt+job.Dest.retryDuration().Milliseconds()) {
		if now < job.NextAttempt {
			return false, &failure{failureType, job.Error}
		}
		if job.Attempts == 0 {
			job.RequestTime = now
		}
		job.Attempts++
		err := sendEndpoint(ctx, streamARN(job.region, account, job.stream), &job.deliveryBatch)
		switch {
		case err != nil:
			retry(err)
			if s.now().UnixMilli() < *job.FirstAttempt+job.Dest.retryDuration().Milliseconds() {
				return false, &failure{failureType, job.Error}
			}
		case job.AckID != nil:
			job.AckDeadline = now + ackTimeout(job.Dest.Config).Milliseconds()
			if err := saveDelivery(ctx, db, job); err != nil {
				return false, &failure{failureType, err.Error()}
			}
			return false, nil
		default:
			job.Delivered = true
			if err := saveDelivery(ctx, db, job); err != nil {
				return false, &failure{failureType, err.Error()}
			}
		}
	}

	if !job.Delivered {
		kind, code := "http-endpoint-failed", "HttpEndpoint.DeliveryFailed"
		if job.Dest.Key == splunkDestination {
			kind, code = "splunk-failed", "Splunk.DeliveryFailed"
		}
		failed := make([]failedRecord, 0, len(job.Records))
		for _, record := range job.Records {
			failed = append(failed, failedRecord{
				Attempts: job.Attempts, Arrival: record.Arrival, Ended: now,
				Code: code, Message: job.Error, Data: record.Data,
			})
		}
		if fail := s.writeFailed(ctx, account, job, backup, kind, failed); fail != nil {
			return false, fail
		}
	}
	switch str(job.Dest.Config, "S3BackupMode") {
	case "AllData", "AllEvents":
		if fail := s.writeS3(ctx, account, job, backup, str(backup, "Prefix"), joinRecords(job.Records), writeOptions{}); fail != nil {
			return false, fail
		}
	}
	return true, nil
}

func finishDeliveryTick(ctx context.Context, db *sql.DB, job *pendingDelivery, done bool, fail *failure) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if done {
		if _, err := tx.ExecContext(ctx, `DELETE FROM firehose_delivery WHERE id = ?`, job.ID); err != nil {
			return err
		}
	} else if err := saveDelivery(ctx, tx, job); err != nil {
		return err
	}
	r, ok, err := getStream(ctx, tx, job.region, job.stream)
	if err != nil {
		return err
	}
	if ok && r.ID == job.StreamID && ((fail == nil) != (r.Failure == nil) || fail != nil && *fail != *r.Failure) {
		r.Failure = fail
		if err := putStream(ctx, tx, job.region, job.stream, r); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Service) writeFailed(ctx context.Context, account string, job *pendingDelivery, cfg object, kind string, records []failedRecord) *failure {
	var body bytes.Buffer
	encoder := json.NewEncoder(&body)
	for _, record := range records {
		if err := encoder.Encode(record); err != nil {
			return &failure{failureType, err.Error()}
		}
	}
	prefix := str(cfg, "ErrorOutputPrefix")
	if prefix == "" {
		prefix = kind + "/"
	} else {
		prefix = strings.ReplaceAll(prefix, "!{firehose:error-output-type}", kind)
	}
	return s.writeS3(ctx, account, job, cfg, prefix, body.Bytes(), writeOptions{})
}

// writeBatch writes a batch to its S3 destination: one object, or one per
// partition when dynamic partitioning is on, converted to Parquet when format
// conversion is on.
func (s *Service) writeBatch(ctx context.Context, account string, job *pendingDelivery, cfg object) *failure {
	prefixes, groups := []string{str(cfg, "Prefix")}, map[string][]bufferedRecord{str(cfg, "Prefix"): job.Records}
	partitioned := job.Dest.dynamicPartitioning()
	if partitioned {
		prefixes, groups = partitionGroups(job.Records)
	}
	conversion := conversionOf(job.Dest)
	for _, prefix := range prefixes {
		records := groups[prefix]
		options := writeOptions{partitioned: partitioned}
		body := joinRecords(records)
		if conversion.enabled {
			converted, failed, err := convertRecords(conversion, records)
			if err != nil {
				return &failure{failureType, err.Error()}
			}
			if len(failed) > 0 {
				if fail := s.writeFailed(ctx, account, job, cfg, "format-conversion-failed", failed); fail != nil {
					return fail
				}
			}
			if converted == nil {
				continue
			}
			body, options.raw, options.ext = converted, true, conversion.extension()
		}
		if fail := s.writeS3(ctx, account, job, cfg, prefix, body, options); fail != nil {
			return fail
		}
	}
	return nil
}

type writeOptions struct {
	// partitioned says the prefix is already a full custom prefix, so no date
	// folders are added to it.
	partitioned bool
	// raw says the body has its own compression, so CompressionFormat is
	// ignored.
	raw bool
	ext string
}

func (s *Service) writeS3(ctx context.Context, account string, job *pendingDelivery, cfg object, prefix string, body []byte, options writeOptions) *failure {
	w := s.objectWriter()
	if w == nil {
		return &failure{failureType, "aws-local isn't serving S3 yet, so the records stay buffered until it does."}
	}
	bucket := bucketName(str(cfg, "BucketARN"))
	if bucket == "" {
		return &failure{failureType, fmt.Sprintf("BucketARN %q isn't a bucket ARN like arn:aws:s3:::my-bucket.", str(cfg, "BucketARN"))}
	}
	ext := str(cfg, "FileExtension")
	if ext == "" {
		ext = options.ext
	}
	format := str(cfg, "CompressionFormat")
	if options.raw {
		format = ""
	}
	switch format {
	case "", "UNCOMPRESSED":
	case "GZIP":
		body = gzipBody(body)
		if ext == "" {
			ext = ".gz"
		}
	default:
		return &failure{failureType, fmt.Sprintf("aws-local can't write %s compression; use UNCOMPRESSED or GZIP.", str(cfg, "CompressionFormat"))}
	}
	key := ObjectKey(prefix, job.stream, job.Version, time.UnixMilli(job.Created), job.ID, ext)
	if options.partitioned {
		key = PartitionedObjectKey(prefix, job.stream, job.Version, time.UnixMilli(job.Created), job.ID, ext)
	}
	s.mu.Lock()
	targets := s.targets
	s.mu.Unlock()
	if targets != nil {
		message := awslocal.Message{Source: streamARN(job.region, account, job.stream), RoleARN: str(cfg, "RoleARN")}
		if err := targets.Authorize(ctx, "arn:aws:s3:::"+bucket+"/"+key, message); err != nil {
			return &failure{failureType, err.Error()}
		}
	}
	if err := w.PutObject(ctx, account, job.region, bucket, key, body); err != nil {
		return &failure{failureType, err.Error()}
	}
	return nil
}

func logDeliveryError(err error) {
	if err != nil {
		slog.Error("Firehose delivery failed", "error", err)
	}
}
