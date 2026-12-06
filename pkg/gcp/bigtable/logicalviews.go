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

func (s *Service) CreateLogicalView(ctx context.Context, r *pb.CreateLogicalViewRequest) (*longrunningpb.Operation, error) {
	if r.GetLogicalView() == nil {
		return nil, status.Error(codes.InvalidArgument, "A LogicalView definition is required.")
	}
	name, err := makeResourceName(r.GetParent(), "logicalViews", r.GetLogicalViewId())
	if err != nil {
		return nil, err
	}
	spec := proto.Clone(r.GetLogicalView()).(*pb.LogicalView)
	spec.Name = name
	now := s.operationTime()
	return s.createDefinition(ctx, r.GetParent(), name, spec, &pb.CreateLogicalViewMetadata{OriginalRequest: r, StartTime: now, EndTime: now}, false)
}

func (s *Service) GetLogicalView(_ context.Context, r *pb.GetLogicalViewRequest) (*pb.LogicalView, error) {
	spec := &pb.LogicalView{}
	return spec, s.getDefinition(r.GetName(), "logicalViews", spec)
}

func (s *Service) ListLogicalViews(_ context.Context, r *pb.ListLogicalViewsRequest) (*pb.ListLogicalViewsResponse, error) {
	items, token, err := listDefinitions(s, r.GetParent(), "logicalViews", func() *pb.LogicalView { return &pb.LogicalView{} }, r.GetPageSize(), r.GetPageToken())
	return &pb.ListLogicalViewsResponse{LogicalViews: items, NextPageToken: token}, err
}

func (s *Service) UpdateLogicalView(_ context.Context, r *pb.UpdateLogicalViewRequest) (*longrunningpb.Operation, error) {
	now := s.operationTime()
	return s.updateDefinition(r.GetLogicalView().GetName(), "logicalViews", &pb.LogicalView{}, r.GetLogicalView(), &pb.UpdateLogicalViewMetadata{OriginalRequest: r, StartTime: now, EndTime: now}, r.GetUpdateMask().GetPaths())
}

func (s *Service) DeleteLogicalView(_ context.Context, r *pb.DeleteLogicalViewRequest) (*emptypb.Empty, error) {
	return s.deleteDefinition(r.GetName(), "logicalViews", &pb.LogicalView{})
}
