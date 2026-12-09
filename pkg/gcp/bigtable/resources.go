package bigtable

import (
	"context"
	"database/sql"
	"strings"

	pb "cloud.google.com/go/bigtable/admin/apiv2/adminpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

type tableAdminServer struct {
	pb.UnimplementedBigtableTableAdminServer
	s *Service
}

func (s *Service) resourceDB(name string) (*sql.DB, instanceName, error) {
	parts := strings.Split(name, "/")
	if len(parts) < 4 {
		return nil, instanceName{}, status.Error(codes.InvalidArgument, "An instance resource name is required.")
	}
	n, err := parseInstance(strings.Join(parts[:4], "/"))
	if err != nil {
		return nil, n, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, _, err := s.instanceLocked(n)
	return db, n, err
}

func (s *Service) ensureTable(ctx context.Context, name string) error {
	if _, ok := parseTable(name); !ok {
		return status.Errorf(codes.InvalidArgument, "Invalid table name %q.", name)
	}
	if _, err := s.wait(ctx); err != nil {
		return status.Error(codes.Unavailable, err.Error())
	}
	_, err := s.tables.GetTable(ctx, &pb.GetTableRequest{Name: name})
	return err
}

func makeResourceName(parent, collection, id string) (string, error) {
	if !tableIDPattern.MatchString(id) {
		return "", status.Errorf(codes.InvalidArgument, "Invalid %s ID %q.", collection, id)
	}
	return parent + "/" + collection + "/" + id, nil
}

func resourceParent(name, collection string) (string, error) {
	parent, id, ok := strings.Cut(name, "/"+collection+"/")
	if !ok || !tableIDPattern.MatchString(id) {
		return "", status.Errorf(codes.InvalidArgument, "Invalid %s name %q.", collection, name)
	}
	return parent, nil
}

func (s *Service) createDefinition(ctx context.Context, parent, name string, spec, metadata proto.Message, underTable bool) (*longrunningpb.Operation, error) {
	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	db, n, err := s.resourceDB(parent)
	if err != nil {
		return nil, err
	}
	if underTable {
		if err := s.ensureTable(ctx, parent); err != nil {
			return nil, err
		}
	} else if parent != n.String() {
		return nil, status.Error(codes.InvalidArgument, "An instance resource name is required.")
	}
	if err := gcplocal.Record(db, name, spec, nil, nil, false); err != nil {
		return nil, err
	}
	return s.Store.Complete(n.String(), spec, metadata)
}

func (s *Service) getDefinition(name, collection string, spec proto.Message) error {
	if _, err := resourceParent(name, collection); err != nil {
		return err
	}
	db, _, err := s.resourceDB(name)
	if err != nil {
		return err
	}
	return gcplocal.ReadRecord(db, name, spec, nil)
}

func listDefinitions[T proto.Message](s *Service, parent, collection string, makeMessage func() T, size int32, token string) ([]T, string, error) {
	db, _, err := s.resourceDB(parent)
	if err != nil {
		return nil, "", err
	}
	specs, err := gcplocal.ListRecords(db, parent+"/"+collection+"/", makeMessage)
	if err != nil {
		return nil, "", err
	}
	return gcplocal.Page(size, token, specs)
}

func (s *Service) updateDefinition(name, collection string, current, update, metadata proto.Message, paths []string) (*longrunningpb.Operation, error) {
	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	if err := s.getDefinition(name, collection, current); err != nil {
		return nil, err
	}
	if err := rest.ApplyMask(current, update, snake(paths), "name", "etag"); err != nil {
		return nil, err
	}
	db, n, err := s.resourceDB(name)
	if err != nil {
		return nil, err
	}
	if err := gcplocal.Record(db, name, current, nil, nil, true); err != nil {
		return nil, err
	}
	return s.Store.Complete(n.String(), current, metadata)
}

func (s *Service) deleteDefinition(name, collection string, spec proto.Message) (*emptypb.Empty, error) {
	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	if err := s.getDefinition(name, collection, spec); err != nil {
		return nil, err
	}
	if protected, ok := spec.(interface{ GetDeletionProtection() bool }); ok && protected.GetDeletionProtection() {
		return nil, status.Errorf(codes.FailedPrecondition, "Deletion protection is enabled for %s.", name)
	}
	db, _, err := s.resourceDB(name)
	if err != nil {
		return nil, err
	}
	if err := gcplocal.DeleteRecord(db, name); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

func (s *Service) operationTime() *timestamppb.Timestamp { return timestamppb.New(s.opts.Now()) }
