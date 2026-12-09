package vpcaccess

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
	pb "cloud.google.com/go/vpcaccess/apiv1/vpcaccesspb"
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

const migrationKey = "vpcaccess"

var migrations = []string{`
CREATE TABLE vpcaccess_connectors (
	name TEXT PRIMARY KEY,
	parent TEXT NOT NULL,
	network TEXT NOT NULL,
	cidr TEXT NOT NULL,
	spec BLOB NOT NULL
);
CREATE INDEX vpcaccess_parent ON vpcaccess_connectors(parent, name);
CREATE UNIQUE INDEX vpcaccess_ranges ON vpcaccess_connectors(parent, network, cidr) WHERE cidr <> '';
` + lro.Schema("vpcaccess_operations")}

type Service struct {
	pb.UnimplementedVpcAccessServiceServer
	*lro.Store
	stateDir string
	now      func() time.Time
	mu       sync.Mutex
	dbs      map[string]*sql.DB
}

// Open opens Serverless VPC Access. A nil clock uses time.Now.
func Open(stateDir string, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{stateDir: stateDir, now: now, dbs: map[string]*sql.DB{}}
	s.Store = &lro.Store{Table: "vpcaccess_operations", Lock: &s.mu, DB: s.db}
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
	service := pb.File_google_cloud_vpcaccess_v1_vpc_access_proto.Services().ByName("VpcAccessService")
	if err := h.Register(service, s); err != nil {
		return nil, err
	}
	if err := s.registerPatch(h); err != nil {
		return nil, err
	}
	if err := s.Store.RegisterRegionalREST(h, false); err != nil {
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
	if len(p) != 4 || p[0] != "projects" || p[2] != "locations" || p[3] == "global" || !regionID.MatchString(p[3]) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT/locations/REGION.", raw)
	}
	project, ok := gcplocal.ResolveProject(s.stateDir, p[1])
	if !ok {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid project in %q.", raw)
	}
	return project, "projects/" + project + "/locations/" + p[3], nil
}

func (s *Service) name(raw string) (project, parent, name string, err error) {
	p, id, ok := strings.Cut(raw, "/connectors/")
	if !ok || !connectorID.MatchString(id) {
		return "", "", "", status.Errorf(codes.InvalidArgument, "Invalid connector name %q.", raw)
	}
	project, parent, err = s.parent(p)
	return project, parent, parent + "/connectors/" + id, err
}

type connectorReader interface {
	QueryRow(string, ...any) *sql.Row
}

func readConnector(db connectorReader, name string) (*pb.Connector, error) {
	var spec []byte
	err := db.QueryRow(`SELECT spec FROM vpcaccess_connectors WHERE name = ?`, name).Scan(&spec)
	if err == sql.ErrNoRows {
		return nil, status.Errorf(codes.NotFound, "Connector %s was not found.", name)
	}
	if err != nil {
		return nil, err
	}
	out := &pb.Connector{}
	return out, proto.Unmarshal(spec, out)
}

func (s *Service) GetConnector(_ context.Context, r *pb.GetConnectorRequest) (*pb.Connector, error) {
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
	return readConnector(db, name)
}

func (s *Service) ListConnectors(_ context.Context, r *pb.ListConnectorsRequest) (*pb.ListConnectorsResponse, error) {
	project, parent, err := s.parent(r.GetParent())
	if err != nil {
		return nil, err
	}
	size, token := r.GetPageSize(), r.GetPageToken()
	if size < 0 || (token != "" && !strings.HasPrefix(token, parent+"/connectors/")) {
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
	rows, err := db.Query(`SELECT spec FROM vpcaccess_connectors WHERE parent = ? AND name > ? ORDER BY name LIMIT ?`, parent, token, size+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &pb.ListConnectorsResponse{}
	for rows.Next() {
		if len(out.Connectors) == int(size) {
			out.NextPageToken = out.Connectors[len(out.Connectors)-1].Name
			break
		}
		var spec []byte
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		c := &pb.Connector{}
		if err := proto.Unmarshal(spec, c); err != nil {
			return nil, err
		}
		out.Connectors = append(out.Connectors, c)
	}
	return out, rows.Err()
}

func (s *Service) CreateConnector(_ context.Context, r *pb.CreateConnectorRequest) (*longrunningpb.Operation, error) {
	project, parent, err := s.parent(r.GetParent())
	if err != nil {
		return nil, err
	}
	if !connectorID.MatchString(r.GetConnectorId()) {
		return nil, status.Error(codes.InvalidArgument, "Connector ID must be 2 to 25 lowercase letters, digits or hyphens, starting with a letter and ending with a letter or digit.")
	}
	if r.GetConnector() == nil {
		return nil, status.Error(codes.InvalidArgument, "Specify the connector to create.")
	}
	c := proto.CloneOf(r.GetConnector())
	c.Name = parent + "/connectors/" + r.GetConnectorId()
	if err := connectorDefaults(c, project); err != nil {
		return nil, err
	}
	return s.mutate(project, parent, c.Name, "CreateConnector", func(tx *sql.Tx) (proto.Message, error) {
		var conflict string
		key := networkKey(c.Network, project)
		err := tx.QueryRow(`SELECT name FROM vpcaccess_connectors WHERE name = ? OR
			(parent = ? AND network = ? AND cidr = ? AND cidr <> '') ORDER BY name LIMIT 1`, c.Name, parent, key, c.IpCidrRange).Scan(&conflict)
		if err == nil {
			if conflict == c.Name {
				return nil, status.Errorf(codes.AlreadyExists, "Connector %s already exists.", c.Name)
			}
			return nil, status.Errorf(codes.AlreadyExists, "IP range %s is already in use by connector %s.", c.IpCidrRange, conflict)
		}
		if err != sql.ErrNoRows {
			return nil, err
		}
		spec, err := proto.Marshal(c)
		if err != nil {
			return nil, err
		}
		_, err = tx.Exec(`INSERT INTO vpcaccess_connectors (name, parent, network, cidr, spec) VALUES (?, ?, ?, ?, ?)`, c.Name, parent, key, c.IpCidrRange, spec)
		return c, err
	})
}

func (s *Service) DeleteConnector(_ context.Context, r *pb.DeleteConnectorRequest) (*longrunningpb.Operation, error) {
	project, parent, name, err := s.name(r.GetName())
	if err != nil {
		return nil, err
	}
	return s.mutate(project, parent, name, "DeleteConnector", func(tx *sql.Tx) (proto.Message, error) {
		if _, err := readConnector(tx, name); err != nil {
			return nil, err
		}
		_, err := tx.Exec(`DELETE FROM vpcaccess_connectors WHERE name = ?`, name)
		return &emptypb.Empty{}, err
	})
}

func (s *Service) mutate(project, parent, name, method string, apply func(*sql.Tx) (proto.Message, error)) (*longrunningpb.Operation, error) {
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
	response, err := apply(tx)
	if err != nil {
		return nil, err
	}
	now := timestamppb.New(s.now())
	meta, err := anypb.New(&pb.OperationMetadata{Target: name, Method: "google.cloud.vpcaccess.v1.VpcAccessService." + method, CreateTime: now, EndTime: now})
	if err != nil {
		return nil, err
	}
	op := &longrunningpb.Operation{Name: parent + "/operations/" + rand.Text(), Metadata: meta}
	if err := s.Store.FinishLocked(tx, op, response, nil); err != nil {
		return nil, err
	}
	return op, tx.Commit()
}
