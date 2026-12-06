package bigtable

import (
	"context"

	pb "cloud.google.com/go/bigtable/admin/apiv2/adminpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

func (s *Service) CreateMaterializedView(ctx context.Context, r *pb.CreateMaterializedViewRequest) (*longrunningpb.Operation, error) {
	if r.GetMaterializedView() == nil {
		return nil, status.Error(codes.InvalidArgument, "A MaterializedView definition is required.")
	}
	name, err := makeResourceName(r.GetParent(), "materializedViews", r.GetMaterializedViewId())
	if err != nil {
		return nil, err
	}
	spec := proto.Clone(r.GetMaterializedView()).(*pb.MaterializedView)
	spec.Name = name
	now := s.operationTime()
	return s.createDefinition(ctx, r.GetParent(), name, spec, &pb.CreateMaterializedViewMetadata{OriginalRequest: r, StartTime: now, EndTime: now}, false)
}

func (s *Service) GetMaterializedView(_ context.Context, r *pb.GetMaterializedViewRequest) (*pb.MaterializedView, error) {
	spec := &pb.MaterializedView{}
	return spec, s.getDefinition(r.GetName(), "materializedViews", spec)
}

func (s *Service) ListMaterializedViews(_ context.Context, r *pb.ListMaterializedViewsRequest) (*pb.ListMaterializedViewsResponse, error) {
	items, token, err := listDefinitions(s, r.GetParent(), "materializedViews", func() *pb.MaterializedView { return &pb.MaterializedView{} }, r.GetPageSize(), r.GetPageToken())
	return &pb.ListMaterializedViewsResponse{MaterializedViews: items, NextPageToken: token}, err
}

func (s *Service) UpdateMaterializedView(_ context.Context, r *pb.UpdateMaterializedViewRequest) (*longrunningpb.Operation, error) {
	now := s.operationTime()
	return s.updateDefinition(r.GetMaterializedView().GetName(), "materializedViews", &pb.MaterializedView{}, r.GetMaterializedView(), &pb.UpdateMaterializedViewMetadata{OriginalRequest: r, StartTime: now, EndTime: now}, r.GetUpdateMask().GetPaths())
}

func (s *Service) DeleteMaterializedView(_ context.Context, r *pb.DeleteMaterializedViewRequest) (*emptypb.Empty, error) {
	return s.deleteDefinition(r.GetName(), "materializedViews", &pb.MaterializedView{})
}
