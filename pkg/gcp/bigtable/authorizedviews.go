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

func (a *tableAdminServer) CreateAuthorizedView(ctx context.Context, r *pb.CreateAuthorizedViewRequest) (*longrunningpb.Operation, error) {
	if r.GetAuthorizedView().GetSubsetView() == nil {
		return nil, status.Error(codes.InvalidArgument, "A AuthorizedView definition is required.")
	}
	name, err := makeResourceName(r.GetParent(), "authorizedViews", r.GetAuthorizedViewId())
	if err != nil {
		return nil, err
	}
	spec := proto.Clone(r.GetAuthorizedView()).(*pb.AuthorizedView)
	spec.Name = name
	now := a.s.operationTime()
	return a.s.createDefinition(ctx, r.GetParent(), name, spec, &pb.CreateAuthorizedViewMetadata{OriginalRequest: r, RequestTime: now, FinishTime: now}, true)
}

func (a *tableAdminServer) GetAuthorizedView(_ context.Context, r *pb.GetAuthorizedViewRequest) (*pb.AuthorizedView, error) {
	spec := &pb.AuthorizedView{}
	return spec, a.s.getDefinition(r.GetName(), "authorizedViews", spec)
}

func (a *tableAdminServer) ListAuthorizedViews(_ context.Context, r *pb.ListAuthorizedViewsRequest) (*pb.ListAuthorizedViewsResponse, error) {
	items, token, err := listDefinitions(a.s, r.GetParent(), "authorizedViews", func() *pb.AuthorizedView { return &pb.AuthorizedView{} }, r.GetPageSize(), r.GetPageToken())
	return &pb.ListAuthorizedViewsResponse{AuthorizedViews: items, NextPageToken: token}, err
}

func (a *tableAdminServer) UpdateAuthorizedView(_ context.Context, r *pb.UpdateAuthorizedViewRequest) (*longrunningpb.Operation, error) {
	now := a.s.operationTime()
	return a.s.updateDefinition(r.GetAuthorizedView().GetName(), "authorizedViews", &pb.AuthorizedView{}, r.GetAuthorizedView(), &pb.UpdateAuthorizedViewMetadata{OriginalRequest: r, RequestTime: now, FinishTime: now}, r.GetUpdateMask().GetPaths())
}

func (a *tableAdminServer) DeleteAuthorizedView(_ context.Context, r *pb.DeleteAuthorizedViewRequest) (*emptypb.Empty, error) {
	return a.s.deleteDefinition(r.GetName(), "authorizedViews", &pb.AuthorizedView{})
}
