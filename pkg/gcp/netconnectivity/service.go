package netconnectivity

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	pb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/lro"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
)

const migrationKey = "netconnectivity"

var migrations = []string{`
CREATE TABLE netconnectivity_policies (
	name TEXT PRIMARY KEY,
	parent TEXT NOT NULL,
	network TEXT NOT NULL,
	service_class TEXT NOT NULL,
	spec BLOB NOT NULL
);
CREATE INDEX netconnectivity_parent ON netconnectivity_policies(parent, name);
CREATE UNIQUE INDEX netconnectivity_network_class ON netconnectivity_policies(parent, network, service_class);
` + lro.Schema("netconnectivity_operations")}

type Service struct {
	pb.UnimplementedCrossNetworkAutomationServiceServer
	*lro.Store
	stateDir string
	now      func() time.Time
	mu       sync.Mutex
	dbs      map[string]*sql.DB
}

// Open opens Network Connectivity. A nil clock uses time.Now.
func Open(stateDir string, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{stateDir: stateDir, now: now, dbs: map[string]*sql.DB{}}
	s.Store = &lro.Store{Table: "netconnectivity_operations", Lock: &s.mu, DB: s.db}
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
	service := pb.File_google_cloud_networkconnectivity_v1_cross_network_automation_proto.Services().ByName("CrossNetworkAutomationService")
	if err := h.Register(service, s); err != nil {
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

func (s *Service) name(raw string) (project, parent, name string, err error) {
	p, id, ok := strings.Cut(raw, "/serviceConnectionPolicies/")
	if !ok || !resourceID.MatchString(id) {
		return "", "", "", status.Errorf(codes.InvalidArgument, "Invalid service connection policy name %q.", raw)
	}
	project, parent, err = s.parent(p)
	return project, parent, parent + "/serviceConnectionPolicies/" + id, err
}

type policyReader interface {
	QueryRow(string, ...any) *sql.Row
}

func readPolicy(db policyReader, name string) (*pb.ServiceConnectionPolicy, error) {
	var spec []byte
	err := db.QueryRow(`SELECT spec FROM netconnectivity_policies WHERE name = ?`, name).Scan(&spec)
	if err == sql.ErrNoRows {
		return nil, status.Errorf(codes.NotFound, "Service connection policy %s was not found.", name)
	}
	if err != nil {
		return nil, err
	}
	out := &pb.ServiceConnectionPolicy{}
	return out, proto.Unmarshal(spec, out)
}

func (s *Service) GetServiceConnectionPolicy(_ context.Context, r *pb.GetServiceConnectionPolicyRequest) (*pb.ServiceConnectionPolicy, error) {
	project, _, name, err := s.name(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	return readPolicy(db, name)
}

// Filter and orderBy are ignored. Pages follow resource name order.
func (s *Service) ListServiceConnectionPolicies(_ context.Context, r *pb.ListServiceConnectionPoliciesRequest) (*pb.ListServiceConnectionPoliciesResponse, error) {
	project, parent, err := s.parent(r.GetParent())
	if err != nil {
		return nil, err
	}
	size, token := r.GetPageSize(), r.GetPageToken()
	if size < 0 || (token != "" && !strings.HasPrefix(token, parent+"/serviceConnectionPolicies/")) {
		return nil, status.Error(codes.InvalidArgument, "Specify a nonnegative page size and a page token from this list.")
	}
	if size == 0 {
		size = 100
	}
	size = min(size, 1000)
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT spec FROM netconnectivity_policies WHERE parent = ? AND name > ? ORDER BY name LIMIT ?`, parent, token, size+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &pb.ListServiceConnectionPoliciesResponse{}
	for rows.Next() {
		if len(out.ServiceConnectionPolicies) == int(size) {
			out.NextPageToken = out.ServiceConnectionPolicies[len(out.ServiceConnectionPolicies)-1].Name
			break
		}
		var spec []byte
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		p := &pb.ServiceConnectionPolicy{}
		if err := proto.Unmarshal(spec, p); err != nil {
			return nil, err
		}
		out.ServiceConnectionPolicies = append(out.ServiceConnectionPolicies, p)
	}
	return out, rows.Err()
}

func (s *Service) CreateServiceConnectionPolicy(_ context.Context, r *pb.CreateServiceConnectionPolicyRequest) (*longrunningpb.Operation, error) {
	project, parent, err := s.parent(r.GetParent())
	if err != nil {
		return nil, err
	}
	if !resourceID.MatchString(r.GetServiceConnectionPolicyId()) {
		return nil, status.Error(codes.InvalidArgument, "Use a lowercase service connection policy ID of up to 63 letters, digits or hyphens, starting with a letter and ending with a letter or digit.")
	}
	if r.GetServiceConnectionPolicy() == nil {
		return nil, status.Error(codes.InvalidArgument, "Specify the service connection policy to create.")
	}
	p := proto.CloneOf(r.GetServiceConnectionPolicy())
	if err := validatePolicy(p); err != nil {
		return nil, err
	}
	p.Name = parent + "/serviceConnectionPolicies/" + r.GetServiceConnectionPolicyId()
	p.Infrastructure, p.PscConnections = pb.Infrastructure_PSC, nil
	return s.mutate(project, parent, p.Name, "create", func(tx *sql.Tx, now *timestamppb.Timestamp) (proto.Message, error) {
		key := networkKey(p.Network, project)
		var conflict string
		err := tx.QueryRow(`SELECT name FROM netconnectivity_policies WHERE name = ? OR
			(parent = ? AND network = ? AND service_class = ?) ORDER BY name LIMIT 1`, p.Name, parent, key, p.ServiceClass).Scan(&conflict)
		if err == nil {
			if conflict == p.Name {
				return nil, status.Errorf(codes.AlreadyExists, "Service connection policy %s already exists.", p.Name)
			}
			return nil, status.Errorf(codes.AlreadyExists, "A service connection policy already exists for network %s, service class %s, and region %s.", p.Network, p.ServiceClass, parent[strings.LastIndex(parent, "/")+1:])
		}
		if err != sql.ErrNoRows {
			return nil, err
		}
		p.CreateTime, p.UpdateTime, p.Etag = now, now, proto.String(rand.Text())
		spec, err := proto.Marshal(p)
		if err != nil {
			return nil, err
		}
		_, err = tx.Exec(`INSERT INTO netconnectivity_policies (name, parent, network, service_class, spec) VALUES (?, ?, ?, ?, ?)`, p.Name, parent, key, p.ServiceClass, spec)
		return p, err
	})
}

func (s *Service) UpdateServiceConnectionPolicy(_ context.Context, r *pb.UpdateServiceConnectionPolicyRequest) (*longrunningpb.Operation, error) {
	p := r.GetServiceConnectionPolicy()
	project, parent, name, err := s.name(p.GetName())
	if err != nil {
		return nil, err
	}
	paths := r.GetUpdateMask().GetPaths()
	if len(paths) == 0 || len(paths) == 1 && paths[0] == "*" {
		paths = []string{"description", "labels", "psc_config"}
	}
	for _, path := range paths {
		switch path {
		case "description", "labels", "psc_config", "psc_config.subnetworks", "psc_config.limit",
			"psc_config.producer_instance_location", "psc_config.allowed_google_producers_resource_hierarchy_level":
		default:
			return nil, status.Errorf(codes.InvalidArgument, "Field %s can't be updated.", path)
		}
	}
	return s.mutate(project, parent, name, "update", func(tx *sql.Tx, now *timestamppb.Timestamp) (proto.Message, error) {
		current, err := readPolicy(tx, name)
		if err != nil {
			return nil, err
		}
		if err := checkEtag(current, p.GetEtag()); err != nil {
			return nil, err
		}
		if err := rest.ApplyMask(current, proto.Clone(p), paths); err != nil {
			return nil, err
		}
		if err := validatePolicy(current); err != nil {
			return nil, err
		}
		current.UpdateTime, current.Etag = now, proto.String(rand.Text())
		spec, err := proto.Marshal(current)
		if err != nil {
			return nil, err
		}
		_, err = tx.Exec(`UPDATE netconnectivity_policies SET spec = ? WHERE name = ?`, spec, name)
		return current, err
	})
}

func (s *Service) DeleteServiceConnectionPolicy(_ context.Context, r *pb.DeleteServiceConnectionPolicyRequest) (*longrunningpb.Operation, error) {
	project, parent, name, err := s.name(r.GetName())
	if err != nil {
		return nil, err
	}
	return s.mutate(project, parent, name, "delete", func(tx *sql.Tx, _ *timestamppb.Timestamp) (proto.Message, error) {
		current, err := readPolicy(tx, name)
		if err != nil {
			return nil, err
		}
		if err := checkEtag(current, r.GetEtag()); err != nil {
			return nil, err
		}
		_, err = tx.Exec(`DELETE FROM netconnectivity_policies WHERE name = ?`, name)
		return &emptypb.Empty{}, err
	})
}

func checkEtag(p *pb.ServiceConnectionPolicy, etag string) error {
	if etag != "" && etag != p.GetEtag() {
		return status.Error(codes.Aborted, "The etag does not match. Fetch the latest policy and try again.")
	}
	return nil
}

func (s *Service) mutate(project, parent, name, verb string, apply func(*sql.Tx, *timestamppb.Timestamp) (proto.Message, error)) (*longrunningpb.Operation, error) {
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
	meta, err := anypb.New(&pb.OperationMetadata{Target: name, Verb: verb, CreateTime: now, EndTime: now, ApiVersion: "v1"})
	if err != nil {
		return nil, err
	}
	op := &longrunningpb.Operation{Name: parent + "/operations/" + rand.Text(), Metadata: meta}
	if err := s.Store.FinishLocked(tx, op, response, nil); err != nil {
		return nil, err
	}
	return op, tx.Commit()
}
