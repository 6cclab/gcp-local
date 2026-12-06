package bigtable

import (
	"bytes"
	"database/sql"
	"strconv"
	"time"

	pb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const changeSchema = `
CREATE TABLE bt_changes (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	table_name TEXT NOT NULL,
	commit_time INTEGER NOT NULL,
	expire_time INTEGER NOT NULL,
	spec BLOB NOT NULL
);
CREATE INDEX bt_changes_table ON bt_changes(table_name, id);
CREATE INDEX bt_changes_expiry ON bt_changes(expire_time);
`

func (s *Service) changeSignal() <-chan struct{} {
	s.changeMu.Lock()
	defer s.changeMu.Unlock()
	if s.changed == nil {
		s.changed = make(chan struct{})
	}
	return s.changed
}

func (s *Service) signalChanges() {
	s.changeMu.Lock()
	defer s.changeMu.Unlock()
	if s.changed != nil {
		close(s.changed)
		s.changed = nil
	}
}

func (s *Service) recordChange(table string, key []byte, mutations []*pb.Mutation) error {
	if len(mutations) == 0 {
		return nil
	}
	if _, ok := parseTable(table); !ok {
		return nil
	}
	settings, err := s.tableSettings(table)
	if err != nil {
		return err
	}
	retention := settings.GetChangeStreamConfig().GetRetentionPeriod().AsDuration()
	if retention <= 0 {
		return nil
	}
	db, n, err := s.resourceDB(table)
	if err != nil {
		return err
	}
	now := s.opts.Now()
	change := &pb.ReadChangeStreamResponse_DataChange{
		Type: pb.ReadChangeStreamResponse_DataChange_USER, RowKey: key, CommitTimestamp: timestamppb.New(now),
		EstimatedLowWatermark: timestamppb.New(now), Done: true,
	}
	var cluster string
	if err := db.QueryRow(`SELECT name FROM bt_clusters WHERE substr(name,1,?)=? ORDER BY name LIMIT 1`,
		len(n.String()+"/clusters/"), n.String()+"/clusters/").Scan(&cluster); err == nil {
		_, change.SourceClusterId, _ = parseChild(cluster, "clusters")
	}
	for _, mutation := range mutations {
		m := mutation
		if m.GetSetCell().GetTimestampMicros() == -1 {
			m = proto.Clone(mutation).(*pb.Mutation)
			m.GetSetCell().TimestampMicros = now.Truncate(time.Millisecond).UnixMicro()
		}
		change.Chunks = append(change.Chunks, &pb.ReadChangeStreamResponse_MutationChunk{Mutation: m})
	}
	spec, err := proto.Marshal(change)
	if err != nil {
		return err
	}
	if _, err := db.Exec(`INSERT INTO bt_changes(table_name,commit_time,expire_time,spec) VALUES(?,?,?,?)`,
		table, now.UnixNano(), now.Add(retention).UnixNano(), spec); err != nil {
		return err
	}
	s.signalChanges()
	return nil
}

func (s *Service) changeDB(table string) (*sql.DB, error) {
	if _, ok := parseTable(table); !ok {
		return nil, status.Error(codes.InvalidArgument, "A table name is required.")
	}
	db, _, err := s.resourceDB(table)
	if err != nil {
		return nil, err
	}
	settings, err := s.tableSettings(table)
	if err != nil {
		return nil, err
	}
	if settings.GetChangeStreamConfig().GetRetentionPeriod().AsDuration() <= 0 {
		return nil, status.Error(codes.FailedPrecondition, "Change streams are disabled on this table.")
	}
	return db, nil
}

func (d *dataServer) GenerateInitialChangeStreamPartitions(r *pb.GenerateInitialChangeStreamPartitionsRequest, stream pb.Bigtable_GenerateInitialChangeStreamPartitionsServer) error {
	if _, err := d.s.changeDB(r.GetTableName()); err != nil {
		return err
	}
	return stream.Send(&pb.GenerateInitialChangeStreamPartitionsResponse{Partition: &pb.StreamPartition{RowRange: &pb.RowRange{}}})
}

func withinRange(key []byte, r *pb.RowRange) bool {
	switch bound := r.GetStartKey().(type) {
	case *pb.RowRange_StartKeyOpen:
		if bytes.Compare(key, bound.StartKeyOpen) <= 0 {
			return false
		}
	case *pb.RowRange_StartKeyClosed:
		if bytes.Compare(key, bound.StartKeyClosed) < 0 {
			return false
		}
	}
	switch bound := r.GetEndKey().(type) {
	case *pb.RowRange_EndKeyOpen:
		return bytes.Compare(key, bound.EndKeyOpen) < 0
	case *pb.RowRange_EndKeyClosed:
		return bytes.Compare(key, bound.EndKeyClosed) <= 0
	}
	return true
}

func (d *dataServer) ReadChangeStream(r *pb.ReadChangeStreamRequest, stream pb.Bigtable_ReadChangeStreamServer) error {
	db, err := d.s.changeDB(r.GetTableName())
	if err != nil {
		return err
	}
	partition := r.GetPartition()
	if partition == nil {
		partition = &pb.StreamPartition{RowRange: &pb.RowRange{}}
	}
	var cursor int64
	start := int64(-1 << 63)
	if time := r.GetStartTime(); time != nil {
		start = time.AsTime().UnixNano()
	}
	if tokens := r.GetContinuationTokens().GetTokens(); len(tokens) == 1 {
		cursor, err = strconv.ParseInt(tokens[0].GetToken(), 10, 64)
		if err != nil || cursor < 0 || !proto.Equal(tokens[0].GetPartition(), partition) {
			return status.Error(codes.InvalidArgument, "Invalid change stream continuation token.")
		}
	} else if len(tokens) > 1 {
		return status.Error(codes.InvalidArgument, "This stream has one partition.")
	}
	end := int64(1<<63 - 1)
	if time := r.GetEndTime(); time != nil {
		end = time.AsTime().UnixNano()
	}
	heartbeat := r.GetHeartbeatDuration().AsDuration()
	if heartbeat <= 0 {
		heartbeat = 5 * time.Second
	}
	lastSent := d.s.opts.Now()
	for {
		changed := d.s.changeSignal()
		now := d.s.opts.Now()
		batch, err := readChanges(db, r.GetTableName(), cursor, start, end, now.UnixNano())
		if err != nil {
			return err
		}
		for _, item := range batch {
			cursor = item.id
			if !withinRange(item.change.RowKey, partition.RowRange) {
				continue
			}
			item.change.Token = strconv.FormatInt(cursor, 10)
			if err := stream.Send(&pb.ReadChangeStreamResponse{StreamRecord: &pb.ReadChangeStreamResponse_DataChange_{DataChange: item.change}}); err != nil {
				return err
			}
			lastSent = now
		}
		if len(batch) == changeBatchSize {
			continue
		}
		if now.UnixNano() >= end {
			return nil
		}
		if now.Sub(lastSent) >= heartbeat {
			res := &pb.ReadChangeStreamResponse_Heartbeat{
				ContinuationToken:     &pb.StreamContinuationToken{Partition: partition, Token: strconv.FormatInt(cursor, 10)},
				EstimatedLowWatermark: timestamppb.New(now),
			}
			if err := stream.Send(&pb.ReadChangeStreamResponse{StreamRecord: &pb.ReadChangeStreamResponse_Heartbeat_{Heartbeat: res}}); err != nil {
				return err
			}
			lastSent = now
		}
		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case <-d.s.ctx.Done():
			return status.Error(codes.Unavailable, "Bigtable is stopping.")
		case <-changed:
			if _, err := d.s.changeDB(r.GetTableName()); err != nil {
				return err
			}
		}
	}
}

const changeBatchSize = 128

type changeRecord struct {
	id     int64
	change *pb.ReadChangeStreamResponse_DataChange
}

func readChanges(db *sql.DB, table string, cursor, start, end, now int64) ([]changeRecord, error) {
	rows, err := db.Query(`SELECT id,spec FROM bt_changes
		WHERE table_name=? AND id>? AND commit_time>=? AND commit_time<? AND expire_time>? ORDER BY id LIMIT ?`,
		table, cursor, start, end, now, changeBatchSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []changeRecord
	for rows.Next() {
		item := changeRecord{change: &pb.ReadChangeStreamResponse_DataChange{}}
		var raw []byte
		if err := rows.Scan(&item.id, &raw); err != nil {
			return nil, err
		}
		if err := proto.Unmarshal(raw, item.change); err != nil {
			return nil, err
		}
		item.change.Tiebreaker = int32(item.id)
		batch = append(batch, item)
	}
	return batch, rows.Err()
}
