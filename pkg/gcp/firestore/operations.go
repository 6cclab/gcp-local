package firestore

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"strings"
	"time"

	"cloud.google.com/go/firestore/apiv1/admin/adminpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

const indexBuildTime = time.Second

func (a *adminServer) startOp(db resourceWriter, database string, md proto.Message) (*longrunningpb.Operation, error) {
	data, err := anypb.New(md)
	if err != nil {
		return nil, err
	}
	op := &longrunningpb.Operation{Name: database + "/operations/" + randomHex(12), Metadata: data}
	return op, a.s.SaveLocked(db, op)
}

func (s *Service) adminLoop() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			if err := s.Tick(s.ctx); err != nil && s.ctx.Err() == nil {
				log.Printf("firestore: Admin operations: %v", err)
			}
		}
	}
}

// Tick advances pending Admin operations and backup schedules using the service clock.
func (s *Service) Tick(ctx context.Context) error {
	s.tickMu.Lock()
	defer s.tickMu.Unlock()
	s.pruneWriteIdentities(s.opts.Now())
	projects, err := gcplocal.ListProjects(s.stateDir)
	if err != nil {
		return err
	}
	var errs []error
	for _, project := range projects {
		s.mu.Lock()
		db, err := s.db(project)
		var ops []*longrunningpb.Operation
		if err == nil {
			ops, err = s.UnfinishedLocked(db)
		}
		s.mu.Unlock()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, op := range ops {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			errs = append(errs, s.advanceOperation(ctx, db, op))
		}
		errs = append(errs, s.runSchedules(ctx, db, project))
	}
	return errors.Join(errs...)
}

func (s *Service) advanceOperation(ctx context.Context, db *sql.DB, op *longrunningpb.Operation) error {
	md, err := op.Metadata.UnmarshalNew()
	if err != nil {
		return err
	}
	now := timestamppb.New(s.opts.Now())
	database, _, _ := strings.Cut(op.Name, "/operations/")
	var result proto.Message
	switch m := md.(type) {
	case *adminpb.IndexOperationMetadata:
		if now.AsTime().Before(m.GetStartTime().AsTime().Add(indexBuildTime)) {
			return nil
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		idx := &adminpb.Index{}
		found, err := load(db, "fs_indexes", m.Index, idx)
		switch {
		case err != nil:
			return err
		case !found:
			m.State = adminpb.OperationState_CANCELLED
			err = status.Error(codes.Canceled, "The index was deleted.")
		default:
			idx.State = adminpb.Index_READY
			if err := save(db, "fs_indexes", idx.Name, idx); err != nil {
				return err
			}
			m.State = adminpb.OperationState_SUCCESSFUL
		}
		m.EndTime = now
		return s.finishAdminOp(db, op, m, idx, err)
	case *adminpb.ExportDocumentsMetadata:
		result, err = s.exportDocuments(ctx, database, m)
		m.EndTime, m.OperationState = now, operationState(err)
	case *adminpb.ImportDocumentsMetadata:
		result, err = s.importDocuments(ctx, database, m)
		m.EndTime, m.OperationState = now, operationState(err)
	case *adminpb.RestoreDatabaseMetadata:
		result, err = s.restoreDatabase(ctx, database, op.Name, m)
		m.EndTime, m.OperationState = now, operationState(err)
	default:
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.finishAdminOp(db, op, md, result, err); err != nil {
		return err
	}
	if _, ok := md.(*adminpb.RestoreDatabaseMetadata); ok {
		_, err = db.Exec(`DELETE FROM fs_restore_requests WHERE name = ?`, op.Name)
		return err
	}
	return nil
}

func operationState(err error) adminpb.OperationState {
	if err != nil {
		return adminpb.OperationState_FAILED
	}
	return adminpb.OperationState_SUCCESSFUL
}

func (s *Service) finishAdminOp(db *sql.DB, op *longrunningpb.Operation, md, result proto.Message, err error) error {
	if e := op.Metadata.MarshalFrom(md); e != nil {
		return e
	}
	if err != nil {
		st := status.Convert(err)
		if st.Code() == codes.Unknown {
			st = status.New(codes.Internal, err.Error())
		}
		return s.FinishLocked(db, op, nil, st)
	}
	return s.FinishLocked(db, op, result, nil)
}
