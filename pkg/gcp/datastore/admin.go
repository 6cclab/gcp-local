package datastore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"log"
	"time"

	"cloud.google.com/go/datastore/admin/apiv1/adminpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/lro"
	"github.com/6cclab/stackyard/pkg/local"
)

const indexBuildTime = time.Second

type adminServer struct {
	adminpb.UnimplementedDatastoreAdminServer
	s *Service
}

func (s *Service) db(project string) (*sql.DB, error) {
	if err := gcplocal.ValidateProjectID(project); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if db := s.dbs[project]; db != nil {
		return db, nil
	}
	db, err := gcplocal.OpenProjectDB(s.stateDir, project)
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, "datastore", []string{`
CREATE TABLE ds_indexes (id TEXT PRIMARY KEY, spec BLOB NOT NULL);
` + lro.Schema("ds_operations")}); err != nil {
		db.Close()
		return nil, err
	}
	s.dbs[project] = db
	return db, nil
}

func listIndexes(db *sql.DB) ([]*adminpb.Index, error) {
	rows, err := db.Query(`SELECT spec FROM ds_indexes ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var indexes []*adminpb.Index
	for rows.Next() {
		idx := &adminpb.Index{}
		var spec []byte
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		if err := protojson.Unmarshal(spec, idx); err != nil {
			return nil, err
		}
		indexes = append(indexes, idx)
	}
	return indexes, rows.Err()
}

func getIndex(db *sql.DB, id string) (*adminpb.Index, error) {
	idx := &adminpb.Index{}
	var b []byte
	err := db.QueryRow(`SELECT spec FROM ds_indexes WHERE id = ?`, id).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Errorf(codes.NotFound, "Index %s does not exist.", id)
	}
	if err != nil {
		return nil, err
	}
	return idx, protojson.Unmarshal(b, idx)
}

func saveIndex(db *sql.DB, idx *adminpb.Index) error {
	spec, err := protojson.Marshal(idx)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO ds_indexes(id, spec) VALUES (?, ?) ON CONFLICT(id) DO UPDATE SET spec = excluded.spec`, idx.IndexId, spec)
	return err
}

func newID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (a *adminServer) CreateIndex(_ context.Context, req *adminpb.CreateIndexRequest) (*longrunningpb.Operation, error) {
	in := req.GetIndex()
	if in.GetKind() == "" || len(in.GetProperties()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "The index needs a kind and indexed properties.")
	}
	idx := proto.Clone(in).(*adminpb.Index)
	if idx.Ancestor == adminpb.Index_ANCESTOR_MODE_UNSPECIFIED {
		idx.Ancestor = adminpb.Index_NONE
	}
	for _, p := range idx.Properties {
		if p.GetName() == "" {
			return nil, status.Error(codes.InvalidArgument, "Each indexed property needs a name.")
		}
		if p.GetDirection() == adminpb.Index_DIRECTION_UNSPECIFIED {
			p.Direction = adminpb.Index_ASCENDING
		}
	}
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, err := a.s.db(req.GetProjectId())
	if err != nil {
		return nil, err
	}
	idx.ProjectId, idx.IndexId, idx.State = req.GetProjectId(), "", adminpb.Index_CREATING
	indexes, err := listIndexes(db)
	if err != nil {
		return nil, err
	}
	for _, existing := range indexes {
		existing.IndexId, existing.State = "", idx.State
		if proto.Equal(existing, idx) {
			return nil, status.Error(codes.AlreadyExists, "This index already exists.")
		}
	}
	idx.IndexId = newID()
	if err := saveIndex(db, idx); err != nil {
		return nil, err
	}
	return a.startIndexOp(db, idx, adminpb.OperationType_CREATE_INDEX)
}

func (a *adminServer) GetIndex(_ context.Context, req *adminpb.GetIndexRequest) (*adminpb.Index, error) {
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, err := a.s.db(req.GetProjectId())
	if err != nil {
		return nil, err
	}
	return getIndex(db, req.GetIndexId())
}

func (a *adminServer) ListIndexes(_ context.Context, req *adminpb.ListIndexesRequest) (*adminpb.ListIndexesResponse, error) {
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, err := a.s.db(req.GetProjectId())
	if err != nil {
		return nil, err
	}
	indexes, err := listIndexes(db)
	return &adminpb.ListIndexesResponse{Indexes: indexes}, err
}

func (a *adminServer) DeleteIndex(_ context.Context, req *adminpb.DeleteIndexRequest) (*longrunningpb.Operation, error) {
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, err := a.s.db(req.GetProjectId())
	if err != nil {
		return nil, err
	}
	idx, err := getIndex(db, req.GetIndexId())
	if err != nil {
		return nil, err
	}
	idx.State = adminpb.Index_DELETING
	if err := saveIndex(db, idx); err != nil {
		return nil, err
	}
	return a.startIndexOp(db, idx, adminpb.OperationType_DELETE_INDEX)
}

func (a *adminServer) startIndexOp(db *sql.DB, idx *adminpb.Index, typ adminpb.OperationType) (*longrunningpb.Operation, error) {
	return a.startOp(db, idx.ProjectId, &adminpb.IndexOperationMetadata{
		Common: &adminpb.CommonMetadata{
			StartTime: timestamppb.New(a.s.opts.Now()), OperationType: typ, State: adminpb.CommonMetadata_PROCESSING,
		},
		IndexId: idx.IndexId,
	})
}

func (a *adminServer) startOp(db *sql.DB, project string, msg proto.Message) (*longrunningpb.Operation, error) {
	md, err := anypb.New(msg)
	if err != nil {
		return nil, err
	}
	op := &longrunningpb.Operation{Name: "projects/" + project + "/operations/" + newID(), Metadata: md}
	return op, a.s.ops.SaveLocked(db, op)
}

func (s *Service) adminLoop() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			if err := s.Tick(s.ctx); err != nil && s.ctx.Err() == nil {
				log.Printf("datastore: Admin operations: %v", err)
			}
		}
	}
}

// Tick advances Datastore Admin operations using the service clock.
func (s *Service) Tick(ctx context.Context) error {
	s.tickMu.Lock()
	defer s.tickMu.Unlock()
	projects, err := gcplocal.ListProjects(s.stateDir)
	if err != nil {
		return err
	}
	for _, project := range projects {
		s.mu.Lock()
		db, err := s.db(project)
		var ops []*longrunningpb.Operation
		if err == nil {
			ops, err = s.ops.UnfinishedLocked(db)
		}
		s.mu.Unlock()
		if err != nil {
			return err
		}
		for _, op := range ops {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := s.advanceAdmin(ctx, db, op); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) advanceAdmin(ctx context.Context, db *sql.DB, op *longrunningpb.Operation) error {
	md := &adminpb.IndexOperationMetadata{}
	if err := op.Metadata.UnmarshalTo(md); err != nil {
		return s.advanceTransfer(ctx, db, op)
	}
	now := s.opts.Now()
	if now.Before(md.GetCommon().GetStartTime().AsTime().Add(indexBuildTime)) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx, err := getIndex(db, md.GetIndexId())
	if err != nil && status.Code(err) != codes.NotFound {
		return err
	}
	var opError *status.Status
	switch md.GetCommon().GetOperationType() {
	case adminpb.OperationType_CREATE_INDEX:
		if idx == nil || idx.State == adminpb.Index_DELETING {
			err = nil
			opError = status.New(codes.Canceled, "The index was deleted.")
		} else {
			idx.State = adminpb.Index_READY
			err = saveIndex(db, idx)
		}
	case adminpb.OperationType_DELETE_INDEX:
		if idx == nil {
			idx = &adminpb.Index{ProjectId: projectOf(op.GetName()), IndexId: md.GetIndexId(), State: adminpb.Index_DELETING}
		}
		_, err = db.Exec(`DELETE FROM ds_indexes WHERE id = ?`, idx.IndexId)
	}
	if err != nil {
		return err
	}
	md.Common.EndTime = timestamppb.New(now)
	md.Common.State = adminpb.CommonMetadata_SUCCESSFUL
	if opError != nil {
		md.Common.State = adminpb.CommonMetadata_CANCELLED
	}
	if err := op.Metadata.MarshalFrom(md); err != nil {
		return err
	}
	return s.ops.FinishLocked(db, op, idx, opError)
}
