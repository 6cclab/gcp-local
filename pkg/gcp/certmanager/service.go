package certmanager

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	pb "cloud.google.com/go/certificatemanager/apiv1/certificatemanagerpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/lro"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
)

const migrationKey = "certmanager"

var migrations = []string{`
CREATE TABLE certmanager_resources (
	name TEXT PRIMARY KEY,
	collection TEXT NOT NULL,
	entry_match TEXT,
	spec BLOB NOT NULL
);
CREATE INDEX certmanager_collection ON certmanager_resources (collection, name);
CREATE UNIQUE INDEX certmanager_entry_match ON certmanager_resources (collection, entry_match);
CREATE TABLE certmanager_refs (
	resource TEXT NOT NULL REFERENCES certmanager_resources(name) ON DELETE CASCADE,
	dependency TEXT NOT NULL REFERENCES certmanager_resources(name),
	PRIMARY KEY (resource, dependency)
);
CREATE INDEX certmanager_dependency ON certmanager_refs (dependency);
` + lro.Schema("certmanager_operations"), tlsKeysMigration}

type Service struct {
	pb.UnimplementedCertificateManagerServer
	*lro.Store
	stateDir string
	now      func() time.Time
	mu       sync.Mutex
	dbs      map[string]*sql.DB
}

// Open opens Certificate Manager. A nil clock uses time.Now.
func Open(stateDir string, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{stateDir: stateDir, now: now, dbs: map[string]*sql.DB{}}
	s.Store = &lro.Store{Table: "certmanager_operations", Lock: &s.mu, DB: s.db}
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
	// DEFAULT is the zero-valued scope and Terraform reads it back explicitly.
	h := &rest.Handler{MarshalOptions: protojson.MarshalOptions{EmitDefaultValues: true}}
	service := pb.File_google_cloud_certificatemanager_v1_certificate_manager_proto.Services().ByName("CertificateManager")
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

type resource interface {
	proto.Message
	GetName() string
}

func (s *Service) collection(parent, kind string) (project, path string, err error) {
	parts := strings.Split(parent, "/")
	want := 4
	if kind == "certificateMapEntries" {
		want = 6
	}
	if len(parts) != want || parts[0] != "projects" || parts[2] != "locations" || !resourceID.MatchString(parts[3]) ||
		(want == 6 && (parts[4] != "certificateMaps" || !resourceID.MatchString(parts[5]))) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid parent %q.", parent)
	}
	if (kind == "certificateMaps" || kind == "certificateMapEntries") && parts[3] != "global" {
		return "", "", status.Error(codes.InvalidArgument, "Certificate maps and map entries must use the global location.")
	}
	project, ok := gcplocal.ResolveProject(s.stateDir, parts[1])
	if !ok {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid project in %q.", parent)
	}
	parts[1] = project
	return project, strings.Join(parts, "/") + "/" + kind, nil
}

func (s *Service) resourceName(name, kind string) (project, collection, fullName string, err error) {
	col, id, ok := strings.Cut(name, "/"+kind+"/")
	if !ok || !resourceID.MatchString(id) {
		return "", "", "", status.Errorf(codes.InvalidArgument, "Invalid %s resource name %q.", kind, name)
	}
	project, collection, err = s.collection(col, kind)
	return project, collection, collection + "/" + id, err
}

type resourceReader interface {
	QueryRow(string, ...any) *sql.Row
}

func readResource(db resourceReader, name string, out resource) error {
	var spec []byte
	err := db.QueryRow(`SELECT spec FROM certmanager_resources WHERE name = ?`, name).Scan(&spec)
	if err == sql.ErrNoRows {
		return status.Errorf(codes.NotFound, "Resource %s was not found.", name)
	}
	if err != nil {
		return err
	}
	return proto.Unmarshal(spec, out)
}

func (s *Service) get(name, kind string, out resource) error {
	project, _, name, err := s.resourceName(name, kind)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return err
	}
	return readResource(db, name, out)
}

// Filter and orderBy are ignored. Pages follow resource name order.
func listResources[T resource](s *Service, parent, kind string, size int32, token string, newResource func() T) ([]T, string, error) {
	project, col, err := s.collection(parent, kind)
	if err != nil {
		return nil, "", err
	}
	if size < 0 || (token != "" && !strings.HasPrefix(token, col+"/")) {
		return nil, "", status.Error(codes.InvalidArgument, "Specify a nonnegative page size and a page token from this list.")
	}
	if size == 0 {
		size = 100
	}
	size = min(size, 1000)
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, "", err
	}
	if kind == "certificateMapEntries" {
		if err := readResource(db, strings.TrimSuffix(col, "/"+kind), &pb.CertificateMap{}); err != nil {
			return nil, "", err
		}
	}
	rows, err := db.Query(`SELECT spec FROM certmanager_resources WHERE collection = ? AND name > ? ORDER BY name LIMIT ?`, col, token, size+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		if len(out) == int(size) {
			return out, out[len(out)-1].GetName(), nil
		}
		var spec []byte
		if err := rows.Scan(&spec); err != nil {
			return nil, "", err
		}
		item := newResource()
		if err := proto.Unmarshal(spec, item); err != nil {
			return nil, "", err
		}
		out = append(out, item)
	}
	return out, "", rows.Err()
}

func (s *Service) mutate(project, col, name, verb string, value resource, apply func(*sql.Tx, *timestamppb.Timestamp) (proto.Message, error)) (*longrunningpb.Operation, error) {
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
	err = readResource(tx, name, value)
	if verb == "create" {
		if err == nil {
			return nil, status.Errorf(codes.AlreadyExists, "Resource %s already exists.", name)
		}
		if status.Code(err) != codes.NotFound {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	now := timestamppb.New(s.now())
	response, err := apply(tx, now)
	if err != nil {
		return nil, err
	}
	target := strings.SplitN(col, "/", 5)
	location := strings.Join(target[:4], "/")
	meta, err := anypb.New(&pb.OperationMetadata{Target: name, Verb: verb, CreateTime: now, EndTime: now, ApiVersion: "v1"})
	if err != nil {
		return nil, err
	}
	op := &longrunningpb.Operation{Name: location + "/operations/" + rand.Text(), Metadata: meta}
	if err := s.Store.FinishLocked(tx, op, response, nil); err != nil {
		return nil, err
	}
	return op, tx.Commit()
}

func (s *Service) create(parent, kind, id string, input, empty resource) (*longrunningpb.Operation, error) {
	project, col, err := s.collection(parent, kind)
	if err != nil {
		return nil, err
	}
	if !resourceID.MatchString(id) {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid resource ID %q: use 1 to 63 lowercase letters, digits or hyphens, starting with a letter and ending with a letter or digit.", id)
	}
	if !input.ProtoReflect().IsValid() {
		return nil, status.Error(codes.InvalidArgument, "Specify the resource to create.")
	}
	name := col + "/" + id
	return s.mutate(project, col, name, "create", empty, func(tx *sql.Tx, now *timestamppb.Timestamp) (proto.Message, error) {
		value := proto.Clone(input).(resource)
		switch v := value.(type) {
		case *pb.DnsAuthorization:
			v.Name, v.CreateTime, v.UpdateTime = name, now, now
			if err := dnsRecord(v, project); err != nil {
				return nil, err
			}
		case *pb.Certificate:
			v.Name, v.CreateTime, v.UpdateTime = name, now, now
			v.PemCertificate, v.ExpireTime, v.SanDnsnames, v.UsedBy = "", nil, nil, nil
			if err := prepareCertificate(v); err != nil {
				return nil, err
			}
		case *pb.CertificateMap:
			v.Name, v.CreateTime, v.UpdateTime, v.GclbTargets = name, now, now, nil
		case *pb.CertificateMapEntry:
			v.Name, v.CreateTime, v.UpdateTime = name, now, now
			if err := entryOutputs(v); err != nil {
				return nil, err
			}
		}
		if err := s.save(tx, col, value, true); err != nil {
			return nil, err
		}
		if cert, ok := input.(*pb.Certificate); ok && cert.GetSelfManaged() != nil {
			if err := s.saveTLSKey(tx, name, cert.GetSelfManaged().GetPemPrivateKey()); err != nil {
				return nil, err
			}
		}
		return value, nil
	})
}

func prepareCertificate(c *pb.Certificate) error {
	if _, ok := pb.Certificate_Scope_name[int32(c.Scope)]; !ok {
		return status.Error(codes.InvalidArgument, "Unknown certificate scope.")
	}
	switch {
	case c.GetManaged() != nil:
		if err := managedOutputs(c.GetManaged()); err != nil {
			return err
		}
		c.SanDnsnames = c.GetManaged().Domains
		return nil
	case c.GetSelfManaged() != nil:
		return selfManagedOutputs(c)
	case c.GetManagedIdentity() != nil:
		return status.Error(codes.Unimplemented, "gcp-local doesn't emulate managed identity certificates.")
	default:
		return status.Error(codes.InvalidArgument, "Specify a managed or self-managed certificate.")
	}
}

func (s *Service) save(tx *sql.Tx, col string, value resource, create bool) error {
	name := value.GetName()
	location := strings.Join(strings.SplitN(col, "/", 5)[:4], "/")
	refs, err := s.dependencies(tx, location, value)
	if err != nil {
		return err
	}
	spec, err := proto.Marshal(value)
	if err != nil {
		return err
	}
	if create {
		var match *string
		if entry, ok := value.(*pb.CertificateMapEntry); ok {
			key := strings.ToLower(strings.TrimSuffix(entry.GetHostname(), "."))
			if entry.GetMatcher() == pb.CertificateMapEntry_PRIMARY {
				key = "PRIMARY"
			}
			match = &key
			var existing string
			err := tx.QueryRow(`SELECT name FROM certmanager_resources WHERE collection = ? AND entry_match = ?`, col, key).Scan(&existing)
			if err == nil {
				return status.Errorf(codes.AlreadyExists, "Certificate map entry %s already matches %s.", existing, key)
			}
			if err != sql.ErrNoRows {
				return err
			}
		}
		_, err = tx.Exec(`INSERT INTO certmanager_resources (name, collection, entry_match, spec) VALUES (?, ?, ?, ?)`, name, col, match, spec)
	} else {
		_, err = tx.Exec(`UPDATE certmanager_resources SET spec = ? WHERE name = ?`, spec, name)
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM certmanager_refs WHERE resource = ?`, name); err != nil {
		return err
	}
	for _, ref := range refs {
		if _, err := tx.Exec(`INSERT INTO certmanager_refs (resource, dependency) VALUES (?, ?) ON CONFLICT DO NOTHING`, name, ref); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) dependencies(tx *sql.Tx, location string, value resource) ([]string, error) {
	var refs []string
	switch v := value.(type) {
	case *pb.Certificate:
		m := v.GetManaged()
		for _, raw := range m.GetDnsAuthorizations() {
			ref := &pb.DnsAuthorization{}
			name, err := s.readReference(tx, location, raw, "dnsAuthorizations", ref)
			if err != nil {
				return nil, err
			}
			covered := false
			for _, domain := range m.GetDomains() {
				covered = covered || domainCovered(domain, ref.Domain)
			}
			if !covered {
				return nil, status.Errorf(codes.InvalidArgument, "DNS authorization %s does not cover a domain on the certificate.", raw)
			}
			refs = append(refs, name)
		}
	case *pb.CertificateMapEntry:
		parent, _, _ := strings.Cut(v.Name, "/certificateMapEntries/")
		if err := readResource(tx, parent, &pb.CertificateMap{}); err != nil {
			return nil, err
		}
		refs = append(refs, parent)
		for _, raw := range v.Certificates {
			name, err := s.readReference(tx, location, raw, "certificates", &pb.Certificate{})
			if err != nil {
				return nil, err
			}
			refs = append(refs, name)
		}
	}
	return refs, nil
}

func (s *Service) readReference(tx *sql.Tx, location, raw, kind string, out resource) (string, error) {
	_, col, name, err := s.resourceName(raw, kind)
	if err != nil {
		return "", err
	}
	if col != location+"/"+kind {
		return "", status.Errorf(codes.InvalidArgument, "Referenced resource %s must be in %s.", raw, location)
	}
	return name, readResource(tx, name, out)
}

func (s *Service) update(kind string, patch, value resource, mask []string) (*longrunningpb.Operation, error) {
	project, col, name, err := s.resourceName(patch.GetName(), kind)
	if err != nil {
		return nil, err
	}
	return s.mutate(project, col, name, "update", value, func(tx *sql.Tx, now *timestamppb.Timestamp) (proto.Message, error) {
		for _, field := range mask {
			switch {
			case field == "description", field == "labels":
			case kind == "certificateMapEntries" && field == "certificates":
			case kind == "certificates" && field == "self_managed" && value.(*pb.Certificate).GetManaged() == nil:
			default:
				return nil, status.Errorf(codes.InvalidArgument, "Field %s can't be updated.", field)
			}
		}
		if err := rest.ApplyMask(value, proto.Clone(patch), mask); err != nil {
			return nil, err
		}
		switch v := value.(type) {
		case *pb.DnsAuthorization:
			v.UpdateTime = now
		case *pb.Certificate:
			v.UpdateTime = now
			for _, field := range mask {
				if field == "self_managed" {
					key := v.GetSelfManaged().GetPemPrivateKey()
					if err := selfManagedOutputs(v); err != nil {
						return nil, err
					}
					if err := s.saveTLSKey(tx, name, key); err != nil {
						return nil, err
					}
				}
			}
		case *pb.CertificateMap:
			v.UpdateTime = now
		case *pb.CertificateMapEntry:
			v.UpdateTime = now
			if err := entryOutputs(v); err != nil {
				return nil, err
			}
		}
		return value, s.save(tx, col, value, false)
	})
}

func (s *Service) delete(kind, rawName string, value resource) (*longrunningpb.Operation, error) {
	project, col, name, err := s.resourceName(rawName, kind)
	if err != nil {
		return nil, err
	}
	return s.mutate(project, col, name, "delete", value, func(tx *sql.Tx, _ *timestamppb.Timestamp) (proto.Message, error) {
		var dependent string
		err := tx.QueryRow(`SELECT resource FROM certmanager_refs WHERE dependency = ? ORDER BY resource LIMIT 1`, name).Scan(&dependent)
		if err == nil {
			return nil, status.Errorf(codes.FailedPrecondition, "Resource %s is in use by %s.", name, dependent)
		}
		if err != sql.ErrNoRows {
			return nil, err
		}
		_, err = tx.Exec(`DELETE FROM certmanager_resources WHERE name = ?`, name)
		return &emptypb.Empty{}, err
	})
}

func (s *Service) CreateDnsAuthorization(_ context.Context, r *pb.CreateDnsAuthorizationRequest) (*longrunningpb.Operation, error) {
	return s.create(r.GetParent(), "dnsAuthorizations", r.GetDnsAuthorizationId(), r.GetDnsAuthorization(), &pb.DnsAuthorization{})
}

func (s *Service) GetDnsAuthorization(_ context.Context, r *pb.GetDnsAuthorizationRequest) (*pb.DnsAuthorization, error) {
	out := &pb.DnsAuthorization{}
	err := s.get(r.GetName(), "dnsAuthorizations", out)
	return out, err
}

func (s *Service) ListDnsAuthorizations(_ context.Context, r *pb.ListDnsAuthorizationsRequest) (*pb.ListDnsAuthorizationsResponse, error) {
	items, next, err := listResources(s, r.GetParent(), "dnsAuthorizations", r.GetPageSize(), r.GetPageToken(), func() *pb.DnsAuthorization { return &pb.DnsAuthorization{} })
	return &pb.ListDnsAuthorizationsResponse{DnsAuthorizations: items, NextPageToken: next}, err
}

func (s *Service) UpdateDnsAuthorization(_ context.Context, r *pb.UpdateDnsAuthorizationRequest) (*longrunningpb.Operation, error) {
	return s.update("dnsAuthorizations", r.GetDnsAuthorization(), &pb.DnsAuthorization{}, r.GetUpdateMask().GetPaths())
}

func (s *Service) DeleteDnsAuthorization(_ context.Context, r *pb.DeleteDnsAuthorizationRequest) (*longrunningpb.Operation, error) {
	return s.delete("dnsAuthorizations", r.GetName(), &pb.DnsAuthorization{})
}

func (s *Service) CreateCertificate(_ context.Context, r *pb.CreateCertificateRequest) (*longrunningpb.Operation, error) {
	return s.create(r.GetParent(), "certificates", r.GetCertificateId(), r.GetCertificate(), &pb.Certificate{})
}

func (s *Service) GetCertificate(_ context.Context, r *pb.GetCertificateRequest) (*pb.Certificate, error) {
	out := &pb.Certificate{}
	err := s.get(r.GetName(), "certificates", out)
	return out, err
}

func (s *Service) ListCertificates(_ context.Context, r *pb.ListCertificatesRequest) (*pb.ListCertificatesResponse, error) {
	items, next, err := listResources(s, r.GetParent(), "certificates", r.GetPageSize(), r.GetPageToken(), func() *pb.Certificate { return &pb.Certificate{} })
	return &pb.ListCertificatesResponse{Certificates: items, NextPageToken: next}, err
}

func (s *Service) UpdateCertificate(_ context.Context, r *pb.UpdateCertificateRequest) (*longrunningpb.Operation, error) {
	return s.update("certificates", r.GetCertificate(), &pb.Certificate{}, r.GetUpdateMask().GetPaths())
}

func (s *Service) DeleteCertificate(_ context.Context, r *pb.DeleteCertificateRequest) (*longrunningpb.Operation, error) {
	return s.delete("certificates", r.GetName(), &pb.Certificate{})
}

func (s *Service) CreateCertificateMap(_ context.Context, r *pb.CreateCertificateMapRequest) (*longrunningpb.Operation, error) {
	return s.create(r.GetParent(), "certificateMaps", r.GetCertificateMapId(), r.GetCertificateMap(), &pb.CertificateMap{})
}

func (s *Service) GetCertificateMap(_ context.Context, r *pb.GetCertificateMapRequest) (*pb.CertificateMap, error) {
	out := &pb.CertificateMap{}
	err := s.get(r.GetName(), "certificateMaps", out)
	return out, err
}

func (s *Service) ListCertificateMaps(_ context.Context, r *pb.ListCertificateMapsRequest) (*pb.ListCertificateMapsResponse, error) {
	items, next, err := listResources(s, r.GetParent(), "certificateMaps", r.GetPageSize(), r.GetPageToken(), func() *pb.CertificateMap { return &pb.CertificateMap{} })
	return &pb.ListCertificateMapsResponse{CertificateMaps: items, NextPageToken: next}, err
}

func (s *Service) UpdateCertificateMap(_ context.Context, r *pb.UpdateCertificateMapRequest) (*longrunningpb.Operation, error) {
	return s.update("certificateMaps", r.GetCertificateMap(), &pb.CertificateMap{}, r.GetUpdateMask().GetPaths())
}

func (s *Service) DeleteCertificateMap(_ context.Context, r *pb.DeleteCertificateMapRequest) (*longrunningpb.Operation, error) {
	return s.delete("certificateMaps", r.GetName(), &pb.CertificateMap{})
}

func (s *Service) CreateCertificateMapEntry(_ context.Context, r *pb.CreateCertificateMapEntryRequest) (*longrunningpb.Operation, error) {
	return s.create(r.GetParent(), "certificateMapEntries", r.GetCertificateMapEntryId(), r.GetCertificateMapEntry(), &pb.CertificateMapEntry{})
}

func (s *Service) GetCertificateMapEntry(_ context.Context, r *pb.GetCertificateMapEntryRequest) (*pb.CertificateMapEntry, error) {
	out := &pb.CertificateMapEntry{}
	err := s.get(r.GetName(), "certificateMapEntries", out)
	return out, err
}

func (s *Service) ListCertificateMapEntries(_ context.Context, r *pb.ListCertificateMapEntriesRequest) (*pb.ListCertificateMapEntriesResponse, error) {
	items, next, err := listResources(s, r.GetParent(), "certificateMapEntries", r.GetPageSize(), r.GetPageToken(), func() *pb.CertificateMapEntry { return &pb.CertificateMapEntry{} })
	return &pb.ListCertificateMapEntriesResponse{CertificateMapEntries: items, NextPageToken: next}, err
}

func (s *Service) UpdateCertificateMapEntry(_ context.Context, r *pb.UpdateCertificateMapEntryRequest) (*longrunningpb.Operation, error) {
	return s.update("certificateMapEntries", r.GetCertificateMapEntry(), &pb.CertificateMapEntry{}, r.GetUpdateMask().GetPaths())
}

func (s *Service) DeleteCertificateMapEntry(_ context.Context, r *pb.DeleteCertificateMapEntryRequest) (*longrunningpb.Operation, error) {
	return s.delete("certificateMapEntries", r.GetName(), &pb.CertificateMapEntry{})
}
