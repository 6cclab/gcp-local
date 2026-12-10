// Package memorystore serves the Memorystore for Valkey API (memorystore.googleapis.com
// v1): instances, their Private Service Connect endpoints and their server CA.
// Instances are stored, not run: no Valkey server starts, so the endpoint
// addresses are made up. Memorystore for Redis (pkg/gcp/redis) runs real servers.
package memorystore

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/pem"
	"errors"
	"fmt"
	"hash/fnv"
	"math/big"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	pb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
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

const migrationKey = "memorystore"

var migrations = []string{`
CREATE TABLE memorystore_instances (
	name TEXT PRIMARY KEY,
	parent TEXT NOT NULL,
	spec BLOB NOT NULL,
	ca TEXT NOT NULL
);
CREATE INDEX memorystore_parent ON memorystore_instances(parent, name);
` + lro.Schema("memorystore_operations")}

var resourceID = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)

const (
	defaultEngineVersion = "VALKEY_7_2"
	valkeyPort           = 6379
)

type Service struct {
	pb.UnimplementedMemorystoreServer
	*lro.Store
	stateDir string
	now      func() time.Time
	mu       sync.Mutex
	dbs      map[string]*sql.DB
}

// Open opens Memorystore for Valkey. A nil clock uses time.Now.
func Open(stateDir string, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{stateDir: stateDir, now: now, dbs: map[string]*sql.DB{}}
	s.Store = &lro.Store{Table: "memorystore_operations", Lock: &s.mu, DB: s.db}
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
	service := pb.File_google_cloud_memorystore_v1_memorystore_proto.Services().ByName("Memorystore")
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
	p, id, ok := strings.Cut(raw, "/instances/")
	if !ok || !resourceID.MatchString(id) {
		return "", "", "", status.Errorf(codes.InvalidArgument, "Invalid instance name %q.", raw)
	}
	project, parent, err = s.parent(p)
	return project, parent, parent + "/instances/" + id, err
}

type reader interface {
	QueryRow(string, ...any) *sql.Row
}

func readInstance(db reader, name string) (*pb.Instance, string, error) {
	var spec []byte
	var ca string
	err := db.QueryRow(`SELECT spec, ca FROM memorystore_instances WHERE name = ?`, name).Scan(&spec, &ca)
	if err == sql.ErrNoRows {
		return nil, "", status.Errorf(codes.NotFound, "Resource '%s' was not found", name)
	}
	if err != nil {
		return nil, "", err
	}
	out := &pb.Instance{}
	return out, ca, proto.Unmarshal(spec, out)
}

func (s *Service) GetInstance(_ context.Context, r *pb.GetInstanceRequest) (*pb.Instance, error) {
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
	inst, _, err := readInstance(db, name)
	return inst, err
}

// GetCertificateAuthority returns the instance's server CA. Only instances with
// SERVER_AUTHENTICATION have one.
func (s *Service) GetCertificateAuthority(_ context.Context, r *pb.GetCertificateAuthorityRequest) (*pb.CertificateAuthority, error) {
	instance, ok := strings.CutSuffix(r.GetName(), "/certificateAuthority")
	if !ok {
		instance = r.GetName()
	}
	project, _, name, err := s.name(instance)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	_, ca, err := readInstance(db, name)
	if err != nil {
		return nil, err
	}
	out := &pb.CertificateAuthority{Name: name + "/certificateAuthority"}
	if ca != "" {
		out.ServerCa = &pb.CertificateAuthority_ManagedServerCa{ManagedServerCa: &pb.CertificateAuthority_ManagedCertificateAuthority{
			CaCerts: []*pb.CertificateAuthority_ManagedCertificateAuthority_CertChain{{Certificates: []string{ca}}},
		}}
	}
	return out, nil
}

// Filter and orderBy are ignored. Pages follow resource name order.
func (s *Service) ListInstances(_ context.Context, r *pb.ListInstancesRequest) (*pb.ListInstancesResponse, error) {
	project, parent, err := s.parent(r.GetParent())
	if err != nil {
		return nil, err
	}
	size, token := r.GetPageSize(), r.GetPageToken()
	if size < 0 || (token != "" && !strings.HasPrefix(token, parent+"/instances/")) {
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
	rows, err := db.Query(`SELECT spec FROM memorystore_instances WHERE parent = ? AND name > ? ORDER BY name LIMIT ?`, parent, token, size+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &pb.ListInstancesResponse{}
	for rows.Next() {
		if len(out.Instances) == int(size) {
			out.NextPageToken = out.Instances[len(out.Instances)-1].Name
			break
		}
		var spec []byte
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		inst := &pb.Instance{}
		if err := proto.Unmarshal(spec, inst); err != nil {
			return nil, err
		}
		out.Instances = append(out.Instances, inst)
	}
	return out, rows.Err()
}

func (s *Service) CreateInstance(_ context.Context, r *pb.CreateInstanceRequest) (*longrunningpb.Operation, error) {
	project, parent, err := s.parent(r.GetParent())
	if err != nil {
		return nil, err
	}
	if !resourceID.MatchString(r.GetInstanceId()) {
		return nil, status.Error(codes.InvalidArgument, "Use a lowercase instance ID of up to 63 letters, digits or hyphens, starting with a letter and ending with a letter or digit.")
	}
	if r.GetInstance() == nil {
		return nil, status.Error(codes.InvalidArgument, "Specify the instance to create.")
	}
	inst := proto.CloneOf(r.GetInstance())
	inst.Name = parent + "/instances/" + r.GetInstanceId()
	setDefaults(inst)
	if err := validate(inst); err != nil {
		return nil, err
	}
	var ca string
	if inst.TransitEncryptionMode == pb.Instance_SERVER_AUTHENTICATION {
		if ca, err = newCA(inst.Name, s.now()); err != nil {
			return nil, err
		}
	}
	return s.mutate(project, parent, inst.Name, "create", func(tx *sql.Tx, now *timestamppb.Timestamp) (proto.Message, error) {
		if _, _, err := readInstance(tx, inst.Name); err == nil {
			return nil, status.Errorf(codes.AlreadyExists, "Resource '%s' already exists", inst.Name)
		} else if status.Code(err) != codes.NotFound {
			return nil, err
		}
		inst.State, inst.Uid = pb.Instance_ACTIVE, uuid()
		inst.CreateTime, inst.UpdateTime = now, now
		inst.Endpoints = connect(inst, project)
		spec, err := proto.Marshal(inst)
		if err != nil {
			return nil, err
		}
		_, err = tx.Exec(`INSERT INTO memorystore_instances (name, parent, spec, ca) VALUES (?, ?, ?, ?)`, inst.Name, parent, spec, ca)
		return inst, err
	})
}

// The fields UpdateInstance changes; the API refuses the rest.
var updatable = map[string]bool{
	"labels": true, "replica_count": true, "shard_count": true, "node_type": true, "engine_version": true,
	"engine_configs": true, "persistence_config": true, "deletion_protection_enabled": true,
	"maintenance_policy": true, "automated_backup_config": true, "endpoints": true, "psc_auto_connections": true,
}

func (s *Service) UpdateInstance(_ context.Context, r *pb.UpdateInstanceRequest) (*longrunningpb.Operation, error) {
	in := r.GetInstance()
	project, parent, name, err := s.name(in.GetName())
	if err != nil {
		return nil, err
	}
	paths := r.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Specify the fields to update in update_mask.")
	}
	for _, path := range paths {
		top, _, _ := strings.Cut(path, ".")
		if !updatable[top] {
			return nil, status.Errorf(codes.InvalidArgument, "Field %s can't be updated.", path)
		}
	}
	return s.mutate(project, parent, name, "update", func(tx *sql.Tx, now *timestamppb.Timestamp) (proto.Message, error) {
		current, ca, err := readInstance(tx, name)
		if err != nil {
			return nil, err
		}
		if err := rest.ApplyMask(current, proto.Clone(in), paths); err != nil {
			return nil, err
		}
		if err := validate(current); err != nil {
			return nil, err
		}
		current.UpdateTime = now
		current.Endpoints = connect(current, project)
		spec, err := proto.Marshal(current)
		if err != nil {
			return nil, err
		}
		_, err = tx.Exec(`UPDATE memorystore_instances SET spec = ?, ca = ? WHERE name = ?`, spec, ca, name)
		return current, err
	})
}

func (s *Service) DeleteInstance(_ context.Context, r *pb.DeleteInstanceRequest) (*longrunningpb.Operation, error) {
	project, parent, name, err := s.name(r.GetName())
	if err != nil {
		return nil, err
	}
	return s.mutate(project, parent, name, "delete", func(tx *sql.Tx, _ *timestamppb.Timestamp) (proto.Message, error) {
		current, _, err := readInstance(tx, name)
		if err != nil {
			return nil, err
		}
		if current.GetDeletionProtectionEnabled() {
			return nil, status.Errorf(codes.FailedPrecondition, "The instance %s has deletion protection enabled. Disable it before deleting the instance.", name)
		}
		_, err = tx.Exec(`DELETE FROM memorystore_instances WHERE name = ?`, name)
		return &emptypb.Empty{}, err
	})
}

// setDefaults fills what the API fills when a create leaves it out.
func setDefaults(inst *pb.Instance) {
	if inst.Mode == pb.Instance_MODE_UNSPECIFIED {
		inst.Mode = pb.Instance_CLUSTER
	}
	if inst.EngineVersion == "" {
		inst.EngineVersion = defaultEngineVersion
	}
	if inst.NodeType == pb.Instance_NODE_TYPE_UNSPECIFIED {
		inst.NodeType = pb.Instance_HIGHMEM_MEDIUM
	}
	if inst.ReplicaCount == nil {
		inst.ReplicaCount = proto.Int32(0)
	}
	if inst.AuthorizationMode == pb.Instance_AUTHORIZATION_MODE_UNSPECIFIED {
		inst.AuthorizationMode = pb.Instance_AUTH_DISABLED
	}
	if inst.TransitEncryptionMode == pb.Instance_TRANSIT_ENCRYPTION_MODE_UNSPECIFIED {
		inst.TransitEncryptionMode = pb.Instance_TRANSIT_ENCRYPTION_DISABLED
	}
}

func validate(inst *pb.Instance) error {
	switch {
	case inst.ShardCount < 1:
		return status.Error(codes.InvalidArgument, "shard_count must be at least 1.")
	case inst.Mode == pb.Instance_CLUSTER_DISABLED && inst.ShardCount != 1:
		return status.Error(codes.InvalidArgument, "An instance with Cluster Mode Disabled has exactly one shard.")
	case inst.GetReplicaCount() < 0 || inst.GetReplicaCount() > 5:
		return status.Error(codes.InvalidArgument, "replica_count must be between 0 and 5.")
	}
	return nil
}

// connect gives each requested PSC auto connection its endpoints: a discovery
// endpoint in Cluster Mode, and a primary (and a reader, with replicas) with
// Cluster Mode Disabled, as Memorystore does. The addresses are derived from
// the instance and network, so they stay the same across updates.
func connect(inst *pb.Instance, project string) []*pb.Instance_InstanceEndpoint {
	types := []pb.ConnectionType{pb.ConnectionType_CONNECTION_TYPE_DISCOVERY}
	if inst.Mode == pb.Instance_CLUSTER_DISABLED {
		types = []pb.ConnectionType{pb.ConnectionType_CONNECTION_TYPE_PRIMARY}
		if inst.GetReplicaCount() > 0 {
			types = append(types, pb.ConnectionType_CONNECTION_TYPE_READER)
		}
	}
	region := strings.Split(inst.Name, "/")[3]
	var out []*pb.Instance_InstanceEndpoint
	for _, endpoint := range inst.Endpoints {
		seen := map[string]bool{}
		next := &pb.Instance_InstanceEndpoint{}
		for _, c := range endpoint.GetConnections() {
			auto := c.GetPscAutoConnection()
			if auto == nil {
				next.Connections = append(next.Connections, c)
				continue
			}
			key := auto.GetProjectId() + " " + auto.GetNetwork()
			if seen[key] {
				continue
			}
			seen[key] = true
			owner := auto.GetProjectId()
			if owner == "" {
				owner = project
			}
			for _, t := range types {
				id := fmt.Sprintf("%s-%s-%s", inst.Name, key, t)
				suffix := strings.ToLower(strings.TrimPrefix(t.String(), "CONNECTION_TYPE_"))
				next.Connections = append(next.Connections, &pb.Instance_ConnectionDetail{Connection: &pb.Instance_ConnectionDetail_PscAutoConnection{PscAutoConnection: &pb.PscAutoConnection{
					ProjectId:           auto.GetProjectId(),
					Network:             auto.GetNetwork(),
					PscConnectionId:     fmt.Sprint(hash(id)),
					IpAddress:           address(id),
					ForwardingRule:      fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/regions/%s/forwardingRules/sca-auto-fr-%x", owner, region, hash(id)%(1<<32)),
					ServiceAttachment:   fmt.Sprintf("projects/gcp-local-memorystore/regions/%s/serviceAttachments/%x-%s", region, hash(inst.Name)%(1<<32), suffix),
					PscConnectionStatus: pb.PscConnectionStatus_ACTIVE,
					ConnectionType:      t,
					Ports:               &pb.PscAutoConnection_Port{Port: valkeyPort},
				}}})
			}
		}
		out = append(out, next)
	}
	return out
}

func hash(s string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(s))
	return h.Sum64()
}

// address is a stable private address in 10.0.0.0/8, never .0 or .255.
func address(id string) string {
	h := hash(id)
	return fmt.Sprintf("10.%d.%d.%d", byte(h>>16), byte(h>>8), 1+byte(h)%254)
}

func uuid() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// newCA makes the instance's self-signed server CA, as a PEM certificate.
func newCA(name string, now time.Time) (string, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		return "", err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "gcp-local Memorystore CA", Organization: []string{name}},
		NotBefore: now.Add(-time.Minute).UTC(), NotAfter: now.AddDate(10, 0, 0).UTC(),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), nil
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
	op := &longrunningpb.Operation{Name: parent + "/operations/operation-" + strings.ToLower(rand.Text()), Metadata: meta}
	if err := s.Store.FinishLocked(tx, op, response, nil); err != nil {
		return nil, err
	}
	return op, tx.Commit()
}
