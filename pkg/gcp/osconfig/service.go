// Package osconfig serves OS Config patch deployments (osconfig.googleapis.com
// v1): stored, paused and resumed, but never run, since VMs aren't patched.
// Patch jobs answer 501.
package osconfig

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	pb "cloud.google.com/go/osconfig/apiv1/osconfigpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
)

const migrationKey = "osconfig"

var migrations = []string{`
CREATE TABLE osconfig_patch_deployments (
	id TEXT PRIMARY KEY,
	spec BLOB NOT NULL
);
`}

var deploymentID = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

type Service struct {
	pb.UnimplementedOsConfigServiceServer
	stateDir string
	now      func() time.Time
	mu       sync.Mutex
	dbs      map[string]*sql.DB
}

// Open opens OS Config. A nil clock uses time.Now.
func Open(stateDir string, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{stateDir: stateDir, now: now, dbs: map[string]*sql.DB{}}
}

func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	clear(s.dbs)
	return errors.Join(errs...)
}

func (s *Service) Handler() (http.Handler, error) {
	h := &rest.Handler{}
	return h, h.Register(pb.File_google_cloud_osconfig_v1_osconfig_service_proto.Services().ByName("OsConfigService"), s)
}

func (s *Service) db(project string) (*sql.DB, error) {
	if db := s.dbs[project]; db != nil {
		return db, nil
	}
	db, err := gcplocal.OpenProjectDB(s.stateDir, project)
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, migrationKey, migrations); err != nil {
		db.Close()
		return nil, err
	}
	s.dbs[project] = db
	return db, nil
}

func (s *Service) project(raw string) (string, error) {
	id, ok := strings.CutPrefix(raw, "projects/")
	if !ok || id == "" || strings.Contains(id, "/") {
		return "", status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT.", raw)
	}
	project, ok := gcplocal.ResolveProject(s.stateDir, id)
	if !ok {
		return "", status.Errorf(codes.PermissionDenied, "Project %s not found or permission denied.", id)
	}
	return project, nil
}

func (s *Service) name(raw string) (project, id string, err error) {
	parent, id, ok := strings.Cut(raw, "/patchDeployments/")
	if !ok || !deploymentID.MatchString(id) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid patch deployment name %q.", raw)
	}
	project, err = s.project(parent)
	return project, id, err
}

type reader interface {
	QueryRow(string, ...any) *sql.Row
}

func read(db reader, project, id string) (*pb.PatchDeployment, error) {
	var spec []byte
	err := db.QueryRow(`SELECT spec FROM osconfig_patch_deployments WHERE id = ?`, id).Scan(&spec)
	if err == sql.ErrNoRows {
		return nil, status.Errorf(codes.NotFound, "Patch deployment projects/%s/patchDeployments/%s was not found.", project, id)
	}
	if err != nil {
		return nil, err
	}
	d := &pb.PatchDeployment{}
	return d, proto.Unmarshal(spec, d)
}

func validate(d *pb.PatchDeployment) error {
	switch {
	case d.GetInstanceFilter() == nil:
		return status.Error(codes.InvalidArgument, "A patch deployment needs an instance_filter.")
	case d.GetSchedule() == nil:
		return status.Error(codes.InvalidArgument, "A patch deployment needs a one_time_schedule or a recurring_schedule.")
	}
	return nil
}

func (s *Service) CreatePatchDeployment(_ context.Context, r *pb.CreatePatchDeploymentRequest) (*pb.PatchDeployment, error) {
	project, err := s.project(r.GetParent())
	if err != nil {
		return nil, err
	}
	id := r.GetPatchDeploymentId()
	if !deploymentID.MatchString(id) {
		return nil, status.Error(codes.InvalidArgument, "The patch deployment ID must be 1 to 63 lowercase letters, digits or hyphens, starting with a letter and ending with a letter or digit.")
	}
	d := proto.CloneOf(r.GetPatchDeployment())
	if d == nil {
		d = &pb.PatchDeployment{}
	}
	if err := validate(d); err != nil {
		return nil, err
	}
	now := timestamppb.New(s.now())
	d.Name, d.State = "projects/"+project+"/patchDeployments/"+id, pb.PatchDeployment_ACTIVE
	d.CreateTime, d.UpdateTime, d.LastExecuteTime = now, now, nil
	return d, s.write(project, func(tx *sql.Tx) error {
		if _, err := read(tx, project, id); err == nil {
			return status.Errorf(codes.AlreadyExists, "Patch deployment %s already exists.", d.Name)
		} else if status.Code(err) != codes.NotFound {
			return err
		}
		return insert(tx, id, d)
	})
}

func (s *Service) GetPatchDeployment(_ context.Context, r *pb.GetPatchDeploymentRequest) (*pb.PatchDeployment, error) {
	project, id, err := s.name(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	return read(db, project, id)
}

// ListPatchDeployments lists in ID order.
func (s *Service) ListPatchDeployments(_ context.Context, r *pb.ListPatchDeploymentsRequest) (*pb.ListPatchDeploymentsResponse, error) {
	project, err := s.project(r.GetParent())
	if err != nil {
		return nil, err
	}
	size := r.GetPageSize()
	if size <= 0 || size > 100 {
		size = 100
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT id, spec FROM osconfig_patch_deployments WHERE id > ? ORDER BY id LIMIT ?`, r.GetPageToken(), size+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &pb.ListPatchDeploymentsResponse{}
	var last string
	for rows.Next() {
		if len(out.PatchDeployments) == int(size) {
			out.NextPageToken = last
			break
		}
		var spec []byte
		if err := rows.Scan(&last, &spec); err != nil {
			return nil, err
		}
		d := &pb.PatchDeployment{}
		if err := proto.Unmarshal(spec, d); err != nil {
			return nil, err
		}
		out.PatchDeployments = append(out.PatchDeployments, d)
	}
	return out, rows.Err()
}

func (s *Service) UpdatePatchDeployment(_ context.Context, r *pb.UpdatePatchDeploymentRequest) (*pb.PatchDeployment, error) {
	in := r.GetPatchDeployment()
	project, id, err := s.name(in.GetName())
	if err != nil {
		return nil, err
	}
	paths := r.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		paths = []string{"description", "instance_filter", "patch_config", "duration", "one_time_schedule", "recurring_schedule", "rollout"}
	}
	var out *pb.PatchDeployment
	err = s.write(project, func(tx *sql.Tx) error {
		d, err := read(tx, project, id)
		if err != nil {
			return err
		}
		if err := rest.ApplyMask(d, proto.Clone(in), paths, "name", "create_time", "update_time", "last_execute_time", "state"); err != nil {
			return err
		}
		if err := validate(d); err != nil {
			return err
		}
		d.UpdateTime = timestamppb.New(s.now())
		out = d
		return update(tx, id, d)
	})
	return out, err
}

func (s *Service) DeletePatchDeployment(_ context.Context, r *pb.DeletePatchDeploymentRequest) (*emptypb.Empty, error) {
	project, id, err := s.name(r.GetName())
	if err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, s.write(project, func(tx *sql.Tx) error {
		if _, err := read(tx, project, id); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM osconfig_patch_deployments WHERE id = ?`, id)
		return err
	})
}

func (s *Service) PausePatchDeployment(_ context.Context, r *pb.PausePatchDeploymentRequest) (*pb.PatchDeployment, error) {
	return s.setState(r.GetName(), pb.PatchDeployment_ACTIVE, pb.PatchDeployment_PAUSED)
}

func (s *Service) ResumePatchDeployment(_ context.Context, r *pb.ResumePatchDeploymentRequest) (*pb.PatchDeployment, error) {
	return s.setState(r.GetName(), pb.PatchDeployment_PAUSED, pb.PatchDeployment_ACTIVE)
}

func (s *Service) setState(name string, from, to pb.PatchDeployment_State) (*pb.PatchDeployment, error) {
	project, id, err := s.name(name)
	if err != nil {
		return nil, err
	}
	var out *pb.PatchDeployment
	err = s.write(project, func(tx *sql.Tx) error {
		d, err := read(tx, project, id)
		if err != nil {
			return err
		}
		if d.State != from {
			return status.Errorf(codes.FailedPrecondition, "Patch deployment %s is %s.", d.Name, d.State)
		}
		d.State, d.UpdateTime = to, timestamppb.New(s.now())
		out = d
		return update(tx, id, d)
	})
	return out, err
}

func insert(tx *sql.Tx, id string, d *pb.PatchDeployment) error {
	spec, err := proto.Marshal(d)
	if err == nil {
		_, err = tx.Exec(`INSERT INTO osconfig_patch_deployments (id, spec) VALUES (?, ?)`, id, spec)
	}
	return err
}

func update(tx *sql.Tx, id string, d *pb.PatchDeployment) error {
	spec, err := proto.Marshal(d)
	if err == nil {
		_, err = tx.Exec(`UPDATE osconfig_patch_deployments SET spec = ? WHERE id = ?`, spec, id)
	}
	return err
}

func (s *Service) write(project string, apply func(*sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := apply(tx); err != nil {
		return err
	}
	return tx.Commit()
}
