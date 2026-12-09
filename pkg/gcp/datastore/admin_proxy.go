package datastore

import (
	"strings"

	"cloud.google.com/go/datastore/admin/apiv1/adminpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

func (s *Service) adminHandlers() (*grpc.Server, *rest.Handler, error) {
	a := &adminServer{s: s}
	g := grpc.NewServer()
	adminpb.RegisterDatastoreAdminServer(g, a)
	longrunningpb.RegisterOperationsServer(g, s.ops)
	h := &rest.Handler{}
	sd := adminpb.File_google_datastore_admin_v1_datastore_admin_proto.Services().ByName("DatastoreAdmin")
	if err := h.Register(sd, a); err != nil {
		return nil, nil, err
	}
	ops := longrunningpb.File_google_longrunning_operations_proto.Services().ByName("Operations")
	for method, route := range map[string]string{
		"GetOperation": "/v1/{name=projects/*/operations/*}", "ListOperations": "/v1/{name=projects/*}/operations",
	} {
		rule := &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: route}}
		if err := h.AddRule(ops.Methods().ByName(protoreflect.Name(method)), rule, s.ops); err != nil {
			return nil, nil, err
		}
	}
	return g, h, nil
}

func isAdminPath(path string) bool {
	p := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(p) < 3 || p[0] != "v1" || p[1] != "projects" {
		return false
	}
	if len(p) == 3 {
		return strings.HasSuffix(p[2], ":export") || strings.HasSuffix(p[2], ":import")
	}
	return p[3] == "indexes" || p[3] == "operations"
}

func isAdminGRPC(path string) bool {
	return strings.HasPrefix(path, "/google.datastore.admin.v1.DatastoreAdmin/") ||
		strings.HasPrefix(path, "/google.longrunning.Operations/")
}
