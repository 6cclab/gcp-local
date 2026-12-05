package dataproc

import (
	"context"
	"database/sql"
	"strings"
	"time"

	pb "cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
	opb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

const batches = "batches"

func (s *Service) batchState(b *pb.Batch, state pb.Batch_State, detail string) {
	if b.State != pb.Batch_STATE_UNSPECIFIED {
		b.StateHistory = append(b.StateHistory, &pb.Batch_StateHistory{State: b.State, StateMessage: b.StateMessage, StateStartTime: b.StateTime})
	}
	b.State, b.StateMessage, b.StateTime = state, detail, now(s)
}

func batchDone(state pb.Batch_State) bool {
	return state == pb.Batch_SUCCEEDED || state == pb.Batch_FAILED || state == pb.Batch_CANCELLED
}

func parseParent(raw string, all bool) (string, error) {
	p := strings.Split(raw, "/")
	if len(p) != 4 || p[0] != "projects" || (p[2] != "locations" && p[2] != "regions") {
		return "", invalid("Invalid parent %q.", raw)
	}
	return parent(p[1], p[3], all)
}

func canonicalName(raw, kind string) (string, error) {
	base, id, err := parseName(raw, kind)
	if err != nil {
		return "", err
	}
	return resource(base, kind, id)
}

func (s *Service) CreateBatch(_ context.Context, r *pb.CreateBatchRequest) (*opb.Operation, error) {
	base, err := parseParent(r.GetParent(), false)
	if err != nil {
		return nil, err
	}
	b := proto.CloneOf(r.GetBatch())
	if b == nil {
		return nil, invalid("Batch is required.")
	}
	work, err := batchWorkload(b)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(projectOf(base))
	if err != nil {
		return nil, err
	}
	key := requestKey(base, "createBatch", r.GetRequestId())
	if target, err := requestTarget(db, key); err != nil || target != "" {
		if err != nil {
			return nil, err
		}
		return operationByName(db, target)
	}
	b.Uuid = s.opts.ID()
	id := r.GetBatchId()
	if id == "" {
		id = "batch-" + b.Uuid
	}
	name, err := resource(base, batches, id)
	if err != nil {
		return nil, err
	}
	if err := get(db, batches, name, new(pb.Batch)); status.Code(err) != codes.NotFound {
		if err != nil {
			return nil, err
		}
		return nil, status.Errorf(codes.AlreadyExists, "Batch %s already exists.", id)
	}
	b.Name, b.CreateTime = name, now(s)
	b.State, b.StateHistory = pb.Batch_STATE_UNSPECIFIED, nil
	s.batchState(b, pb.Batch_PENDING, "")
	bucket := strings.TrimPrefix(b.GetEnvironmentConfig().GetExecutionConfig().GetStagingBucket(), "gs://")
	if bucket == "" {
		bucket = "dataproc-batch-" + b.Uuid
		if err := s.opts.Storage.EnsureBucket(projectOf(base), bucket, regionOf(base)); err != nil {
			return nil, err
		}
	}
	b.RuntimeInfo = &pb.RuntimeInfo{OutputUri: "gs://" + bucket + "/batches/" + b.Uuid + "/driveroutput.000000000"}
	meta := &pb.BatchOperationMetadata{Batch: name, BatchUuid: b.Uuid, CreateTime: b.CreateTime, Labels: b.Labels, OperationType: pb.BatchOperationMetadata_BATCH}
	op, err := s.operation(base, meta)
	if err != nil {
		return nil, err
	}
	b.Operation = op.Name
	if err := transaction(db, func(tx *sql.Tx) error {
		if err := save(tx, batches, name, b); err != nil {
			return err
		}
		if err := s.SaveLocked(tx, op); err != nil {
			return err
		}
		return saveRequest(tx, key, op.Name)
	}); err != nil {
		return nil, err
	}
	s.batchOps[op.Name] = name
	initial := proto.CloneOf(op)
	s.launch(name, func(ctx context.Context) {
		err := s.run(ctx, projectOf(name), b.Uuid, nil, work, b.RuntimeInfo.OutputUri, func() error { return nil }, func() error {
			s.mu.Lock()
			defer s.mu.Unlock()
			if err := ctx.Err(); err != nil {
				return err
			}
			s.batchState(b, pb.Batch_RUNNING, "")
			return save(db, batches, name, b)
		})
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.active, name)
		delete(s.batchOps, op.Name)
		if loadErr := get(db, batches, name, b); loadErr != nil {
			s.finish(db, op, nil, loadErr)
			return
		}
		state, detail := pb.Batch_SUCCEEDED, ""
		if ctx.Err() != nil {
			if b.State != pb.Batch_CANCELLING {
				s.batchState(b, pb.Batch_CANCELLING, "")
			}
			state, detail, err = pb.Batch_CANCELLED, ctx.Err().Error(), ctx.Err()
		} else if err != nil {
			state, detail = pb.Batch_FAILED, err.Error()
		}
		s.batchState(b, state, detail)
		if saveErr := save(db, batches, name, b); saveErr != nil {
			err = saveErr
		}
		meta.DoneTime = now(s)
		_ = op.Metadata.MarshalFrom(meta)
		s.finish(db, op, b, err)
	})
	return initial, nil
}

func (s *Service) GetBatch(_ context.Context, r *pb.GetBatchRequest) (*pb.Batch, error) {
	name, err := canonicalName(r.GetName(), batches)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(projectOf(name))
	if err != nil {
		return nil, err
	}
	b := new(pb.Batch)
	return b, get(db, batches, name, b)
}

func (s *Service) ListBatches(_ context.Context, r *pb.ListBatchesRequest) (*pb.ListBatchesResponse, error) {
	base, err := parseParent(r.GetParent(), true)
	if err != nil {
		return nil, err
	}
	f, err := parseFilter(r.GetFilter(), "state", "batch_id", "batch_uuid", "create_time")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(projectOf(base))
	if err != nil {
		return nil, err
	}
	items, err := list(db, batches, base, func() *pb.Batch { return new(pb.Batch) }, func(b *pb.Batch) bool {
		id := b.Name[strings.LastIndexByte(b.Name, '/')+1:]
		return f.matches(b.Labels, map[string]string{"state": b.State.String(), "batch_id": id, "batch_uuid": b.Uuid, "create_time": b.GetCreateTime().AsTime().Format(time.RFC3339Nano)})
	})
	if err != nil {
		return nil, err
	}
	items, next, err := page(items, r.GetPageSize(), r.GetPageToken())
	return &pb.ListBatchesResponse{Batches: items, NextPageToken: next}, err
}

func (s *Service) DeleteBatch(_ context.Context, r *pb.DeleteBatchRequest) (*emptypb.Empty, error) {
	name, err := canonicalName(r.GetName(), batches)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(projectOf(name))
	if err != nil {
		return nil, err
	}
	b := new(pb.Batch)
	if err := get(db, batches, name, b); err != nil {
		return nil, err
	}
	if !batchDone(b.State) {
		return nil, status.Error(codes.FailedPrecondition, "Only completed batches can be deleted.")
	}
	return &emptypb.Empty{}, remove(db, batches, name)
}

// Dataproc's BatchController exposes cancellation through Operations.CancelOperation.
func (s *Service) cancelBatchLocked(name string) (*emptypb.Empty, error) {
	cancel := s.active[name]
	if cancel == nil {
		return nil, status.Error(codes.FailedPrecondition, "Batch is no longer running.")
	}
	db, err := s.db(projectOf(name))
	if err != nil {
		return nil, err
	}
	b := new(pb.Batch)
	if err := get(db, batches, name, b); err != nil {
		return nil, err
	}
	if b.State != pb.Batch_CANCELLING {
		s.batchState(b, pb.Batch_CANCELLING, "")
		if err := save(db, batches, name, b); err != nil {
			return nil, err
		}
	}
	cancel()
	return &emptypb.Empty{}, nil
}
