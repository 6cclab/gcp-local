package kinesis

import (
	"context"
	"database/sql"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const maxRecordBytes = 1 << 20

type recordInput struct {
	Data                          []byte
	PartitionKey, ExplicitHashKey string
}

type putInput struct {
	streamRef
	recordInput
	SequenceNumberForOrdering string
}

type putBatchInput struct {
	streamRef
	Records []recordInput
}

type iteratorInput struct {
	streamRef
	ShardId, ShardIteratorType, StartingSequenceNumber string
	Timestamp                                          *protocol.Time
}

type recordsInput struct {
	StreamARN, ShardIterator string
	Limit                    *int
}

func (s *Service) registerRecords() {
	streamOp(s, "PutRecord", refOf[*putInput], true, s.putRecord, func(ctx context.Context, l location, in *putInput, _ object) {
		s.recordMetrics(ctx, l, 1, len(in.Data))
	})
	streamOp(s, "PutRecords", refOf[*putBatchInput], true, s.putRecords, s.batchMetrics)
	streamOp(s, "GetShardIterator", refOf[*iteratorInput], false, s.getIterator)
	protocol.Register(s.table, "GetRecords", s.getRecords)
}

func put(ctx context.Context, tx *sql.Tx, l location, st *stream, in recordInput, now int64) (object, error) {
	if n := utf8.RuneCountInString(in.PartitionKey); n < 1 || n > 256 {
		return nil, invalid("PartitionKey must be between 1 and 256 characters.")
	}
	if in.Data == nil || len(in.Data)+len(in.PartitionKey) > maxRecordBytes {
		return nil, invalid("The data and partition key must not exceed %d bytes.", maxRecordBytes)
	}
	hash, err := partitionHash(in.PartitionKey, in.ExplicitHashKey)
	if err != nil {
		return nil, err
	}
	sh := routingShard(st.Shards, hash)
	if st.Mode == "PROVISIONED" {
		window, ok := sh.WriteWindow.take(now, len(in.Data)+len(in.PartitionKey))
		if !ok {
			return nil, apiError("ProvisionedThroughputExceededException",
				"Rate exceeded for shard %s in stream %s under account %s.", sh.ID, l.Name, l.Account)
		}
		sh.WriteWindow = window
	}
	next := sh.Last + 1
	_, err = tx.ExecContext(ctx, `INSERT INTO kinesis_records VALUES (?,?,?,?,?,COALESCE(?, zeroblob(0)),?)`,
		st.ID, sh.ID, next, now, in.PartitionKey, in.Data, st.encryption())
	if err != nil {
		return nil, err
	}
	sh.Last = next
	return object{"ShardId": sh.ID, "SequenceNumber": sequence(next)}, nil
}

func (s *Service) putRecord(ctx context.Context, tx *sql.Tx, l location, st *stream, in *putInput) (*object, error) {
	if in.SequenceNumberForOrdering != "" {
		if _, err := parseSequence(in.SequenceNumberForOrdering); err != nil {
			return nil, err
		}
	}
	if err := s.useKey(ctx, l, st, "kms:GenerateDataKey"); err != nil {
		return nil, err
	}
	out, err := put(ctx, tx, l, st, in.recordInput, s.now().UnixMilli())
	if err != nil {
		return nil, err
	}
	out["EncryptionType"] = st.encryption()
	return &out, nil
}

func (s *Service) putRecords(ctx context.Context, tx *sql.Tx, l location, st *stream, in *putBatchInput) (*object, error) {
	if len(in.Records) < 1 || len(in.Records) > 500 {
		return nil, invalid("Records must contain between 1 and 500 entries.")
	}
	if err := s.useKey(ctx, l, st, "kms:GenerateDataKey"); err != nil {
		return nil, err
	}
	total := 0
	for _, rec := range in.Records {
		total += len(rec.Data) + len(rec.PartitionKey)
	}
	if total > 10<<20 {
		return nil, invalid("The total size of the records exceeds the maximum allowed size.")
	}
	now := s.now().UnixMilli()
	records := make([]object, 0, len(in.Records))
	failed := 0
	for _, rec := range in.Records {
		out, err := put(ctx, tx, l, st, rec, now)
		if err != nil {
			var api *protocol.Error
			if !errors.As(err, &api) {
				return nil, err
			}
			failed++
			out = object{"ErrorCode": api.Code, "ErrorMessage": api.Message}
		}
		records = append(records, out)
	}
	return result(object{"Records": records, "FailedRecordCount": failed, "EncryptionType": st.encryption()}), nil
}

func iteratorPosition(sh shard, in *iteratorInput) (int64, *int64, error) {
	switch in.ShardIteratorType {
	case "TRIM_HORIZON":
		return 0, nil, nil
	case "LATEST":
		return sh.Last, nil, nil
	case "AT_SEQUENCE_NUMBER", "AFTER_SEQUENCE_NUMBER":
		n, err := parseSequence(in.StartingSequenceNumber)
		if err == nil && n > max(1, sh.Last) {
			err = invalid("Invalid sequence number: %s", in.StartingSequenceNumber)
		}
		if in.ShardIteratorType == "AT_SEQUENCE_NUMBER" {
			n--
		}
		return n, nil, err
	case "AT_TIMESTAMP":
		if in.Timestamp == nil {
			return 0, nil, invalid("Timestamp is required for AT_TIMESTAMP.")
		}
		timestamp := in.Timestamp.UnixMilli()
		return 0, &timestamp, nil
	default:
		return 0, nil, invalid("Invalid shard iterator type: %s", in.ShardIteratorType)
	}
}

func (s *Service) getIterator(_ context.Context, _ *sql.Tx, l location, st *stream, in *iteratorInput) (*object, error) {
	i := shardIndex(st.Shards, in.ShardId)
	if i < 0 {
		return nil, apiError("ResourceNotFoundException", "Shard %s in stream %s under account %s does not exist.", in.ShardId, l.Name, l.Account)
	}
	seq, ts, err := iteratorPosition(st.Shards[i], in)
	if err != nil {
		return nil, err
	}
	c := cursor{Kind: "ShardIterator", Location: l, StreamID: st.ID, After: in.ShardId, Seq: seq, Timestamp: ts}
	return result(object{"ShardIterator": s.next(c, iteratorLifetime)}), nil
}

func (s *Service) getRecords(ctx context.Context, in *recordsInput) (*object, error) {
	c, err := s.cursor(ctx, in.ShardIterator, "ShardIterator")
	if err != nil {
		return nil, err
	}
	if in.StreamARN != "" && in.StreamARN != c.Location.arn() {
		return nil, invalid("The shard iterator does not belong to the specified stream.")
	}
	limit, err := pageLimit(in.Limit, 10000, 10000)
	if err != nil {
		return nil, err
	}
	var out object
	err = s.transaction(ctx, c.Location.Account, func(tx *sql.Tx) error {
		st, err := load(ctx, tx, c.Location)
		if err != nil {
			return err
		}
		if c.StreamID != st.ID {
			return missing(c.Location)
		}
		if err := s.useKey(ctx, c.Location, st, "kms:Decrypt"); err != nil {
			return err
		}
		idx := shardIndex(st.Shards, c.After)
		records, more, lastArrival, err := readRecords(ctx, tx, &c, limit)
		if err != nil {
			return err
		}
		lag := int64(0)
		if more {
			lag = max(0, s.now().UnixMilli()-lastArrival)
		}
		out = object{"Records": records, "MillisBehindLatest": lag}
		if st.Shards[idx].Closed != nil && !more {
			out["ChildShards"] = children(st.Shards, c.After)
		} else {
			out["NextShardIterator"] = s.next(c, iteratorLifetime)
		}
		return nil
	})
	return &out, err
}

func readRecords(ctx context.Context, tx *sql.Tx, c *cursor, limit int) ([]object, bool, int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT seq, arrived, partition_key, data, encryption
 FROM kinesis_records WHERE stream_id=? AND shard_id=? AND seq>? AND (? IS NULL OR arrived>=?)
 ORDER BY seq LIMIT ?`, c.StreamID, c.After, c.Seq, c.Timestamp, c.Timestamp, limit+1)
	if err != nil {
		return nil, false, 0, err
	}
	defer rows.Close()
	var arrived int64
	records := []object{}
	size := 0
	for rows.Next() {
		var seq int64
		var ts int64
		var key, encryption string
		var data []byte
		if err := rows.Scan(&seq, &ts, &key, &data, &encryption); err != nil {
			return nil, false, 0, err
		}
		if data == nil {
			data = []byte{}
		}
		size += len(data) + len(key)
		if len(records) == limit || size > 10<<20 {
			return records, true, arrived, nil
		}
		records = append(records, object{"SequenceNumber": sequence(seq), "PartitionKey": key,
			"Data": data, "EncryptionType": encryption, "ApproximateArrivalTimestamp": protocol.At(time.UnixMilli(ts))})
		c.Seq, arrived = seq, ts
	}
	return records, false, arrived, rows.Err()
}

func children(shards []shard, parent string) []object {
	out := []object{}
	for _, sh := range shards {
		if sh.Parent == parent || sh.Adjacent == parent {
			parents := []string{sh.Parent}
			if sh.Adjacent != "" {
				parents = append(parents, sh.Adjacent)
			}
			out = append(out, object{"ShardId": sh.ID, "HashKeyRange": sh.hashRange(), "ParentShards": parents})
		}
	}
	return out
}

func (s *Service) batchMetrics(ctx context.Context, l location, in *putBatchInput, out object) {
	bytes, count := 0, 0
	for i, r := range out["Records"].([]object) {
		if r["ErrorCode"] == nil {
			count++
			bytes += len(in.Records[i].Data)
		}
	}
	s.recordMetrics(ctx, l, count, bytes)
}

func (s *Service) recordMetrics(ctx context.Context, l location, count, bytes int) {
	if s.metricSink == nil || count == 0 {
		return
	}
	dims := map[string]string{"StreamName": l.Name}
	now := s.now()
	_ = s.metricSink.EmitMetrics(context.WithoutCancel(ctx), l.Account, l.Region,
		awslocal.Metric{Namespace: "AWS/Kinesis", Name: "IncomingRecords", Unit: "Count", Dimensions: dims, Timestamp: now, Value: float64(count)},
		awslocal.Metric{Namespace: "AWS/Kinesis", Name: "IncomingBytes", Unit: "Bytes", Dimensions: dims, Timestamp: now, Value: float64(bytes)},
	)
}
