package bigquery

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	pb "cloud.google.com/go/bigquery/storage/apiv1/storagepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/6cclab/stackyard/pkg/gcp/bqauth"
)

type storageWrite struct {
	pb.UnimplementedBigQueryWriteServer
	service *Service
	mu      sync.Mutex
	streams map[string]*writeStream
}

type writeStream struct {
	info           *pb.WriteStream
	table          string
	rows           []map[string]any
	count, flushed int64
	finalized      bool
}

func (s *storageWrite) tableSchema(ctx context.Context, parent string) (*pb.TableSchema, error) {
	table, err := storageTable(parent)
	if err != nil {
		return nil, err
	}

	cols, err := s.service.TableColumns(ctx, table.Project+"."+table.Dataset+"."+table.Name)
	if err != nil {
		return nil, storageError(err)
	}
	return &pb.TableSchema{Fields: storageFields(cols)}, nil
}

func storageFields(cols []Column) []*pb.TableFieldSchema {
	out := make([]*pb.TableFieldSchema, 0, len(cols))
	for _, c := range cols {
		typ := c.Type
		switch typ {
		case "INTEGER":
			typ = "INT64"
		case "FLOAT":
			typ = "DOUBLE"
		case "BOOLEAN":
			typ = "BOOL"
		case "RECORD":
			typ = "STRUCT"
		}
		mode := pb.TableFieldSchema_Mode(pb.TableFieldSchema_Mode_value[c.Mode])
		if mode == pb.TableFieldSchema_MODE_UNSPECIFIED {
			mode = pb.TableFieldSchema_NULLABLE
		}
		out = append(out, &pb.TableFieldSchema{Name: c.Name, Type: pb.TableFieldSchema_Type(pb.TableFieldSchema_Type_value[typ]), Mode: mode, Fields: storageFields(c.Fields)})
	}
	return out
}

func (s *storageWrite) CreateWriteStream(ctx context.Context, req *pb.CreateWriteStreamRequest) (*pb.WriteStream, error) {
	typ := req.GetWriteStream().GetType()
	if typ != pb.WriteStream_COMMITTED && typ != pb.WriteStream_PENDING && typ != pb.WriteStream_BUFFERED {
		return nil, status.Error(codes.InvalidArgument, "Write stream type must be COMMITTED, PENDING, or BUFFERED.")
	}
	if err := bqauth.Authorize(ctx, "bigquery.tables.updateData", req.Parent); err != nil {
		return nil, err
	}
	schema, err := s.tableSchema(ctx, req.Parent)
	if err != nil {
		return nil, err
	}
	info := &pb.WriteStream{Name: req.Parent + "/streams/" + s.service.opts.NewID(), Type: typ, CreateTime: timestamppb.New(s.service.opts.Now()), TableSchema: schema, WriteMode: req.GetWriteStream().GetWriteMode(), Location: req.GetWriteStream().GetLocation()}
	s.mu.Lock()
	s.streams[info.Name] = &writeStream{info: info, table: req.Parent}
	s.mu.Unlock()
	return proto.CloneOf(info), nil
}

func writeStreamTable(name string) (string, string, error) {
	parent, id, ok := strings.Cut(name, "/streams/")
	if !ok || id == "" || strings.Contains(id, "/") {
		return "", "", status.Error(codes.InvalidArgument, "Invalid write stream name.")
	}
	if _, err := storageTable(parent); err != nil {
		return "", "", err
	}
	return parent, id, nil
}

// lookup requires s.mu. Authorization is repeated on every append request.
func (s *storageWrite) lookup(ctx context.Context, name, permission string) (*writeStream, error) {
	parent, id, err := writeStreamTable(name)
	if err != nil {
		return nil, err
	}
	if err := bqauth.Authorize(ctx, permission, parent); err != nil {
		return nil, err
	}
	if w := s.streams[name]; w != nil {
		return w, nil
	}
	if id != "_default" {
		return nil, status.Error(codes.NotFound, "Write stream not found.")
	}
	schema, err := s.tableSchema(ctx, parent)
	if err != nil {
		return nil, err
	}
	return &writeStream{info: &pb.WriteStream{Name: name, Type: pb.WriteStream_COMMITTED, TableSchema: schema}, table: parent}, nil
}

func (s *storageWrite) GetWriteStream(ctx context.Context, req *pb.GetWriteStreamRequest) (*pb.WriteStream, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, err := s.lookup(ctx, req.Name, "bigquery.tables.get")
	if err != nil {
		return nil, err
	}
	info := proto.CloneOf(w.info)
	if req.View != pb.WriteStreamView_FULL {
		info.TableSchema = nil
	}
	return info, nil
}

func (s *storageWrite) AppendRows(stream pb.BigQueryWrite_AppendRowsServer) error {
	var descriptor protoreflect.MessageDescriptor
	var name string
	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if req.WriteStream != "" {
			name = req.WriteStream
		}
		if writer := req.GetProtoRows().GetWriterSchema().GetProtoDescriptor(); writer != nil {
			file, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{Name: proto.String("storage_write.proto"), MessageType: []*descriptorpb.DescriptorProto{writer}}, nil)
			if err != nil {
				return status.Error(codes.InvalidArgument, err.Error())
			}
			descriptor = file.Messages().Get(0)
		}
		if name == "" || descriptor == nil || req.GetProtoRows().GetRows() == nil {
			return status.Error(codes.InvalidArgument, "The first request must specify a write stream and writer schema. Proto rows are required.")
		}
		rows := make([]map[string]any, 0, len(req.GetProtoRows().Rows.SerializedRows))
		for _, raw := range req.GetProtoRows().Rows.SerializedRows {
			row := dynamicpb.NewMessage(descriptor)
			if err := proto.Unmarshal(raw, row); err != nil {
				return status.Error(codes.InvalidArgument, err.Error())
			}
			if len(row.GetUnknown()) > 0 {
				return status.Error(codes.InvalidArgument, "Proto row contains fields missing from the writer schema.")
			}
			jsonData, err := (protojson.MarshalOptions{UseProtoNames: true, UseEnumNumbers: true}).Marshal(row)
			if err != nil {
				return status.Error(codes.InvalidArgument, err.Error())
			}
			var value map[string]any
			if err := json.Unmarshal(jsonData, &value); err != nil {
				return status.Error(codes.InvalidArgument, err.Error())
			}
			rows = append(rows, value)
		}
		offset, err := s.append(stream.Context(), name, req.Offset, rows)
		response := &pb.AppendRowsResponse{WriteStream: name}
		if err != nil {
			response.Response = &pb.AppendRowsResponse_Error{Error: status.Convert(err).Proto()}
		} else {
			result := &pb.AppendRowsResponse_AppendResult{}
			if !strings.HasSuffix(name, "/_default") {
				result.Offset = wrapperspb.Int64(offset)
			}
			response.Response = &pb.AppendRowsResponse_AppendResult_{AppendResult: result}
		}
		if err := stream.Send(response); err != nil {
			return err
		}
	}
}

func (s *storageWrite) append(ctx context.Context, name string, offset *wrapperspb.Int64Value, rows []map[string]any) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, err := s.lookup(ctx, name, "bigquery.tables.updateData")
	if err != nil {
		return 0, err
	}
	if w.finalized {
		return 0, status.Error(codes.FailedPrecondition, "Write stream is finalized.")
	}
	if offset != nil {
		switch {
		case strings.HasSuffix(name, "/_default"):
			return 0, status.Error(codes.InvalidArgument, "The default stream does not support offsets.")
		case offset.Value < 0:
			return 0, status.Error(codes.InvalidArgument, "Offset must be non-negative.")
		case offset.Value < w.count:
			return 0, status.Error(codes.AlreadyExists, "Offset already written.")
		case offset.Value > w.count:
			return 0, status.Error(codes.OutOfRange, "Offset is past the end of the stream.")
		}
	}
	for _, row := range rows {
		if err := validateWriteFields(w.info.TableSchema.GetFields(), row); err != nil {
			return 0, err
		}
	}
	if w.info.Type == pb.WriteStream_COMMITTED {
		if err := s.insert(ctx, w.table, rows); err != nil {
			return 0, err
		}
	} else {
		w.rows = append(w.rows, rows...)
	}
	current := w.count
	w.count += int64(len(rows))
	return current, nil
}

func validateWriteFields(fields []*pb.TableFieldSchema, row map[string]any) error {
	for name := range row {
		found := false
		for _, field := range fields {
			if strings.EqualFold(name, field.Name) {
				found = true
				break
			}
		}
		if !found {
			return status.Errorf(codes.InvalidArgument, "No such field: %s", name)
		}
	}
	return nil
}

func (s *storageWrite) insert(ctx context.Context, table string, rows []map[string]any) error {
	ref, err := storageTable(table)
	if err != nil {
		return err
	}
	if err := s.service.insertRows(ctx, ref.Project+"."+ref.Dataset+"."+ref.Name, rows, len(rows)); err != nil {
		return storageError(err)
	}
	return nil
}

func (s *storageWrite) FinalizeWriteStream(ctx context.Context, req *pb.FinalizeWriteStreamRequest) (*pb.FinalizeWriteStreamResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, err := s.lookup(ctx, req.Name, "bigquery.tables.updateData")
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(req.Name, "/_default") {
		return nil, status.Error(codes.InvalidArgument, "The default stream cannot be finalized.")
	}
	w.finalized = true
	return &pb.FinalizeWriteStreamResponse{RowCount: w.count}, nil
}

func (s *storageWrite) FlushRows(ctx context.Context, req *pb.FlushRowsRequest) (*pb.FlushRowsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, err := s.lookup(ctx, req.WriteStream, "bigquery.tables.updateData")
	if err != nil {
		return nil, err
	}
	if w.info.Type != pb.WriteStream_BUFFERED {
		return nil, status.Error(codes.InvalidArgument, "Only buffered streams can be flushed.")
	}
	end := w.count
	if req.Offset != nil {
		if req.Offset.Value < 0 || req.Offset.Value >= w.count {
			return nil, status.Error(codes.OutOfRange, "Flush offset is outside the stream.")
		}
		end = req.Offset.Value + 1
	}
	if end > w.flushed {
		if err := s.insert(ctx, w.table, w.rows[:end-w.flushed]); err != nil {
			return nil, err
		}
		w.rows = w.rows[end-w.flushed:]
		w.flushed = end
	}
	return &pb.FlushRowsResponse{Offset: w.flushed - 1}, nil
}

func (s *storageWrite) BatchCommitWriteStreams(ctx context.Context, req *pb.BatchCommitWriteStreamsRequest) (*pb.BatchCommitWriteStreamsResponse, error) {
	if _, err := storageTable(req.Parent); err != nil {
		return nil, err
	}
	if err := bqauth.Authorize(ctx, "bigquery.tables.updateData", req.Parent); err != nil {
		return nil, err
	}
	if len(req.WriteStreams) == 0 {
		return nil, status.Error(codes.InvalidArgument, "At least one write stream is required.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	response := &pb.BatchCommitWriteStreamsResponse{}
	var pending []*writeStream
	var rows []map[string]any
	var committed time.Time
	seen := map[string]bool{}
	for _, name := range req.WriteStreams {
		if seen[name] {
			continue
		}
		seen[name] = true
		w := s.streams[name]
		switch {
		case w == nil || w.table != req.Parent:
			response.StreamErrors = append(response.StreamErrors, &pb.StorageError{Entity: name, Code: pb.StorageError_STREAM_NOT_FOUND, ErrorMessage: "Write stream not found for this table."})
		case w.info.Type != pb.WriteStream_PENDING || !w.finalized:
			response.StreamErrors = append(response.StreamErrors, &pb.StorageError{Entity: name, Code: pb.StorageError_INVALID_STREAM_STATE, ErrorMessage: "Only finalized pending streams can be committed."})
		case w.info.CommitTime != nil:
			committed = w.info.CommitTime.AsTime()
		default:
			pending = append(pending, w)
			rows = append(rows, w.rows...)
		}
	}
	if len(response.StreamErrors) > 0 {
		return response, nil
	}
	if len(pending) > 0 {
		if err := s.insert(ctx, req.Parent, rows); err != nil {
			return nil, err
		}
		committed = s.service.opts.Now()
		for _, w := range pending {
			w.info.CommitTime = timestamppb.New(committed)
			w.rows = nil
		}
	}
	response.CommitTime = timestamppb.New(committed)
	return response, nil
}
