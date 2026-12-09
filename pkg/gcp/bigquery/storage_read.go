package bigquery

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
	"time"

	pb "cloud.google.com/go/bigquery/storage/apiv1/storagepb"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/hamba/avro/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/bqauth"
	"github.com/6cclab/stackyard/pkg/gcp/bqsql"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

const storageGRPCPort = "9060"
const maxStorageMessage = 128 << 20

type storageRead struct {
	pb.UnimplementedBigQueryReadServer
	service *Service
	mu      sync.Mutex
	streams map[string]readPartition
}

type readSnapshot struct {
	table   string
	filter  string
	batches []*pb.ReadRowsResponse
	expires time.Time
	count   int64
	arrow   *pb.ArrowSchema
	avro    *pb.AvroSchema
}

type readPartition struct {
	snapshot   *readSnapshot
	start, end int64
}

func storageTable(name string) (bqsql.Table, error) {
	p := strings.Split(name, "/")
	if len(p) != 6 || p[0] != "projects" || p[2] != "datasets" || p[4] != "tables" ||
		gcplocal.ValidateProjectID(p[1]) != nil || p[3] == "" || p[5] == "" {
		return bqsql.Table{}, status.Error(codes.InvalidArgument, "Expected projects/{project}/datasets/{dataset}/tables/{table}.")
	}
	return bqsql.Table{Project: p[1], Dataset: p[3], Name: p[5]}, nil
}

func (s *storageRead) CreateReadSession(ctx context.Context, req *pb.CreateReadSessionRequest) (*pb.ReadSession, error) {
	table, err := storageTable(req.GetReadSession().GetTable())
	if err != nil {
		return nil, err
	}
	if p, ok := strings.CutPrefix(req.GetParent(), "projects/"); !ok || gcplocal.ValidateProjectID(p) != nil || req.GetMaxStreamCount() < 0 {
		return nil, status.Error(codes.InvalidArgument, "Invalid read session parent or stream count.")
	}
	if err := bqauth.Authorize(ctx, "bigquery.tables.getData", req.GetReadSession().GetTable()); err != nil {
		return nil, err
	}
	filter, err := s.service.rowPredicate(ctx, table)
	if err != nil {
		return nil, storageError(err)
	}
	em, err := s.service.emulatorFor(ctx, table.Project)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	request := proto.CloneOf(req)
	request.MaxStreamCount = 1
	session := request.ReadSession
	if session.DataFormat == pb.DataFormat_DATA_FORMAT_UNSPECIFIED {
		session.DataFormat = pb.DataFormat_AVRO
	}
	if session.ReadOptions == nil {
		session.ReadOptions = &pb.ReadSession_TableReadOptions{}
	}

	if restriction := session.ReadOptions.RowRestriction; restriction != "" {
		if err := bqsql.ValidatePredicate(restriction); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		session.ReadOptions.RowRestriction = "(" + restriction + "\n)"
	}
	if filter != "" {
		if restriction := session.ReadOptions.RowRestriction; restriction != "" {
			session.ReadOptions.RowRestriction = "(" + filter + ") AND (" + restriction + ")"
		} else {
			session.ReadOptions.RowRestriction = filter
		}
	}
	expires := s.service.opts.Now().Add(6 * time.Hour)
	snapshot := &readSnapshot{table: session.Table, filter: filter, expires: expires}
	var result *pb.ReadSession
	switch session.DataFormat {
	case pb.DataFormat_AVRO:
		schema, err := s.readAvro(ctx, em, table, session.ReadOptions, snapshot)
		if err != nil {
			return nil, err
		}
		result = session
		result.Schema = &pb.ReadSession_AvroSchema{AvroSchema: schema}
	case pb.DataFormat_ARROW:
		result, err = s.readArrow(ctx, em, table, request, snapshot)
		if err != nil {
			return nil, err
		}
	default:
		return nil, status.Error(codes.InvalidArgument, "Expected Arrow or Avro data format.")
	}
	if schema := result.GetArrowSchema(); schema != nil {
		reader := bytes.NewReader(schema.SerializedSchema)
		messages := ipc.NewMessageReader(reader)
		_, err := messages.Message()
		messages.Release()
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		schema.SerializedSchema = schema.SerializedSchema[:len(schema.SerializedSchema)-reader.Len()]
	}
	result.Name = req.Parent + "/locations/us/sessions/" + s.service.opts.NewID()
	result.ExpireTime = timestamppb.New(expires)
	result.EstimatedRowCount = snapshot.count
	result.ReadOptions = req.ReadSession.ReadOptions
	snapshot.arrow, snapshot.avro = result.GetArrowSchema(), result.GetAvroSchema()
	name := result.Name + "/streams/" + s.service.opts.NewID()
	result.Streams = []*pb.ReadStream{{Name: name}}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, stream := range s.streams {
		if !stream.snapshot.expires.After(s.service.opts.Now()) {
			delete(s.streams, key)
		}
	}
	s.streams[name] = readPartition{snapshot: snapshot, end: snapshot.count}
	return result, nil
}

func (s *storageRead) readArrow(ctx context.Context, em *emulator, table bqsql.Table, request *pb.CreateReadSessionRequest, snapshot *readSnapshot) (*pb.ReadSession, error) {
	if em.storageAddr == "" {
		return nil, status.Error(codes.Unavailable, "BigQuery Storage is unavailable.")
	}
	conn, err := grpc.NewClient(em.storageAddr, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxStorageMessage)))
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	client := pb.NewBigQueryReadClient(conn)
	em.writes.RLock()
	defer em.writes.RUnlock()

	if opts := request.ReadSession.ReadOptions; len(opts.SelectedFields) > 0 {
		_, path, err := tablePath(table.Project + "." + table.Dataset + "." + table.Name)
		if err != nil {
			return nil, err
		}
		cols, err := s.service.schemaOf(ctx, em, path)
		if err != nil {
			return nil, storageError(err)
		}
		selected, err := storageSelectedColumns(cols, opts.SelectedFields)
		if err != nil {
			return nil, err
		}
		opts.SelectedFields = make([]string, len(selected))
		for i, col := range selected {
			opts.SelectedFields[i] = col.Name
		}
	}
	result, err := client.CreateReadSession(ctx, request)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, status.Convert(err).Message())
	}
	if len(result.Streams) != 1 {
		return nil, status.Error(codes.Internal, "The emulator did not return one read stream.")
	}
	stream, err := client.ReadRows(ctx, &pb.ReadRowsRequest{ReadStream: result.GetStreams()[0].GetName()})
	if err != nil {
		return nil, err
	}
	for {
		batch, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		snapshot.count += batch.RowCount
		snapshot.batches = append(snapshot.batches, batch)
	}
	return result, nil
}

func (s *storageRead) partition(ctx context.Context, name string) (readPartition, error) {
	s.mu.Lock()
	p, ok := s.streams[name]
	s.mu.Unlock()
	if !ok || !p.snapshot.expires.After(s.service.opts.Now()) {
		return readPartition{}, status.Error(codes.NotFound, "Read stream not found.")
	}
	if err := bqauth.Authorize(ctx, "bigquery.tables.getData", p.snapshot.table); err != nil {
		return readPartition{}, err
	}
	table, err := storageTable(p.snapshot.table)
	if err != nil {
		return readPartition{}, err
	}
	filter, err := s.service.rowPredicate(ctx, table)
	if err != nil {
		return readPartition{}, storageError(err)
	}
	if filter != p.snapshot.filter {
		return readPartition{}, status.Error(codes.PermissionDenied, "Row access changed. Create a new read session.")
	}
	return p, nil
}

func (s *storageRead) ReadRows(req *pb.ReadRowsRequest, stream pb.BigQueryRead_ReadRowsServer) error {
	p, err := s.partition(stream.Context(), req.ReadStream)
	if err != nil {
		return err
	}
	if req.Offset < 0 || req.Offset > p.end-p.start {
		return status.Error(codes.OutOfRange, "Read offset is outside the stream.")
	}
	first, base := p.start+req.Offset, int64(0)
	for _, batch := range p.snapshot.batches {
		end := base + batch.RowCount
		start := max(first, base)
		for start < min(end, p.end) {
			stop := min(start+4096, end, p.end)
			chunk, err := sliceReadBatch(batch, start-base, stop-base)
			if err != nil {
				return status.Error(codes.Internal, err.Error())
			}
			if start == first {
				if p.snapshot.arrow != nil {
					chunk.Schema = &pb.ReadRowsResponse_ArrowSchema{ArrowSchema: p.snapshot.arrow}
				}
				if p.snapshot.avro != nil {
					chunk.Schema = &pb.ReadRowsResponse_AvroSchema{AvroSchema: p.snapshot.avro}
				}
			}
			chunk.Stats = &pb.StreamStats{Progress: &pb.StreamStats_Progress{AtResponseStart: float64(start-p.start) / float64(p.end-p.start), AtResponseEnd: float64(stop-p.start) / float64(p.end-p.start)}}
			if err := stream.Send(chunk); err != nil {
				return err
			}
			start = stop
		}
		base = end
	}
	return nil
}

func (s *storageRead) SplitReadStream(ctx context.Context, req *pb.SplitReadStreamRequest) (*pb.SplitReadStreamResponse, error) {
	p, err := s.partition(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	fraction := req.Fraction
	if math.IsNaN(fraction) || fraction < 0 || fraction > 1 {
		return nil, status.Error(codes.InvalidArgument, "Fraction must be between 0 and 1.")
	}
	if fraction == 0 || fraction == 1 {
		fraction = 0.5
	}
	size := p.end - p.start
	if size < 2 {
		return &pb.SplitReadStreamResponse{}, nil
	}
	middle := p.start + max(1, min(size-1, int64(float64(size)*fraction)))
	prefix, _, _ := strings.Cut(req.Name, "/streams/")
	primary, remainder := prefix+"/streams/"+s.service.opts.NewID(), prefix+"/streams/"+s.service.opts.NewID()
	s.mu.Lock()
	s.streams[primary] = readPartition{p.snapshot, p.start, middle}
	s.streams[remainder] = readPartition{p.snapshot, middle, p.end}
	s.mu.Unlock()
	return &pb.SplitReadStreamResponse{PrimaryStream: &pb.ReadStream{Name: primary}, RemainderStream: &pb.ReadStream{Name: remainder}}, nil
}

func sliceReadBatch(batch *pb.ReadRowsResponse, start, end int64) (*pb.ReadRowsResponse, error) {
	out := &pb.ReadRowsResponse{RowCount: end - start}
	if data := batch.GetArrowRecordBatch(); data != nil {
		reader, err := ipc.NewReader(bytes.NewReader(data.SerializedRecordBatch))
		if err != nil {
			return nil, err
		}
		defer reader.Release()
		if !reader.Next() {
			if err := reader.Err(); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("missing Arrow record batch")
		}
		record := reader.RecordBatch().NewSlice(start, end)
		defer record.Release()
		var data bytes.Buffer
		writer := ipc.NewWriter(&data, ipc.WithSchema(reader.Schema()))
		if err := writer.Write(record); err != nil {
			return nil, err
		}
		if err := writer.Close(); err != nil {
			return nil, err
		}
		raw := bytes.NewReader(data.Bytes())
		messages := ipc.NewMessageReader(raw)
		defer messages.Release()
		if _, err := messages.Message(); err != nil {
			return nil, err
		}
		offset := data.Len() - raw.Len()
		if _, err := messages.Message(); err != nil {
			return nil, err
		}
		payload := data.Bytes()[offset : data.Len()-raw.Len()]
		out.Rows = &pb.ReadRowsResponse_ArrowRecordBatch{ArrowRecordBatch: &pb.ArrowRecordBatch{RowCount: out.RowCount, SerializedRecordBatch: payload}}
		return out, nil
	}
	if data := batch.GetAvroRows(); data != nil {
		payload := data.SerializedBinaryRows
		if start != 0 || end != batch.RowCount {
			decoder, err := avro.NewDecoder(batch.GetAvroSchema().GetSchema(), bytes.NewReader(payload))
			if err != nil {
				return nil, err
			}
			var buf bytes.Buffer
			encoder, err := avro.NewEncoder(batch.GetAvroSchema().GetSchema(), &buf)
			if err != nil {
				return nil, err
			}
			for i := int64(0); i < end; i++ {
				var row map[string]any
				if err := decoder.Decode(&row); err != nil {
					return nil, err
				}
				if i >= start {
					if err := encoder.Encode(row); err != nil {
						return nil, err
					}
				}
			}
			payload = buf.Bytes()
		}
		out.Rows = &pb.ReadRowsResponse_AvroRows{AvroRows: &pb.AvroRows{RowCount: out.RowCount, SerializedBinaryRows: payload}}
		return out, nil
	}
	return nil, fmt.Errorf("missing Storage Read record batch")
}

func storageError(err error) error {
	var api *apiError
	switch {
	case errors.As(err, &api) && api.Code == 403:
		return status.Error(codes.PermissionDenied, err.Error())
	case errors.Is(err, ErrTableNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, ErrRowsRejected):
		return status.Error(codes.InvalidArgument, err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}
