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

func (a *tableAdminServer) CreateSchemaBundle(ctx context.Context, r *pb.CreateSchemaBundleRequest) (*longrunningpb.Operation, error) {
	if r.GetSchemaBundle() == nil {
		return nil, status.Error(codes.InvalidArgument, "A SchemaBundle definition is required.")
	}
	name, err := makeResourceName(r.GetParent(), "schemaBundles", r.GetSchemaBundleId())
	if err != nil {
		return nil, err
	}
	spec := proto.Clone(r.GetSchemaBundle()).(*pb.SchemaBundle)
	spec.Name = name
	now := a.s.operationTime()
	return a.s.createDefinition(ctx, r.GetParent(), name, spec, &pb.CreateSchemaBundleMetadata{Name: name, StartTime: now, EndTime: now}, true)
}

func (a *tableAdminServer) GetSchemaBundle(_ context.Context, r *pb.GetSchemaBundleRequest) (*pb.SchemaBundle, error) {
	spec := &pb.SchemaBundle{}
	return spec, a.s.getDefinition(r.GetName(), "schemaBundles", spec)
}

func (a *tableAdminServer) ListSchemaBundles(_ context.Context, r *pb.ListSchemaBundlesRequest) (*pb.ListSchemaBundlesResponse, error) {
	items, token, err := listDefinitions(a.s, r.GetParent(), "schemaBundles", func() *pb.SchemaBundle { return &pb.SchemaBundle{} }, r.GetPageSize(), r.GetPageToken())
	return &pb.ListSchemaBundlesResponse{SchemaBundles: items, NextPageToken: token}, err
}

func (a *tableAdminServer) UpdateSchemaBundle(_ context.Context, r *pb.UpdateSchemaBundleRequest) (*longrunningpb.Operation, error) {
	now := a.s.operationTime()
	return a.s.updateDefinition(r.GetSchemaBundle().GetName(), "schemaBundles", &pb.SchemaBundle{}, r.GetSchemaBundle(), &pb.UpdateSchemaBundleMetadata{Name: r.GetSchemaBundle().GetName(), StartTime: now, EndTime: now}, r.GetUpdateMask().GetPaths())
}

func (a *tableAdminServer) DeleteSchemaBundle(_ context.Context, r *pb.DeleteSchemaBundleRequest) (*emptypb.Empty, error) {
	return a.s.deleteDefinition(r.GetName(), "schemaBundles", &pb.SchemaBundle{})
}
