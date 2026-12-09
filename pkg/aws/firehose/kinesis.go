package firehose

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// KinesisReader invokes the source stream's operations, and gives a shard's
// newest sequence number (where a delivery stream created now starts).
type KinesisReader interface {
	Call(context.Context, string, []byte) ([]byte, error)
	LatestSequence(ctx context.Context, streamARN, shardID string) (string, error)
}

func (s *Service) SetKinesisReader(reader KinesisReader) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kinesis = reader
}

func (s *Service) kinesisReader() KinesisReader {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.kinesis
}

type kinesisSourceReader struct {
	reader KinesisReader
	arn    string
}

func (s *Service) kinesisContext(ctx context.Context, reader KinesisReader, rec streamRec, account, region, name string) (context.Context, kinesisSourceReader, error) {
	source, _ := rec.Source["KinesisStreamSourceDescription"].(object)
	arn := str(source, "KinesisStreamARN")
	a, err := awslocal.ParseARN(arn)
	if err != nil || a.Service != "kinesis" {
		return ctx, kinesisSourceReader{}, invalidArg("Invalid Kinesis stream ARN %q.", arn)
	}
	s.mu.Lock()
	targets := s.targets
	s.mu.Unlock()
	if targets != nil {
		message := awslocal.Message{Source: streamARN(region, account, name), RoleARN: str(source, "RoleARN")}
		for _, action := range []string{"kinesis:ListShards", "kinesis:GetShardIterator", "kinesis:GetRecords"} {
			message.Action = action
			if err := targets.Authorize(ctx, arn, message); err != nil {
				return ctx, kinesisSourceReader{}, err
			}
		}
	}
	ctx = protocol.WithCaller(ctx, protocol.Caller{Account: a.Account, Region: a.Region, AccessKey: a.Account})
	return ctx, kinesisSourceReader{reader, arn}, nil
}

func (s kinesisSourceReader) call(ctx context.Context, op string, req object, out any) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	data, err := s.reader.Call(ctx, op, body)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func (s kinesisSourceReader) shards(ctx context.Context) ([]string, error) {
	req := object{"StreamARN": s.arn}
	var shards []string
	for {
		var page struct {
			Shards    []struct{ ShardId string }
			NextToken string
		}
		if err := s.call(ctx, "ListShards", req, &page); err != nil {
			return nil, err
		}
		for _, shard := range page.Shards {
			shards = append(shards, shard.ShardId)
		}
		if page.NextToken == "" {
			return shards, nil
		}
		req = object{"NextToken": page.NextToken}
	}
}

func (s *Service) latestKinesisCheckpoints(ctx context.Context, reader KinesisReader, rec streamRec, account, region, name string) (map[string]string, error) {
	ctx, source, err := s.kinesisContext(ctx, reader, rec, account, region, name)
	if err != nil {
		return nil, err
	}
	shards, err := source.shards(ctx)
	if err != nil {
		return nil, err
	}
	checkpoints := make(map[string]string, len(shards))
	for _, shard := range shards {
		seq, err := reader.LatestSequence(ctx, source.arn, shard)
		if err != nil {
			return nil, err
		}
		checkpoints[shard] = seq
	}
	return checkpoints, nil
}

func (s *Service) pollKinesisSources(ctx context.Context, reader KinesisReader, db *sql.DB, account string) {
	streams, err := kinesisStreams(ctx, db)
	if err != nil {
		log.Printf("firehose: list Kinesis sources: %v", err)
		return
	}
	for _, stream := range streams {
		if err := s.pollKinesis(ctx, reader, db, account, stream.region, stream.name); err != nil {
			log.Printf("firehose: poll Kinesis source for %s/%s: %v", stream.region, stream.name, err)
		}
	}
}

type deliveryStreamKey struct{ region, name string }

func kinesisStreams(ctx context.Context, db *sql.DB) ([]deliveryStreamKey, error) {
	rows, err := db.QueryContext(ctx, `SELECT region, name FROM firehose_streams WHERE json_extract(data, '$.type') = ?`, kinesisSource)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var streams []deliveryStreamKey
	for rows.Next() {
		var stream deliveryStreamKey
		if err := rows.Scan(&stream.region, &stream.name); err != nil {
			return nil, err
		}
		streams = append(streams, stream)
	}
	return streams, rows.Err()
}

func (s *Service) pollKinesis(ctx context.Context, reader KinesisReader, db *sql.DB, account, region, name string) error {
	rec, ok, err := getStream(ctx, db, region, name)
	if err != nil || !ok || rec.Type != kinesisSource {
		return err
	}
	if len(rec.activeDestinations()) == 0 {
		return nil
	}
	ctx, source, err := s.kinesisContext(ctx, reader, rec, account, region, name)
	if err != nil {
		return err
	}
	shards, err := source.shards(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, shard := range shards {
		if err := pollKinesisShard(ctx, source, db, region, name, shard, rec); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

type kinesisCheckpoint struct {
	sequence string
	drained  bool
}

func getCheckpoint(ctx context.Context, q querier, region, name, shard string) (kinesisCheckpoint, error) {
	var checkpoint kinesisCheckpoint
	err := q.QueryRowContext(ctx, `SELECT sequence, drained FROM firehose_kinesis_checkpoints
		WHERE region = ? AND stream = ? AND shard = ?`, region, name, shard).Scan(&checkpoint.sequence, &checkpoint.drained)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return checkpoint, err
}

func pollKinesisShard(ctx context.Context, source kinesisSourceReader, db *sql.DB, region, name, shard string, rec streamRec) error {
	checkpoint, err := getCheckpoint(ctx, db, region, name, shard)
	if err != nil || checkpoint.drained {
		return err
	}
	sequence := checkpoint.sequence
	req := object{"StreamARN": source.arn, "ShardId": shard, "ShardIteratorType": "TRIM_HORIZON"}
	switch {
	case sequence != "" && sequence != "0":
		req["ShardIteratorType"], req["StartingSequenceNumber"] = "AFTER_SEQUENCE_NUMBER", sequence
	case sequence == "":
		// New shards and streams without a creation checkpoint start at creation time.
		req["ShardIteratorType"], req["Timestamp"] = "AT_TIMESTAMP", protocol.At(time.UnixMilli(rec.Created))
	}
	var iter struct{ ShardIterator string }
	if err := source.call(ctx, "GetShardIterator", req, &iter); err != nil {
		return err
	}
	var batch struct {
		Records           []json.RawMessage
		NextShardIterator string
	}
	if err := source.call(ctx, "GetRecords", object{"ShardIterator": iter.ShardIterator}, &batch); err != nil {
		return err
	}
	drained := batch.NextShardIterator == ""
	if len(batch.Records) == 0 && !drained {
		return nil
	}

	// Kinesis shares the account database, so finish its reads before taking
	// the write lock. Recheck the stream and checkpoint under that lock.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, ok, err := getStream(ctx, tx, region, name)
	if err != nil || !ok || current.ID != rec.ID {
		return err
	}
	latest, err := getCheckpoint(ctx, tx, region, name, shard)
	if err != nil || latest != checkpoint {
		return err
	}
	for _, raw := range batch.Records {
		record, err := decodeKinesisRecord(raw)
		if err != nil {
			return err
		}
		if err := bufferRecord(ctx, tx, region, name, record.Arrival.UnixMilli(), record.Data, recordID()); err != nil {
			return err
		}
		sequence = record.SequenceNumber
	}
	if err := saveCheckpoint(ctx, tx, region, name, shard, sequence, drained); err != nil {
		return err
	}
	return tx.Commit()
}

type kinesisRecord struct {
	SequenceNumber string
	Data           []byte
	Arrival        protocol.Time `json:"ApproximateArrivalTimestamp"`
}

func decodeKinesisRecord(raw []byte) (kinesisRecord, error) {
	var rec kinesisRecord
	err := json.Unmarshal(raw, &rec)
	return rec, err
}

func bufferRecord(ctx context.Context, tx *sql.Tx, region, name string, ts int64, data []byte, id string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO firehose_buffer (region, stream, ts, data, record_id) VALUES (?, ?, ?, COALESCE(?, zeroblob(0)), ?)`, region, name, ts, data, id)
	return err
}

func saveCheckpoint(ctx context.Context, tx *sql.Tx, region, name, shard, sequence string, drained bool) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO firehose_kinesis_checkpoints (region, stream, shard, sequence, drained)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT (region, stream, shard) DO UPDATE SET sequence = excluded.sequence, drained = excluded.drained`,
		region, name, shard, sequence, drained)
	return err
}
