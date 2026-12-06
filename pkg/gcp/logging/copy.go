package logging

import (
	"bytes"
	"context"
	"database/sql"
	"sort"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (s *Service) CopyLogEntries(ctx context.Context, r *loggingpb.CopyLogEntriesRequest) (*longrunningpb.Operation, error) {
	key, location, _, err := parseBucketName(r.Name)
	if err != nil {
		return nil, err
	}
	dest, err := parseDestination(r.Destination)
	if err != nil || dest.kind != "storage" {
		return nil, status.Error(codes.InvalidArgument, "Destination must be a Cloud Storage bucket.")
	}
	if s.opts.Storage == nil {
		return nil, status.Error(codes.FailedPrecondition, "Cloud Storage is unavailable.")
	}
	if len(r.Filter) > 20000 {
		return nil, status.Error(codes.InvalidArgument, "Filter exceeds 20000 characters.")
	}
	start := s.opts.Now()
	entries, err := s.bucketEntries(key, r.Name, r.Filter)
	if err != nil {
		return nil, err
	}
	member := writerIdentity(key, dest)
	var copied int64
	if err = s.authorize(member, dest); err == nil {
		copied, err = s.copyObjects(ctx, dest.name, entries)
	}
	md := &loggingpb.CopyLogEntriesMetadata{
		StartTime: timestamppb.New(start), EndTime: timestamppb.New(s.opts.Now()),
		State: loggingpb.OperationState_OPERATION_STATE_SUCCEEDED, Progress: 100,
		Request: r, WriterIdentity: member,
	}
	if err != nil {
		md.State = loggingpb.OperationState_OPERATION_STATE_FAILED
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.finishOperationLocked(key, location, md, &loggingpb.CopyLogEntriesResponse{LogEntriesCopiedCount: copied}, err)
}

func (s *Service) bucketEntries(key, bucket, query string) ([]*loggingpb.LogEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.activeBucketLocked(key, bucket); err != nil {
		return nil, err
	}
	f, err := s.parsedLocked(query)
	if err != nil {
		return nil, err
	}
	s.purgeLocked(key, s.opts.Now())
	db, err := s.db(key)
	if err != nil {
		return nil, err
	}
	return readBucketEntries(db, bucket, f)
}

func readBucketEntries(db *sql.DB, bucket string, f filter) ([]*loggingpb.LogEntry, error) {
	rows, err := db.Query(`SELECT entry FROM logging_entries WHERE bucket = ? ORDER BY ts, seq`, bucket)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []*loggingpb.LogEntry
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		e := &loggingpb.LogEntry{}
		if err := proto.Unmarshal(raw, e); err != nil {
			return nil, err
		}
		if f == nil || f.match(entryMap(e)) {
			entries = append(entries, e)
		}
	}
	return entries, rows.Err()
}

func (s *Service) copyObjects(ctx context.Context, bucket string, entries []*loggingpb.LogEntry) (int64, error) {
	type batch struct {
		content bytes.Buffer
		count   int64
	}
	batches := map[string]*batch{}
	for _, e := range entries {
		_, id, err := parseLogName(e.LogName)
		if err != nil {
			return 0, err
		}
		name := storageObjectName(id, e)
		b := batches[name]
		if b == nil {
			b = &batch{}
			batches[name] = b
		}
		data, err := protojson.Marshal(e)
		if err != nil {
			return 0, err
		}
		b.content.Write(data)
		b.content.WriteByte('\n')
		b.count++
	}
	names := make([]string, 0, len(batches))
	for name := range batches {
		names = append(names, name)
	}
	sort.Strings(names)
	var count int64
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		b := batches[name]
		data := bytes.TrimSuffix(b.content.Bytes(), []byte{'\n'})
		if err := s.appendObject(bucket, name, data); err != nil {
			return count, err
		}
		count += b.count
	}
	return count, nil
}

func (s *Service) finishOperationLocked(key, location string, metadata, response proto.Message, failure error) (*longrunningpb.Operation, error) {
	db, err := s.db(key)
	if err != nil {
		return nil, err
	}
	return s.writeOperationLocked(db, key, location, metadata, response, failure)
}

func (s *Service) writeOperationLocked(db interface {
	Exec(string, ...any) (sql.Result, error)
}, key, location string, metadata, response proto.Message, failure error) (*longrunningpb.Operation, error) {
	md, err := anypb.New(metadata)
	if err != nil {
		return nil, err
	}
	op := &longrunningpb.Operation{Name: scopeName(key) + "/locations/" + location + "/operations/" + randomID(), Metadata: md}
	var st *status.Status
	if failure != nil {
		st = status.Convert(failure)
	}
	return op, s.FinishLocked(db, op, response, st)
}
