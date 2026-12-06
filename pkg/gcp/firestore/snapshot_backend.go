package firestore

import (
	"context"

	"cloud.google.com/go/firestore/apiv1/admin/adminpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// SnapshotBackend gives the Firestore Admin API access to the Datastore-mode
// emulator. Both emulators see the same state directory.
type SnapshotBackend interface {
	ExportSnapshot(ctx context.Context, database, parent, name string) error
	ImportSnapshot(ctx context.Context, database, metadata string) error
	DeleteSnapshotDatabase(ctx context.Context, database string) error
}

// SetDatastoreSnapshots connects the Datastore-mode emulator.
func (s *Service) SetDatastoreSnapshots(backend SnapshotBackend) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.datastoreSnapshots = backend
}

func (s *Service) exportSnapshot(ctx context.Context, d *adminpb.Database, parent, name string) error {
	if d.GetType() == adminpb.Database_DATASTORE_MODE {
		s.mu.Lock()
		backend := s.datastoreSnapshots
		s.mu.Unlock()
		if backend == nil {
			return status.Error(codes.FailedPrecondition, "Datastore is disabled.")
		}
		return backend.ExportSnapshot(ctx, d.GetName(), parent, name)
	}
	addr, err := s.wait(ctx)
	if err != nil {
		return err
	}
	return s.exportTo(ctx, addr, d.GetName(), parent, name)
}

func (s *Service) importSnapshot(ctx context.Context, d *adminpb.Database, metadata string) error {
	if d.GetType() == adminpb.Database_DATASTORE_MODE {
		s.mu.Lock()
		backend := s.datastoreSnapshots
		s.mu.Unlock()
		if backend == nil {
			return status.Error(codes.FailedPrecondition, "Datastore is disabled.")
		}
		return backend.ImportSnapshot(ctx, d.GetName(), metadata)
	}
	addr, err := s.wait(ctx)
	if err != nil {
		return err
	}
	return s.importFrom(ctx, addr, d.GetName(), metadata)
}
