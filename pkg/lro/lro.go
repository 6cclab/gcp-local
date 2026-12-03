// Package lro stores long-running operations (google.longrunning) in a
// service's project databases and serves the Operations API for them.
// A service embeds *Store; operation names are
// projects/{project}/{collection}/{id}/operations/{id}, where the collection
// is locations (Cloud Run, functions) or databases (Firestore).
package lro

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	"local-stack/pkg/localstack"
)

// Schema creates an operations table; add it to the service's migrations.
func Schema(table string) string {
	return "CREATE TABLE " + table + " (\n\tname TEXT PRIMARY KEY,\n\tspec TEXT NOT NULL\n);\n"
}

// Store keeps operations in Table. Lock is the owning service's lock, which
// guards DB; methods named *Locked expect the caller to hold it.
type Store struct {
	longrunningpb.UnimplementedOperationsServer

	Table string
	Lock  sync.Locker
	DB    func(project string) (*sql.DB, error)

	mu      sync.Mutex
	changed chan struct{} // closed and replaced when an operation finishes
}

// SaveLocked inserts or replaces an operation.
func (st *Store) SaveLocked(db *sql.DB, op *longrunningpb.Operation) error {
	data, err := protojson.Marshal(op)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO `+st.Table+` (name, spec) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET spec = excluded.spec`, op.Name, string(data))
	return err
}

// FinishLocked completes an operation with a response, or with an error when
// st is set, and wakes WaitOperation callers.
func (st *Store) FinishLocked(db *sql.DB, op *longrunningpb.Operation, res proto.Message, s *status.Status) error {
	op.Done = true
	if s != nil {
		op.Result = &longrunningpb.Operation_Error{Error: s.Proto()}
	} else {
		a, err := anypb.New(res)
		if err != nil {
			return err
		}
		op.Result = &longrunningpb.Operation_Response{Response: a}
	}
	err := st.SaveLocked(db, op)
	st.mu.Lock()
	if st.changed != nil {
		close(st.changed)
	}
	st.changed = make(chan struct{})
	st.mu.Unlock()
	return err
}

// UnfinishedLocked returns a project's operations that aren't done: after a
// restart, the ones local-stack stopped in the middle of.
func (st *Store) UnfinishedLocked(db *sql.DB) ([]*longrunningpb.Operation, error) {
	ops, err := st.listLocked(db, "")
	var open []*longrunningpb.Operation
	for _, op := range ops {
		if !op.Done {
			open = append(open, op)
		}
	}
	return open, err
}

func (st *Store) listLocked(db *sql.DB, prefix string) ([]*longrunningpb.Operation, error) {
	rows, err := db.Query(`SELECT spec FROM `+st.Table+` WHERE name LIKE ? ORDER BY name`, prefix+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*longrunningpb.Operation
	for rows.Next() {
		var spec string
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		var op longrunningpb.Operation
		if err := protojson.Unmarshal([]byte(spec), &op); err != nil {
			return nil, err
		}
		out = append(out, &op)
	}
	return out, rows.Err()
}

// projectDB checks a name starts projects/{project}/{collection}/{id} and
// returns the project's database.
func (st *Store) projectDB(name string, parts int) (*sql.DB, error) {
	p := strings.Split(name, "/")
	if len(p) != parts || p[0] != "projects" || p[2] == "" || p[3] == "" || (parts == 6 && p[4] != "operations") {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid name %q.", name)
	}
	if localstack.ValidateProjectID(p[1]) != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid project ID in %q.", name)
	}
	return st.DB(p[1])
}

func (st *Store) getLocked(name string) (*longrunningpb.Operation, error) {
	db, err := st.projectDB(name, 6)
	if err != nil {
		return nil, err
	}
	var spec string
	err = db.QueryRow(`SELECT spec FROM `+st.Table+` WHERE name = ?`, name).Scan(&spec)
	if err == sql.ErrNoRows {
		return nil, status.Errorf(codes.NotFound, "Operation %s doesn't exist.", name)
	}
	if err != nil {
		return nil, err
	}
	var op longrunningpb.Operation
	if err := protojson.Unmarshal([]byte(spec), &op); err != nil {
		return nil, err
	}
	return &op, nil
}

func (st *Store) GetOperation(_ context.Context, r *longrunningpb.GetOperationRequest) (*longrunningpb.Operation, error) {
	st.Lock.Lock()
	defer st.Lock.Unlock()
	return st.getLocked(r.GetName())
}

// ListOperations lists the operations under projects/{p}/{collection}/{id}.
func (st *Store) ListOperations(_ context.Context, r *longrunningpb.ListOperationsRequest) (*longrunningpb.ListOperationsResponse, error) {
	st.Lock.Lock()
	defer st.Lock.Unlock()
	db, err := st.projectDB(r.GetName(), 4)
	if err != nil {
		return nil, err
	}
	ops, err := st.listLocked(db, r.GetName()+"/operations/")
	return &longrunningpb.ListOperationsResponse{Operations: ops}, err
}

// WaitOperation waits until the operation is done or the timeout (default
// one minute) passes, and returns it either way.
func (st *Store) WaitOperation(ctx context.Context, r *longrunningpb.WaitOperationRequest) (*longrunningpb.Operation, error) {
	timeout := time.Minute
	if r.GetTimeout() != nil {
		timeout = r.GetTimeout().AsDuration()
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		st.mu.Lock()
		if st.changed == nil {
			st.changed = make(chan struct{})
		}
		changed := st.changed
		st.mu.Unlock()
		st.Lock.Lock()
		op, err := st.getLocked(r.GetName())
		st.Lock.Unlock()
		if err != nil || op.Done {
			return op, err
		}
		select {
		case <-changed:
		case <-deadline.C:
			return op, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
