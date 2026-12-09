package bigtable

import (
	"context"
	"time"

	pb "cloud.google.com/go/bigtable/admin/apiv2/adminpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

func (a *tableAdminServer) SnapshotTable(ctx context.Context, r *pb.SnapshotTableRequest) (*longrunningpb.Operation, error) {
	a.s.resourceMu.Lock()
	defer a.s.resourceMu.Unlock()
	s := a.s
	name, err := makeResourceName(r.GetCluster(), "snapshots", r.GetSnapshotId())
	if err != nil {
		return nil, err
	}
	db, n, err := s.clusterDB(r.GetCluster())
	if err != nil {
		return nil, err
	}
	source, _, err := parseChild(r.GetName(), "tables")
	if err != nil {
		return nil, err
	}
	if source != n {
		return nil, status.Error(codes.InvalidArgument, "The snapshot cluster must belong to the source table's instance.")
	}
	ttl := 24 * time.Hour
	if r.Ttl != nil {
		ttl = r.Ttl.AsDuration()
		if r.Ttl.CheckValid() != nil || ttl <= 0 {
			return nil, status.Error(codes.InvalidArgument, "The snapshot TTL must be positive.")
		}
	}
	start := s.operationTime()
	table, data, err := s.captureTable(ctx, r.GetName())
	if err != nil {
		return nil, err
	}
	now := s.operationTime()
	spec := &pb.Snapshot{
		Name: name, SourceTable: table, DataSizeBytes: int64(len(data)), Description: r.Description,
		CreateTime: now, DeleteTime: timestamppb.New(now.AsTime().Add(ttl)), State: pb.Snapshot_READY,
	}
	if err := gcplocal.Record(db, name, spec, data, spec.DeleteTime, false); err != nil {
		return nil, err
	}
	return s.Store.Complete(n.String(), spec, &pb.SnapshotTableMetadata{OriginalRequest: r, RequestTime: start, FinishTime: now})
}

func (s *Service) readSnapshot(name string, rows *[]byte) (*pb.Snapshot, error) {
	parent, err := resourceParent(name, "snapshots")
	if err != nil {
		return nil, err
	}
	db, _, err := s.clusterDB(parent)
	if err != nil {
		return nil, err
	}
	spec := &pb.Snapshot{}
	if err := gcplocal.ReadRecord(db, name, spec, rows); err != nil {
		return nil, err
	}
	if gcplocal.Expired(s.opts.Now(), spec.DeleteTime) {
		return nil, status.Errorf(codes.NotFound, "Snapshot %s not found.", name)
	}
	return spec, nil
}

func (a *tableAdminServer) GetSnapshot(_ context.Context, r *pb.GetSnapshotRequest) (*pb.Snapshot, error) {
	return a.s.readSnapshot(r.GetName(), nil)
}

func (a *tableAdminServer) ListSnapshots(_ context.Context, r *pb.ListSnapshotsRequest) (*pb.ListSnapshotsResponse, error) {
	db, _, err := a.s.clusterDB(r.GetParent())
	if err != nil {
		return nil, err
	}
	items, err := gcplocal.ListRecords(db, r.Parent+"/snapshots/", func() *pb.Snapshot { return &pb.Snapshot{} })
	if err != nil {
		return nil, err
	}
	now := a.s.opts.Now()
	active := items[:0]
	for _, item := range items {
		if !gcplocal.Expired(now, item.DeleteTime) {
			active = append(active, item)
		}
	}
	page, token, err := gcplocal.Page(r.GetPageSize(), r.GetPageToken(), active)
	return &pb.ListSnapshotsResponse{Snapshots: page, NextPageToken: token}, err
}

func (a *tableAdminServer) DeleteSnapshot(_ context.Context, r *pb.DeleteSnapshotRequest) (*emptypb.Empty, error) {
	a.s.resourceMu.Lock()
	defer a.s.resourceMu.Unlock()
	if _, err := a.s.readSnapshot(r.GetName(), nil); err != nil {
		return nil, err
	}
	db, _, err := a.s.resourceDB(r.GetName())
	if err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, gcplocal.DeleteRecord(db, r.GetName())
}

func (a *tableAdminServer) CreateTableFromSnapshot(ctx context.Context, r *pb.CreateTableFromSnapshotRequest) (*longrunningpb.Operation, error) {
	var rows []byte
	spec, err := a.s.readSnapshot(r.GetSourceSnapshot(), &rows)
	if err != nil {
		return nil, err
	}
	schema, err := protojson.Marshal(spec.SourceTable)
	if err != nil {
		return nil, err
	}
	start := a.s.operationTime()
	table, err := a.s.restoreTableImage(ctx, r.GetParent(), r.GetTableId(), tableImage{Schema: schema, Rows: rows})
	if err != nil {
		return nil, err
	}
	return a.s.Store.Complete(r.Parent, table, &pb.CreateTableFromSnapshotMetadata{
		OriginalRequest: r, RequestTime: start, FinishTime: a.s.operationTime(),
	})
}
