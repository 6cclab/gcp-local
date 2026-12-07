// Package datastream serves the Datastream API (datastream.googleapis.com v1):
// private connections, connection profiles and streams, stored with their
// states. Nothing is replicated: a RUNNING stream moves no data. Passwords in
// connection profiles are input-only, as in Datastream, and never stored.
package datastream

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	pb "cloud.google.com/go/datastream/apiv1/datastreampb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/lro"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
)

const migrationKey = "datastream"

var migrations = []string{`
CREATE TABLE datastream_resources (
	name TEXT PRIMARY KEY,
	kind TEXT NOT NULL,
	parent TEXT NOT NULL,
	spec BLOB NOT NULL
);
CREATE INDEX datastream_parent ON datastream_resources(kind, parent, name);
` + lro.Schema("datastream_operations")}

var resourceID = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)

// The collections, as they appear in resource names.
const (
	privateConnections = "privateConnections"
	connectionProfiles = "connectionProfiles"
	streams            = "streams"
)

type Service struct {
	pb.UnimplementedDatastreamServer
	*lro.Store
	stateDir string
	now      func() time.Time
	mu       sync.Mutex
	dbs      map[string]*sql.DB
}

// Open opens Datastream. A nil clock uses time.Now.
func Open(stateDir string, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{stateDir: stateDir, now: now, dbs: map[string]*sql.DB{}}
	s.Store = &lro.Store{Table: "datastream_operations", Lock: &s.mu, DB: s.db}
	return s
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
	if err := h.Register(pb.File_google_cloud_datastream_v1_datastream_proto.Services().ByName("Datastream"), s); err != nil {
		return nil, err
	}
	if err := s.Store.RegisterRegionalREST(h, true); err != nil {
		return nil, err
	}
	return h, nil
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

func (s *Service) parent(raw string) (project, parent string, err error) {
	p := strings.Split(raw, "/")
	if len(p) != 4 || p[0] != "projects" || p[2] != "locations" || p[3] == "global" || !resourceID.MatchString(p[3]) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT/locations/REGION.", raw)
	}
	project, ok := gcplocal.ResolveProject(s.stateDir, p[1])
	if !ok {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid project in %q.", raw)
	}
	return project, "projects/" + project + "/locations/" + p[3], nil
}

func (s *Service) name(raw, kind string) (project, parent, name string, err error) {
	p, id, ok := strings.Cut(raw, "/"+kind+"/")
	if !ok || !resourceID.MatchString(id) {
		return "", "", "", status.Errorf(codes.InvalidArgument, "Invalid resource name %q.", raw)
	}
	project, parent, err = s.parent(p)
	return project, parent, parent + "/" + kind + "/" + id, err
}

type reader interface {
	QueryRow(string, ...any) *sql.Row
}

func read[M proto.Message](db reader, name string, out M) (M, error) {
	var spec []byte
	err := db.QueryRow(`SELECT spec FROM datastream_resources WHERE name = ?`, name).Scan(&spec)
	if err == sql.ErrNoRows {
		return out, status.Errorf(codes.NotFound, "Resource '%s' was not found", name)
	}
	if err != nil {
		return out, err
	}
	return out, proto.Unmarshal(spec, out)
}

func get[M proto.Message](s *Service, raw, kind string, out M) (M, error) {
	project, _, name, err := s.name(raw, kind)
	if err != nil {
		return out, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return out, err
	}
	return read(db, name, out)
}

// list returns a page of one kind under parent, in name order.
func list[M proto.Message](s *Service, rawParent, kind string, size int32, token string, newM func() M) ([]M, string, error) {
	project, parent, err := s.parent(rawParent)
	if err != nil {
		return nil, "", err
	}
	if size <= 0 || size > 1000 {
		size = 1000
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, "", err
	}
	rows, err := db.Query(`SELECT name, spec FROM datastream_resources WHERE kind = ? AND parent = ? AND name > ? ORDER BY name LIMIT ?`, kind, parent, token, size+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []M
	var last, next string
	for rows.Next() {
		if len(out) == int(size) {
			next = last
			break
		}
		var spec []byte
		if err := rows.Scan(&last, &spec); err != nil {
			return nil, "", err
		}
		m := newM()
		if err := proto.Unmarshal(spec, m); err != nil {
			return nil, "", err
		}
		out = append(out, m)
	}
	return out, next, rows.Err()
}

func write(tx *sql.Tx, name, kind, parent string, m proto.Message) error {
	spec, err := proto.Marshal(m)
	if err == nil {
		_, err = tx.Exec(`INSERT INTO datastream_resources (name, kind, parent, spec) VALUES (?, ?, ?, ?)
			ON CONFLICT(name) DO UPDATE SET spec = excluded.spec`, name, kind, parent, spec)
	}
	return err
}

// exists reports whether a resource of kind is stored under name.
func exists(tx reader, name string) (bool, error) {
	var n int
	err := tx.QueryRow(`SELECT COUNT(*) FROM datastream_resources WHERE name = ?`, name).Scan(&n)
	return n > 0, err
}

// referenced reports the first resource whose stored spec names target.
func referenced(tx *sql.Tx, target string) (string, error) {
	rows, err := tx.Query(`SELECT name, spec FROM datastream_resources WHERE name != ?`, target)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var spec []byte
		if err := rows.Scan(&name, &spec); err != nil {
			return "", err
		}
		if strings.Contains(string(spec), target) {
			return name, nil
		}
	}
	return "", rows.Err()
}

// clearPasswords empties every field named password: Datastream never
// returns them.
func clearPasswords(m protoreflect.Message) {
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.Name() == "password" && fd.Kind() == protoreflect.StringKind:
			m.Clear(fd)
		case fd.Message() != nil && !fd.IsList() && !fd.IsMap():
			clearPasswords(v.Message())
		case fd.Message() != nil && fd.IsList():
			for i := 0; i < v.List().Len(); i++ {
				clearPasswords(v.List().Get(i).Message())
			}
		}
		return true
	})
}

func (s *Service) mutate(project, parent, target, verb string, apply func(*sql.Tx, *timestamppb.Timestamp) (proto.Message, error)) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := timestamppb.New(s.now())
	response, err := apply(tx, now)
	if err != nil {
		return nil, err
	}
	meta, err := anypb.New(&pb.OperationMetadata{Target: target, Verb: verb, CreateTime: now, EndTime: now, ApiVersion: "v1"})
	if err != nil {
		return nil, err
	}
	op := &longrunningpb.Operation{Name: parent + "/operations/operation-" + strings.ToLower(rand.Text())}
	op.Metadata = meta
	if err := s.Store.FinishLocked(tx, op, response, nil); err != nil {
		return nil, err
	}
	return op, tx.Commit()
}

func (s *Service) create(rawParent, kind, id string, m proto.Message, validate func(*sql.Tx) error, setName func(string)) (*longrunningpb.Operation, error) {
	project, parent, err := s.parent(rawParent)
	if err != nil {
		return nil, err
	}
	if !resourceID.MatchString(id) {
		return nil, status.Error(codes.InvalidArgument, "Use an ID of up to 63 lowercase letters, digits or hyphens, starting with a letter and ending with a letter or digit.")
	}
	name := parent + "/" + kind + "/" + id
	setName(name)
	return s.mutate(project, parent, name, "create", func(tx *sql.Tx, now *timestamppb.Timestamp) (proto.Message, error) {
		if ok, err := exists(tx, name); err != nil {
			return nil, err
		} else if ok {
			return nil, status.Errorf(codes.AlreadyExists, "Resource '%s' already exists", name)
		}
		if validate != nil {
			if err := validate(tx); err != nil {
				return nil, err
			}
		}
		r := m.ProtoReflect()
		r.Set(r.Descriptor().Fields().ByName("create_time"), protoreflect.ValueOfMessage(now.ProtoReflect()))
		r.Set(r.Descriptor().Fields().ByName("update_time"), protoreflect.ValueOfMessage(now.ProtoReflect()))
		clearPasswords(r)
		return m, write(tx, name, kind, parent, m)
	})
}

func (s *Service) remove(raw, kind string, force bool) (*longrunningpb.Operation, error) {
	project, parent, name, err := s.name(raw, kind)
	if err != nil {
		return nil, err
	}
	return s.mutate(project, parent, name, "delete", func(tx *sql.Tx, _ *timestamppb.Timestamp) (proto.Message, error) {
		if ok, err := exists(tx, name); err != nil {
			return nil, err
		} else if !ok {
			return nil, status.Errorf(codes.NotFound, "Resource '%s' was not found", name)
		}
		if !force {
			if user, err := referenced(tx, name); err != nil {
				return nil, err
			} else if user != "" {
				return nil, status.Errorf(codes.FailedPrecondition, "Resource '%s' is used by '%s'.", name, user)
			}
		}
		_, err := tx.Exec(`DELETE FROM datastream_resources WHERE name = ?`, name)
		return &emptypb.Empty{}, err
	})
}

// requireRef checks a referenced resource exists in the same project.
func requireRef(tx *sql.Tx, ref, kind string) error {
	if ref == "" {
		return nil
	}
	if !strings.Contains(ref, "/"+kind+"/") {
		return status.Errorf(codes.InvalidArgument, "Invalid %s reference %q.", kind, ref)
	}
	if ok, err := exists(tx, ref); err != nil {
		return err
	} else if !ok {
		return status.Errorf(codes.NotFound, "Resource '%s' was not found", ref)
	}
	return nil
}

// Private connections.

func (s *Service) GetPrivateConnection(_ context.Context, r *pb.GetPrivateConnectionRequest) (*pb.PrivateConnection, error) {
	return get(s, r.GetName(), privateConnections, &pb.PrivateConnection{})
}

func (s *Service) ListPrivateConnections(_ context.Context, r *pb.ListPrivateConnectionsRequest) (*pb.ListPrivateConnectionsResponse, error) {
	items, next, err := list(s, r.GetParent(), privateConnections, r.GetPageSize(), r.GetPageToken(), func() *pb.PrivateConnection { return &pb.PrivateConnection{} })
	return &pb.ListPrivateConnectionsResponse{PrivateConnections: items, NextPageToken: next}, err
}

func (s *Service) CreatePrivateConnection(_ context.Context, r *pb.CreatePrivateConnectionRequest) (*longrunningpb.Operation, error) {
	c := proto.CloneOf(r.GetPrivateConnection())
	if c == nil || c.VpcPeeringConfig == nil && c.PscInterfaceConfig == nil {
		return nil, status.Error(codes.InvalidArgument, "A private connection needs a vpc_peering_config or a psc_interface_config.")
	}
	c.State, c.Error = pb.PrivateConnection_CREATED, nil
	return s.create(r.GetParent(), privateConnections, r.GetPrivateConnectionId(), c, nil, func(n string) { c.Name = n })
}

func (s *Service) DeletePrivateConnection(_ context.Context, r *pb.DeletePrivateConnectionRequest) (*longrunningpb.Operation, error) {
	return s.remove(r.GetName(), privateConnections, r.GetForce())
}

// Connection profiles.

func (s *Service) GetConnectionProfile(_ context.Context, r *pb.GetConnectionProfileRequest) (*pb.ConnectionProfile, error) {
	return get(s, r.GetName(), connectionProfiles, &pb.ConnectionProfile{})
}

func (s *Service) ListConnectionProfiles(_ context.Context, r *pb.ListConnectionProfilesRequest) (*pb.ListConnectionProfilesResponse, error) {
	items, next, err := list(s, r.GetParent(), connectionProfiles, r.GetPageSize(), r.GetPageToken(), func() *pb.ConnectionProfile { return &pb.ConnectionProfile{} })
	return &pb.ListConnectionProfilesResponse{ConnectionProfiles: items, NextPageToken: next}, err
}

func (s *Service) CreateConnectionProfile(_ context.Context, r *pb.CreateConnectionProfileRequest) (*longrunningpb.Operation, error) {
	p := proto.CloneOf(r.GetConnectionProfile())
	if p == nil || p.Profile == nil {
		return nil, status.Error(codes.InvalidArgument, "A connection profile needs a source or destination profile.")
	}
	return s.create(r.GetParent(), connectionProfiles, r.GetConnectionProfileId(), p, func(tx *sql.Tx) error {
		return requireRef(tx, p.GetPrivateConnectivity().GetPrivateConnection(), privateConnections)
	}, func(n string) { p.Name = n })
}

func (s *Service) UpdateConnectionProfile(_ context.Context, r *pb.UpdateConnectionProfileRequest) (*longrunningpb.Operation, error) {
	in := r.GetConnectionProfile()
	project, parent, name, err := s.name(in.GetName(), connectionProfiles)
	if err != nil {
		return nil, err
	}
	return s.mutate(project, parent, name, "update", func(tx *sql.Tx, now *timestamppb.Timestamp) (proto.Message, error) {
		p, err := read(tx, name, &pb.ConnectionProfile{})
		if err != nil {
			return nil, err
		}
		if err := rest.ApplyMask(p, proto.Clone(in), r.GetUpdateMask().GetPaths(), "name", "create_time", "update_time"); err != nil {
			return nil, err
		}
		if err := requireRef(tx, p.GetPrivateConnectivity().GetPrivateConnection(), privateConnections); err != nil {
			return nil, err
		}
		p.UpdateTime = now
		clearPasswords(p.ProtoReflect())
		return p, write(tx, name, connectionProfiles, parent, p)
	})
}

func (s *Service) DeleteConnectionProfile(_ context.Context, r *pb.DeleteConnectionProfileRequest) (*longrunningpb.Operation, error) {
	return s.remove(r.GetName(), connectionProfiles, false)
}

// Streams.

func (s *Service) GetStream(_ context.Context, r *pb.GetStreamRequest) (*pb.Stream, error) {
	return get(s, r.GetName(), streams, &pb.Stream{})
}

func (s *Service) ListStreams(_ context.Context, r *pb.ListStreamsRequest) (*pb.ListStreamsResponse, error) {
	items, next, err := list(s, r.GetParent(), streams, r.GetPageSize(), r.GetPageToken(), func() *pb.Stream { return &pb.Stream{} })
	return &pb.ListStreamsResponse{Streams: items, NextPageToken: next}, err
}

func checkStreamRefs(tx *sql.Tx, st *pb.Stream) error {
	src, dst := st.GetSourceConfig().GetSourceConnectionProfile(), st.GetDestinationConfig().GetDestinationConnectionProfile()
	if src == "" || dst == "" {
		return status.Error(codes.InvalidArgument, "A stream needs a source and a destination connection profile.")
	}
	if err := requireRef(tx, src, connectionProfiles); err != nil {
		return err
	}
	return requireRef(tx, dst, connectionProfiles)
}

// CreateStream stores a stream NOT_STARTED, or RUNNING if the request asks:
// Datastream starts a stream created with state RUNNING.
func (s *Service) CreateStream(_ context.Context, r *pb.CreateStreamRequest) (*longrunningpb.Operation, error) {
	st := proto.CloneOf(r.GetStream())
	if st == nil {
		return nil, status.Error(codes.InvalidArgument, "Specify the stream to create.")
	}
	switch st.State {
	case pb.Stream_STATE_UNSPECIFIED, pb.Stream_NOT_STARTED:
		st.State = pb.Stream_NOT_STARTED
	case pb.Stream_RUNNING:
	default:
		return nil, status.Errorf(codes.InvalidArgument, "A stream can be created NOT_STARTED or RUNNING, not %s.", st.State)
	}
	st.Errors = nil
	return s.create(r.GetParent(), streams, r.GetStreamId(), st, func(tx *sql.Tx) error { return checkStreamRefs(tx, st) }, func(n string) { st.Name = n })
}

// stateChanges are the state transitions UpdateStream allows.
var stateChanges = map[pb.Stream_State][]pb.Stream_State{
	pb.Stream_NOT_STARTED: {pb.Stream_RUNNING},
	pb.Stream_RUNNING:     {pb.Stream_PAUSED},
	pb.Stream_PAUSED:      {pb.Stream_RUNNING},
}

func (s *Service) UpdateStream(_ context.Context, r *pb.UpdateStreamRequest) (*longrunningpb.Operation, error) {
	in := r.GetStream()
	project, parent, name, err := s.name(in.GetName(), streams)
	if err != nil {
		return nil, err
	}
	return s.mutate(project, parent, name, "update", func(tx *sql.Tx, now *timestamppb.Timestamp) (proto.Message, error) {
		st, err := read(tx, name, &pb.Stream{})
		if err != nil {
			return nil, err
		}
		from := st.State
		if err := rest.ApplyMask(st, proto.Clone(in), r.GetUpdateMask().GetPaths(), "name", "create_time", "update_time", "errors"); err != nil {
			return nil, err
		}
		if st.State != from {
			allowed := false
			for _, to := range stateChanges[from] {
				allowed = allowed || st.State == to
			}
			if !allowed {
				return nil, status.Errorf(codes.FailedPrecondition, "A stream can't go from %s to %s.", from, st.State)
			}
		}
		if err := checkStreamRefs(tx, st); err != nil {
			return nil, err
		}
		st.UpdateTime = now
		return st, write(tx, name, streams, parent, st)
	})
}

func (s *Service) DeleteStream(_ context.Context, r *pb.DeleteStreamRequest) (*longrunningpb.Operation, error) {
	return s.remove(r.GetName(), streams, true)
}
