// Package serviceusage emulates the Service Usage API's service states:
// which APIs a project has enabled, as google_project_service manages them.
// States are stored per project; nothing else in gcp-local checks them, so
// every emulated API works whether it's enabled or not.
package serviceusage

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/serviceusage/apiv1/serviceusagepb"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	"gcp-local/pkg/gcp/gcplocal"
	"gcp-local/pkg/gcp/rest"
	"gcp-local/pkg/local"
)

const migrationKey = "serviceusage"

var migrations = []string{`
CREATE TABLE su_services (
	name    TEXT PRIMARY KEY,
	enabled INTEGER NOT NULL
);
`}

// maxOps caps the finished operations kept for clients that poll them.
const maxOps = 1000

// Service is the Service Usage API.
type Service struct {
	serviceusagepb.UnimplementedServiceUsageServer
	longrunningpb.UnimplementedOperationsServer

	stateDir string
	mu       sync.Mutex
	dbs      map[string]*sql.DB
	ops      map[string]*longrunningpb.Operation
	opOrder  []string
}

// Open opens the service.
func Open(stateDir string) *Service {
	return &Service{stateDir: stateDir, dbs: map[string]*sql.DB{}, ops: map[string]*longrunningpb.Operation{}}
}

// Close closes the project databases.
func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	s.dbs = map[string]*sql.DB{}
	return errors.Join(errs...)
}

// Handler serves the API over REST at /v1/.
func (s *Service) Handler() (http.Handler, error) {
	r := &rest.Handler{}
	if err := r.Register(serviceusagepb.File_google_api_serviceusage_v1_serviceusage_proto.Services().Get(0), s); err != nil {
		return nil, err
	}
	get := longrunningpb.File_google_longrunning_operations_proto.Services().Get(0).Methods().ByName("GetOperation")
	if err := r.AddRule(get, &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=operations/*}"}}, s); err != nil {
		return nil, err
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if m := identityPath.FindStringSubmatch(req.URL.Path); m != nil && req.Method == http.MethodPost {
			s.serveIdentity(w, m[1], m[2])
			return
		}
		r.ServeHTTP(w, req)
	}), nil
}

// identityPath is v1beta1's generateServiceIdentity, which firebase-tools
// calls for the Pub/Sub and Eventarc service agents before a deploy.
var identityPath = regexp.MustCompile(`^/v1beta1/projects/([^/]+)/services/([^/:]+):generateServiceIdentity$`)

// serveIdentity answers with a finished operation naming the service's
// agent, service-PROJECT_NUMBER@gcp-sa-SERVICE.iam.gserviceaccount.com as
// Google names it. gcp-local keeps no agent accounts, so nothing is created.
func (s *Service) serveIdentity(w http.ResponseWriter, projectRef, name string) {
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	project, err := s.parent("projects/" + projectRef)
	if err == nil && !servicePattern.MatchString(name) {
		err = status.Errorf(codes.PermissionDenied, "Not found or permission denied for service(s): %s.", name)
	}
	if err != nil {
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": http.StatusForbidden, "status": "PERMISSION_DENIED", "message": status.Convert(err).Message()}})
		return
	}
	short, _, _ := strings.Cut(name, ".")
	json.NewEncoder(w).Encode(map[string]any{"name": "operations/finished.DONE_OPERATION", "done": true, "response": map[string]any{
		"@type": "type.googleapis.com/google.api.serviceusage.v1beta1.ServiceIdentity",
		"email": "service-" + gcplocal.ProjectNumber(project) + "@gcp-sa-" + short + ".iam.gserviceaccount.com",
	}})
}

func (s *Service) db(project string) (*sql.DB, error) {
	if db, ok := s.dbs[project]; ok {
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

// servicePattern is a service name: a DNS name, like run.googleapis.com.
var servicePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// parent resolves "projects/{id or number}" to a project ID.
func (s *Service) parent(p string) (string, error) {
	kind, id, ok := strings.Cut(p, "/")
	if !ok || kind != "projects" {
		return "", status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT_ID or projects/PROJECT_NUMBER.", p)
	}
	project, ok := gcplocal.ResolveProject(s.stateDir, id)
	if !ok {
		return "", status.Errorf(codes.PermissionDenied, "Project %q not found or permission denied.", id)
	}
	return project, nil
}

// splitName parses projects/{p}/services/{service}.
func (s *Service) splitName(name string) (project, service string, err error) {
	parts := strings.Split(name, "/")
	if len(parts) != 4 || parts[2] != "services" {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid service name %q: use projects/PROJECT_ID/services/SERVICE.", name)
	}
	if project, err = s.parent(parts[0] + "/" + parts[1]); err != nil {
		return "", "", err
	}
	if !servicePattern.MatchString(parts[3]) && !local.IsLocalHost(parts[3]) {
		return "", "", status.Errorf(codes.PermissionDenied, "Not found or permission denied for service(s): %s.", parts[3])
	}
	return project, parts[3], nil
}

// service is a service's resource, named with the project number as the
// API names it.
func service(project, name string, enabled bool) *serviceusagepb.Service {
	parent := "projects/" + gcplocal.ProjectNumber(project)
	st := serviceusagepb.State_DISABLED
	if enabled {
		st = serviceusagepb.State_ENABLED
	}
	return &serviceusagepb.Service{
		Name: parent + "/services/" + name, Parent: parent, State: st,
		Config: &serviceusagepb.ServiceConfig{Name: name, Title: name},
	}
}

func (s *Service) stateLocked(project, name string) (bool, error) {
	// Tools that name an API by its endpoint's host (firebase-tools) ask
	// about gcp-local's own host when pointed at it: always on.
	if local.IsLocalHost(name) {
		return true, nil
	}
	db, err := s.db(project)
	if err != nil {
		return false, err
	}
	var enabled bool
	err = db.QueryRow(`SELECT enabled FROM su_services WHERE name = ?`, name).Scan(&enabled)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return enabled, err
}

func (s *Service) setLocked(project, name string, enabled bool) error {
	db, err := s.db(project)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO su_services (name, enabled) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET enabled = excluded.enabled`, name, enabled)
	return err
}

// doneLocked records a finished operation with its response.
func (s *Service) doneLocked(res proto.Message) (*longrunningpb.Operation, error) {
	any, err := anypb.New(res)
	if err != nil {
		return nil, err
	}
	b := make([]byte, 8)
	rand.Read(b)
	op := &longrunningpb.Operation{Name: "operations/acat.gcp-local-" + hex.EncodeToString(b), Done: true,
		Result: &longrunningpb.Operation_Response{Response: any}}
	s.ops[op.Name] = op
	s.opOrder = append(s.opOrder, op.Name)
	if len(s.opOrder) > maxOps {
		delete(s.ops, s.opOrder[0])
		s.opOrder = s.opOrder[1:]
	}
	return op, nil
}

func (s *Service) GetService(_ context.Context, r *serviceusagepb.GetServiceRequest) (*serviceusagepb.Service, error) {
	project, name, err := s.splitName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	enabled, err := s.stateLocked(project, name)
	if err != nil {
		return nil, err
	}
	return service(project, name, enabled), nil
}

func (s *Service) ListServices(_ context.Context, r *serviceusagepb.ListServicesRequest) (*serviceusagepb.ListServicesResponse, error) {
	project, err := s.parent(r.GetParent())
	if err != nil {
		return nil, err
	}
	var want *bool
	switch f := strings.ReplaceAll(r.GetFilter(), " ", ""); f {
	case "":
	case "state:ENABLED":
		want = proto.Bool(true)
	case "state:DISABLED":
		want = proto.Bool(false)
	default:
		return nil, status.Errorf(codes.InvalidArgument, "Invalid filter %q: use state:ENABLED or state:DISABLED.", r.GetFilter())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT name, enabled FROM su_services ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &serviceusagepb.ListServicesResponse{}
	for rows.Next() {
		var name string
		var enabled bool
		if err := rows.Scan(&name, &enabled); err != nil {
			return nil, err
		}
		if want == nil || *want == enabled {
			out.Services = append(out.Services, service(project, name, enabled))
		}
	}
	return out, rows.Err()
}

func (s *Service) BatchGetServices(_ context.Context, r *serviceusagepb.BatchGetServicesRequest) (*serviceusagepb.BatchGetServicesResponse, error) {
	if _, err := s.parent(r.GetParent()); err != nil {
		return nil, err
	}
	out := &serviceusagepb.BatchGetServicesResponse{}
	for _, n := range r.GetNames() {
		svc, err := s.GetService(context.Background(), &serviceusagepb.GetServiceRequest{Name: n})
		if err != nil {
			return nil, err
		}
		out.Services = append(out.Services, svc)
	}
	return out, nil
}

func (s *Service) EnableService(_ context.Context, r *serviceusagepb.EnableServiceRequest) (*longrunningpb.Operation, error) {
	project, name, err := s.splitName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.setLocked(project, name, true); err != nil {
		return nil, err
	}
	return s.doneLocked(&serviceusagepb.EnableServiceResponse{Service: service(project, name, true)})
}

func (s *Service) BatchEnableServices(_ context.Context, r *serviceusagepb.BatchEnableServicesRequest) (*longrunningpb.Operation, error) {
	project, err := s.parent(r.GetParent())
	if err != nil {
		return nil, err
	}
	if len(r.GetServiceIds()) == 0 || len(r.GetServiceIds()) > 20 {
		return nil, status.Error(codes.InvalidArgument, "Name 1 to 20 services in service_ids.")
	}
	for _, id := range r.GetServiceIds() {
		if !servicePattern.MatchString(id) {
			return nil, status.Errorf(codes.PermissionDenied, "Not found or permission denied for service(s): %s.", id)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res := &serviceusagepb.BatchEnableServicesResponse{}
	for _, id := range r.GetServiceIds() {
		if err := s.setLocked(project, id, true); err != nil {
			return nil, err
		}
		res.Services = append(res.Services, service(project, id, true))
	}
	return s.doneLocked(res)
}

// DisableService disables a service. Services have no dependencies here, so
// disable_dependent_services changes nothing.
func (s *Service) DisableService(_ context.Context, r *serviceusagepb.DisableServiceRequest) (*longrunningpb.Operation, error) {
	project, name, err := s.splitName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.setLocked(project, name, false); err != nil {
		return nil, err
	}
	return s.doneLocked(&serviceusagepb.DisableServiceResponse{Service: service(project, name, false)})
}

func (s *Service) GetOperation(_ context.Context, r *longrunningpb.GetOperationRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if op, ok := s.ops[r.GetName()]; ok {
		return op, nil
	}
	return nil, status.Errorf(codes.NotFound, "Operation %s not found.", r.GetName())
}
