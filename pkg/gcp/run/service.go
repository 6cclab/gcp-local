// Package run emulates Cloud Run services (the Cloud Run Admin API v2).
// Deploying a service pulls its image (or uses a local one); its first
// request starts a container, and requests are proxied to it. Services are
// served at /{project}/{region}/{service}/... on the run port, and at the
// root of {service}.{region}.{project}.localhost.
package run

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/6cclab/stackyard/pkg/gcp/oidc"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/run/apiv2/runpb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
	"github.com/6cclab/stackyard/pkg/gcp/logging"
	"github.com/6cclab/stackyard/pkg/gcp/lro"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
)

const migrationKey = "run"

// migrations is the Cloud Run schema. Append new steps; never edit old ones.
// spec is the resource as protojson.
var migrations = []string{`
CREATE TABLE run_services (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
CREATE TABLE run_revisions (
	name    TEXT PRIMARY KEY,
	service TEXT NOT NULL,
	spec    TEXT NOT NULL
);
` + lro.Schema("run_operations"), `
CREATE TABLE run_jobs (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
CREATE TABLE run_executions (
	name TEXT PRIMARY KEY,
	job  TEXT NOT NULL,
	spec TEXT NOT NULL
);
CREATE TABLE run_tasks (
	name      TEXT PRIMARY KEY,
	execution TEXT NOT NULL,
	spec      TEXT NOT NULL
);
`, `
CREATE TABLE run_builds (name TEXT PRIMARY KEY, spec TEXT NOT NULL);
CREATE TABLE run_domains (
	domain TEXT PRIMARY KEY,
	service TEXT NOT NULL,
	spec TEXT NOT NULL
);
`, workerSchema}

// Secrets resolves secret environment variables.
type Secrets interface {
	AccessSecretVersion(context.Context, *secretmanagerpb.AccessSecretVersionRequest) (*secretmanagerpb.AccessSecretVersionResponse, error)
}

// Options wires the service to the rest of gcp-local.
type Options struct {
	Metrics           gcplocal.MetricRecorder
	InternalKey       string
	ReadSource        func(string, string, int64) (io.ReadCloser, int64, error)
	PrepareBuildImage func(context.Context, string) (string, error)

	Invoker *iamcheck.Guard
	// WrapAPI wraps the Admin API (gRPC, and REST under /v2/), which gcp-local
	// guards when it enforces IAM. Invoking a service isn't wrapped: Invoker
	// checks it. Nil leaves the API as it is.
	WrapAPI func(http.Handler) http.Handler
	// IDTokens verifies the identity tokens invoker checks accept: gcp-local's
	// OIDC signer, which also signs the tokens Tasks, Scheduler and IAM issue.
	IDTokens interface {
		VerifyOIDC(token, audience string) (*oidc.Claims, error)
	}
	Random          func() int
	BucketDirectory func(string) (string, error)

	// BaseURL is the run port's URL, which service URLs start with.
	BaseURL string
	Runtime containers.Runtime
	Secrets Secrets
	// ContainerEnv is added to every container's environment: where
	// gcp-local's services are, as seen from a container.
	ContainerEnv map[string]string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// ColdStart caps how long a request waits for a new container to listen.
	ColdStart time.Duration
	// After is the clock for task timeouts; nil means time.After.
	After func(time.Duration) <-chan time.Time
	// Images maps a service's image to the one to pull and run: Artifact
	// Registry images come from gcp-local's registry. Nil leaves images
	// as they are.
	Images func(image string) string
	// Logs receives what containers print and a request log per request;
	// nil drops them.
	Logs logging.Writer
	// Functions is Cloud Functions' IAM. A 2nd-gen function runs as a Cloud
	// Run service of the same name, and tools set its invoker there
	// (firebase-tools does); gcp-local keeps that policy with the function.
	// Nil leaves such services not found.
	Functions    iampb.IAMPolicyServer
	FunctionHost func(http.ResponseWriter, *http.Request) bool
}

// Service is the Cloud Run emulator.
type Service struct {
	workerMu sync.Mutex
	workers  map[string][]workerInstance
	runpb.UnimplementedWorkerPoolsServer
	runpb.UnimplementedServicesServer
	runpb.UnimplementedRevisionsServer
	runpb.UnimplementedJobsServer
	runpb.UnimplementedExecutionsServer
	runpb.UnimplementedTasksServer
	*lro.Store // the Operations API

	internalKey string
	opts        Options
	stateDir    string
	stateKey    string // short hash of stateDir, in container names and labels

	mu  sync.Mutex
	dbs map[string]*sql.DB
	// executions are the job executions running, by name.
	executions map[string]*running
	pool       *containers.Pool

	ctx    context.Context // ends when the service closes
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// Open starts the service on stateDir. Deploys a previous run left
// unfinished are marked failed, and leftover containers removed.
func Open(stateDir string, opts Options) (*Service, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.After == nil {
		opts.After = time.After
	}
	if opts.Random == nil {
		opts.Random = func() int { return rand.IntN(100) }
	}
	if opts.InternalKey == "" {
		opts.InternalKey = newInternalKey()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		workers: make(map[string][]workerInstance), internalKey: opts.InternalKey, opts: opts, stateDir: stateDir, stateKey: local.StateKey(stateDir),
		dbs: map[string]*sql.DB{}, executions: map[string]*running{}, pool: &containers.Pool{Runtime: opts.Runtime, ColdStart: opts.ColdStart, Now: opts.Now, After: opts.After},
		ctx: ctx, cancel: cancel,
	}
	s.Store = &lro.Store{Table: "run_operations", Lock: &s.mu, DB: s.db}
	projects, err := gcplocal.ListProjects(stateDir)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range projects {
		if err := s.recoverLocked(p); err != nil {
			s.closeDBs()
			return nil, fmt.Errorf("load Cloud Run state for %s: %w", p, err)
		}
	}
	if opts.Runtime != nil {
		opts.Runtime.StopAll(ctx, s.containerLabels())
	}
	return s, nil
}

// containerLabels select the Cloud Run containers of this gcp-local home.
func (s *Service) containerLabels() map[string]string {
	return map[string]string{containers.LabelState: s.stateKey, containers.LabelKind: containers.KindRun}
}

const stoppedMessage = "gcp-local stopped before the deploy finished. Deploy again."

func (s *Service) recoverLocked(project string) error {
	db, err := s.db(project)
	if err != nil {
		return err
	}
	open, err := s.UnfinishedLocked(db)
	if err != nil {
		return err
	}
	for _, op := range open {
		s.FinishLocked(db, op, nil, status.New(codes.Aborted, stoppedMessage))
	}
	svcs, err := s.listLocked(db, "")
	if err != nil {
		return err
	}
	for _, svc := range svcs {
		if svc.Reconciling {
			markFailed(svc, stoppedMessage, s.opts.Now())
			if err := s.saveLocked(db, svc); err != nil {
				return err
			}
		}
	}
	if _, err := db.Exec(`UPDATE run_builds SET spec = json_set(spec, '$.status', 'FAILURE', '$.statusDetail', ?)
		WHERE json_extract(spec, '$.status') = 'QUEUED'`, stoppedMessage); err != nil {
		return err
	}
	return s.recoverJobsLocked(db)
}

// Close stops deploys in progress, removes running containers and closes
// the databases.
func (s *Service) Close() error {
	s.cancel()
	s.wg.Wait()
	if s.opts.Runtime != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		s.workerMu.Lock()
		s.stopWorkers(ctx, "")
		s.workerMu.Unlock()
		s.pool.StopPrefix(ctx, "")
		s.opts.Runtime.StopAll(ctx, s.containerLabels())
		cancel()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeDBs()
}

func (s *Service) closeDBs() error {
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	s.dbs = map[string]*sql.DB{}
	return errors.Join(errs...)
}

// db returns a project's database. Callers hold s.mu.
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
	if err := iampolicy.Migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	s.dbs[project] = db
	return db, nil
}

// Handler serves the API (gRPC, and REST under /v2/) and the services
// themselves on one port. The HTTP server must accept unencrypted HTTP/2.
func (s *Service) Handler() (http.Handler, error) {
	g := grpc.NewServer()
	runpb.RegisterServicesServer(g, s)
	runpb.RegisterWorkerPoolsServer(g, s)
	runpb.RegisterRevisionsServer(g, s)
	runpb.RegisterJobsServer(g, s)
	runpb.RegisterExecutionsServer(g, s)
	runpb.RegisterTasksServer(g, s)
	longrunningpb.RegisterOperationsServer(g, s)

	r := &rest.Handler{}
	for _, sd := range []protoreflect.ServiceDescriptor{
		runpb.File_google_cloud_run_v2_service_proto.Services().ByName("Services"),
		runpb.File_google_cloud_run_v2_worker_pool_proto.Services().ByName("WorkerPools"),
		runpb.File_google_cloud_run_v2_revision_proto.Services().ByName("Revisions"),
		runpb.File_google_cloud_run_v2_job_proto.Services().ByName("Jobs"),
		runpb.File_google_cloud_run_v2_execution_proto.Services().ByName("Executions"),
		runpb.File_google_cloud_run_v2_task_proto.Services().ByName("Tasks"),
	} {
		if err := r.Register(sd, s); err != nil {
			return nil, err
		}
	}
	// Cloud Run's service config routes operations under /v2/; the shared
	// protos annotate other paths. A service's IAM is also served at the v1
	// API's paths, which firebase-tools uses; the resource names match.
	ops := longrunningpb.File_google_longrunning_operations_proto.Services().ByName("Operations")
	svcs := runpb.File_google_cloud_run_v2_service_proto.Services().ByName("Services")
	for _, x := range []struct {
		sd     protoreflect.ServiceDescriptor
		method string
		rule   *annotations.HttpRule
	}{
		{ops, "GetOperation", &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v2/{name=projects/*/locations/*/operations/*}"}}},
		{ops, "ListOperations", &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v2/{name=projects/*/locations/*}/operations"}}},
		{ops, "WaitOperation", &annotations.HttpRule{Pattern: &annotations.HttpRule_Post{Post: "/v2/{name=projects/*/locations/*/operations/*}:wait"}, Body: "*"}},
		{svcs, "GetIamPolicy", &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v1/{resource=projects/*/locations/*/services/*}:getIamPolicy"}}},
		{svcs, "SetIamPolicy", &annotations.HttpRule{Pattern: &annotations.HttpRule_Post{Post: "/v1/{resource=projects/*/locations/*/services/*}:setIamPolicy"}, Body: "*"}},
		{svcs, "TestIamPermissions", &annotations.HttpRule{Pattern: &annotations.HttpRule_Post{Post: "/v1/{resource=projects/*/locations/*/services/*}:testIamPermissions"}, Body: "*"}},
	} {
		if err := r.AddRule(x.sd.Methods().ByName(protoreflect.Name(x.method)), x.rule, s); err != nil {
			return nil, err
		}
	}
	api := rest.Mux(g, r)
	if s.opts.WrapAPI != nil {
		api = s.opts.WrapAPI(api)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if n, ok := s.mappedHost(req.Host); ok {
			s.invoke(w, req, n, "", req.URL.Path)
			return
		}
		if s.opts.FunctionHost != nil && s.opts.FunctionHost(w, req) {
			return
		}
		if strings.HasPrefix(req.URL.Path, "/v2/") && strings.HasSuffix(req.URL.Path, "/builds:submit") {
			s.serveSubmitBuild(w, req)
			return
		}
		if strings.HasPrefix(req.URL.Path, servicesV1) {
			s.serveV1(w, req)
			return
		}
		if strings.HasPrefix(req.URL.Path, domainPrefix) {
			s.serveDomains(w, req)
			return
		}
		if _, ok := parseHost(req.Host); !ok &&
			(strings.HasPrefix(req.URL.Path, "/v2/") || strings.HasPrefix(req.URL.Path, "/v1/") || req.ProtoMajor == 2 && strings.HasPrefix(req.Header.Get("Content-Type"), "application/grpc")) {
			api.ServeHTTP(w, req)
			return
		}
		if clean := s.containerInvocation(req); clean != nil {
			req = clean
		}
		s.serveInvoke(w, req)
	}), nil
}

// ---- Storage ----

func (s *Service) saveLocked(db *sql.DB, svc *runpb.Service) error {
	data, err := protojson.Marshal(svc)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO run_services (name, spec) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET spec = excluded.spec`, svc.Name, string(data))
	return err
}

func (s *Service) loadLocked(n serviceName) (*sql.DB, *runpb.Service, error) {
	db, err := s.db(n.Project)
	if err != nil {
		return nil, nil, err
	}
	var spec string
	err = db.QueryRow(`SELECT spec FROM run_services WHERE name = ?`, n.String()).Scan(&spec)
	if err == sql.ErrNoRows {
		return db, nil, status.Errorf(codes.NotFound, "Service %s doesn't exist.", n.ID)
	}
	if err != nil {
		return nil, nil, err
	}
	svc := &runpb.Service{}
	return db, svc, protojson.Unmarshal([]byte(spec), svc)
}

// listLocked lists a project's services whose names start with prefix.
func (s *Service) listLocked(db *sql.DB, prefix string) ([]*runpb.Service, error) {
	rows, err := db.Query(`SELECT spec FROM run_services WHERE name LIKE ? ORDER BY name`, prefix+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*runpb.Service
	for rows.Next() {
		var spec string
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		svc := &runpb.Service{}
		if err := protojson.Unmarshal([]byte(spec), svc); err != nil {
			return nil, err
		}
		out = append(out, svc)
	}
	return out, rows.Err()
}

func (s *Service) saveRevisionLocked(db *sql.DB, rev *runpb.Revision) error {
	data, err := protojson.Marshal(rev)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO run_revisions (name, service, spec) VALUES (?, ?, ?) ON CONFLICT (name) DO UPDATE SET spec = excluded.spec`, rev.Name, rev.Service, string(data))
	return err
}

// newOpLocked records a new, unfinished operation on a service. Cloud Run's
// operations carry the service as their metadata.
func (s *Service) newOpLocked(db *sql.DB, n serviceName, svc *runpb.Service) (*longrunningpb.Operation, error) {
	md, err := anypb.New(svc)
	if err != nil {
		return nil, err
	}
	op := &longrunningpb.Operation{
		Name:     n.parent() + "/operations/" + randomUUID(),
		Metadata: md,
	}
	return op, s.SaveLocked(db, op)
}

// ---- Services API ----

func (s *Service) GetService(_ context.Context, r *runpb.GetServiceRequest) (*runpb.Service, error) {
	n, err := parseServiceName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, svc, err := s.loadLocked(n)
	return svc, err
}

func (s *Service) ListServices(_ context.Context, r *runpb.ListServicesRequest) (*runpb.ListServicesResponse, error) {
	parent := r.GetParent()
	prefix := parent + "/services/"
	if p, ok := strings.CutSuffix(parent, "/locations/-"); ok {
		prefix = p + "/locations/"
		parent = p + "/locations/europe-west1" // for validation only
	}
	project, _, err := parseParent(parent)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	svcs, err := s.listLocked(db, prefix)
	if err != nil {
		return nil, err
	}
	res := &runpb.ListServicesResponse{}
	for _, svc := range svcs {
		if svc.Name > r.GetPageToken() {
			res.Services = append(res.Services, svc)
		}
	}
	if size := int(r.GetPageSize()); size > 0 && len(res.Services) > size {
		res.Services = res.Services[:size]
		res.NextPageToken = res.Services[size-1].Name
	}
	return res, nil
}

func (s *Service) CreateService(_ context.Context, r *runpb.CreateServiceRequest) (*longrunningpb.Operation, error) {
	if _, _, err := parseParent(r.GetParent()); err != nil {
		return nil, err
	}
	n, err := parseServiceName(r.GetParent() + "/services/" + r.GetServiceId())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.createLocked(n, r.GetService(), r.GetValidateOnly())
}

func (s *Service) createLocked(n serviceName, in *runpb.Service, validateOnly bool) (*longrunningpb.Operation, error) {
	svc := proto.Clone(in).(*runpb.Service)
	if err := validateService(svc); err != nil {
		return nil, err
	}
	db, existing, err := s.loadLocked(n)
	if existing != nil {
		return nil, status.Errorf(codes.AlreadyExists, "Service %s already exists.", n.ID)
	}
	if db == nil {
		return nil, err
	}
	svc.Uid, svc.CreateTime = "", nil
	fillDefaults(svc, n, s.opts.BaseURL, 1, s.opts.Now())
	if validateOnly {
		return s.validatedOp(n, svc)
	}
	if err := s.saveLocked(db, svc); err != nil {
		return nil, err
	}
	op, err := s.newOpLocked(db, n, svc)
	if err != nil {
		return nil, err
	}
	res := proto.Clone(op).(*longrunningpb.Operation) // the deploy goroutine updates op
	s.startDeploy(n, svc, op, true)
	return res, nil
}

// validatedOp answers a validate_only request: a finished operation that
// changed nothing.
func (s *Service) validatedOp(n serviceName, svc *runpb.Service) (*longrunningpb.Operation, error) {
	res, err := anypb.New(svc)
	if err != nil {
		return nil, err
	}
	return &longrunningpb.Operation{Name: n.parent() + "/operations/" + randomUUID(), Done: true, Metadata: res,
		Result: &longrunningpb.Operation_Response{Response: res}}, nil
}

func (s *Service) UpdateService(_ context.Context, r *runpb.UpdateServiceRequest) (*longrunningpb.Operation, error) {
	n, err := parseServiceName(r.GetService().GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, cur, err := s.loadLocked(n)
	if status.Code(err) == codes.NotFound && r.GetAllowMissing() {
		return s.createLocked(n, r.GetService(), r.GetValidateOnly())
	}
	if err != nil {
		return nil, err
	}
	if cur.Reconciling {
		return nil, status.Errorf(codes.FailedPrecondition, "Service %s is being deployed. Wait for that to finish, then try again.", n.ID)
	}
	next := proto.Clone(r.GetService()).(*runpb.Service)
	if mask := r.GetUpdateMask().GetPaths(); len(mask) > 0 && mask[0] != "*" {
		patch := next
		next = proto.Clone(cur).(*runpb.Service)
		if err := rest.ApplyMask(next, patch, mask, "name", "uid", "generation"); err != nil {
			return nil, err
		}
	}
	if err := validateService(next); err != nil {
		return nil, err
	}
	next.Uid, next.CreateTime, next.Creator = cur.Uid, cur.CreateTime, cur.Creator
	next.LatestCreatedRevision, next.LatestReadyRevision = cur.LatestCreatedRevision, cur.LatestReadyRevision
	if cur.LatestReadyRevision != "" && (len(cur.TrafficStatuses) == 0 || cur.TrafficStatuses[0].Revision == "") {
		cur.TrafficStatuses = resolveTraffic(cur, n, s.opts.BaseURL, cur.LatestReadyRevision)
	}
	next.TrafficStatuses, next.ObservedGeneration = cur.TrafficStatuses, cur.ObservedGeneration
	if next.Annotations["run.googleapis.com/no-traffic"] == "true" {
		next.Traffic = withoutNewTraffic(cur, next)
	}
	fillDefaults(next, n, s.opts.BaseURL, cur.Generation+1, s.opts.Now())
	// A new revision when the template changes, as in Cloud Run.
	oldTemplate := proto.Clone(cur.Template).(*runpb.RevisionTemplate)
	newTemplate := proto.Clone(next.Template).(*runpb.RevisionTemplate)
	oldTemplate.Revision, newTemplate.Revision = "", ""
	newRevision := next.Template.Revision != "" && next.Template.Revision != cur.Template.Revision || !proto.Equal(oldTemplate, newTemplate) || !proto.Equal(cur.BuildConfig, next.BuildConfig) || cur.LatestReadyRevision == "" || cur.GetTerminalCondition().GetState() == runpb.Condition_CONDITION_FAILED
	if r.GetValidateOnly() {
		return s.validatedOp(n, next)
	}
	if err := s.saveLocked(db, next); err != nil {
		return nil, err
	}
	op, err := s.newOpLocked(db, n, next)
	if err != nil {
		return nil, err
	}
	res := proto.Clone(op).(*longrunningpb.Operation)
	s.startDeploy(n, next, op, newRevision)
	return res, nil
}

func (s *Service) DeleteService(_ context.Context, r *runpb.DeleteServiceRequest) (*longrunningpb.Operation, error) {
	n, err := parseServiceName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, svc, err := s.loadLocked(n)
	if err != nil {
		return nil, err
	}
	if r.GetEtag() != "" && r.GetEtag() != svc.Etag {
		return nil, status.Errorf(codes.Aborted, "Service %s has changed since you read it (its etag is %s).", n.ID, svc.Etag)
	}
	if r.GetValidateOnly() {
		return s.validatedOp(n, svc)
	}
	op, err := s.newOpLocked(db, n, svc)
	if err != nil {
		return nil, err
	}
	res := proto.Clone(op).(*longrunningpb.Operation)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if s.opts.Runtime != nil {
			s.pool.StopPrefix(context.WithoutCancel(s.ctx), n.String()+"/revisions/")
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		db.Exec(`DELETE FROM run_services WHERE name = ?`, n.String())
		db.Exec(`DELETE FROM run_revisions WHERE service = ?`, n.String())
		iampolicy.Delete(db, n.String())
		s.FinishLocked(db, op, svc, nil)
	}()
	return res, nil
}

// ---- Deploying ----

// startDeploy deploys svc, the generation just saved, in the background.
func (s *Service) startDeploy(n serviceName, svc *runpb.Service, op *longrunningpb.Operation, newRevision bool) {
	svc = proto.Clone(svc).(*runpb.Service)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.deploy(n, svc, op, newRevision)
	}()
}

// deploy pulls svc's image and creates its revision, or, when the template
// didn't change, just finishes the operation.
func (s *Service) deploy(n serviceName, svc *runpb.Service, op *longrunningpb.Operation, newRevision bool) {
	now := s.opts.Now()
	var rev *runpb.Revision
	var failure error
	revision := svc.LatestReadyRevision
	if newRevision {
		id := svc.Template.Revision
		if id == "" {
			id = revisionID(n, svc.Generation)
		}
		rev = revisionOf(svc, id, now)
		revision = rev.Name
	}
	targets := resolveTraffic(svc, n, s.opts.BaseURL, revision)
	s.mu.Lock()
	db, err := s.db(n.Project)
	if err == nil {
		failure = verifyTargets(db, n, targets, revision)
		if rev != nil {
			if _, err := revisionLocked(db, rev.Name); err == nil {
				failure = status.Errorf(codes.AlreadyExists, "Revision %s already exists.", shortRevision(rev.Name))
				rev = nil
			}
		}
	} else {
		failure = err
	}
	s.mu.Unlock()
	if failure == nil && rev != nil {
		failure = s.prepareSource(s.ctx, n, svc)
		if failure == nil {
			rev.Containers = svc.Template.Containers
			failure = s.prepareRevision(n, svc, rev.Name)
		}
	}
	if s.ctx.Err() != nil {
		return // gcp-local is stopping; the next start fails the operation
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	db, cur, err := s.loadLocked(n)
	if db == nil {
		return
	}
	if err != nil || cur.Uid != svc.Uid || cur.Generation != svc.Generation {
		// Deleted, or deleted and created again, during the deploy.
		if rev != nil {
			s.pool.Stop(context.WithoutCancel(s.ctx), rev.Name)
		}
		s.FinishLocked(db, op, nil, status.Newf(codes.Aborted, "Service %s was deleted before this deploy finished.", n.ID))
		return
	}
	now = s.opts.Now()
	if rev != nil {
		cur.LatestCreatedRevision = rev.Name
		if failure != nil {
			rev.Conditions[0].State = runpb.Condition_CONDITION_FAILED
			rev.Conditions[0].Message = failure.Error()
		}
		if err := s.saveRevisionLocked(db, rev); err != nil {
			failure = err
		}
	}
	if failure != nil {
		if rev != nil {
			s.pool.Stop(context.WithoutCancel(s.ctx), rev.Name)
		}
		markFailed(cur, failure.Error(), now)
		s.saveLocked(db, cur)
		code := status.Code(failure)
		if code == codes.Unknown {
			code = codes.InvalidArgument
		}
		s.FinishLocked(db, op, nil, status.New(code, failure.Error()))
		return
	}
	for _, old := range cur.TrafficStatuses {
		name := n.String() + "/revisions/" + shortRevision(old.Revision)
		if old.Revision != "" && name != revision && !targetsRevision(targets, old.Revision) {
			s.pool.SetMinimum(name, 0)
		}
	}
	cur.BuildConfig, cur.Template = svc.BuildConfig, svc.Template
	markReady(cur, revision, now)
	cur.TrafficStatuses = targets
	s.saveLocked(db, cur)
	s.FinishLocked(db, op, cur, nil)
}

// pull makes the image available, as Cloud Run checks it exists when it
// deploys.
func (s *Service) pull(image string) error {
	if s.opts.Runtime == nil {
		return status.Error(codes.Unavailable, "gcp-local can't run Cloud Run services: no container runtime is set up.")
	}
	var log bytes.Buffer
	if err := s.opts.Runtime.Pull(s.ctx, s.localImage(image), &log); err != nil {
		return fmt.Errorf("Image %s couldn't be pulled: %s", image, containers.LastLines(strings.TrimSpace(err.Error()), 2))
	}
	return nil
}

// localImage is the image to pull and run for one a service names.
func (s *Service) localImage(image string) string {
	if s.opts.Images == nil {
		return image
	}
	return s.opts.Images(image)
}

// ---- Revisions API ----

func (s *Service) GetRevision(_ context.Context, r *runpb.GetRevisionRequest) (*runpb.Revision, error) {
	name := r.GetName()
	svcName, _, ok := strings.Cut(name, "/revisions/")
	n, err := revisionParent(svcName)
	if err != nil || !ok {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid revision name %q.", name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	return revisionLocked(db, name)
}

func revisionParent(name string) (serviceName, error) {
	if strings.Contains(name, "/workerPools/") {
		return workerName(name)
	}
	return parseServiceName(name)
}

func revisionLocked(db *sql.DB, name string) (*runpb.Revision, error) {
	var spec string
	if err := db.QueryRow(`SELECT spec FROM run_revisions WHERE name = ?`, name).Scan(&spec); err == sql.ErrNoRows {
		return nil, status.Errorf(codes.NotFound, "Revision %s doesn't exist.", name[strings.LastIndex(name, "/")+1:])
	} else if err != nil {
		return nil, err
	}
	rev := &runpb.Revision{}
	return rev, protojson.Unmarshal([]byte(spec), rev)
}

func (s *Service) ListRevisions(_ context.Context, r *runpb.ListRevisionsRequest) (*runpb.ListRevisionsResponse, error) {
	n, err := revisionParent(r.GetParent())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT spec FROM run_revisions WHERE service = ? ORDER BY json_extract(spec, '$.createTime') DESC, name DESC`, r.GetParent())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := &runpb.ListRevisionsResponse{}
	for rows.Next() {
		var spec string
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		rev := &runpb.Revision{}
		if err := protojson.Unmarshal([]byte(spec), rev); err != nil {
			return nil, err
		}
		res.Revisions = append(res.Revisions, rev)
	}
	return res, rows.Err()
}

// ---- IAM ----

// policyDB finds the service or job a policy is on.
func (s *Service) policyDB(resource string) (*sql.DB, error) {
	if strings.Contains(resource, "/workerPools/") {
		n, err := workerName(resource)
		if err != nil {
			return nil, err
		}
		db, err := s.db(n.Project)
		if err != nil {
			return nil, err
		}
		_, err = loadWorker(db, resource)
		return db, err
	}
	if strings.Contains(resource, "/jobs/") {
		n, err := parseJobName(resource)
		if err != nil {
			return nil, err
		}
		db, _, err := s.jobLocked(n)
		return db, err
	}
	n, err := parseServiceName(resource)
	if err != nil {
		return nil, err
	}
	db, _, err := s.loadLocked(n)
	return db, err
}

// functionFor returns Options.Functions for a service Run doesn't hold,
// which a 2nd-gen function may run as, and the resource to ask it about
// (the service's own name); nil when err isn't NotFound or there's no
// such fallback.
func (s *Service) functionFor(resource string, err error) (iampb.IAMPolicyServer, string) {
	if s.opts.Functions == nil || status.Code(err) != codes.NotFound || !strings.Contains(resource, "/services/") {
		return nil, ""
	}
	return s.opts.Functions, resource
}

func (s *Service) GetIamPolicy(ctx context.Context, r *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	s.mu.Lock()
	db, err := s.policyDB(r.GetResource())
	if err == nil {
		defer s.mu.Unlock()
		return iampolicy.Get(db, r.GetResource(), nil)
	}
	s.mu.Unlock()
	if fn, name := s.functionFor(r.GetResource(), err); fn != nil {
		if p, ferr := fn.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: name, Options: r.GetOptions()}); status.Code(ferr) != codes.NotFound {
			return p, ferr
		}
	}
	return nil, err
}

func (s *Service) SetIamPolicy(ctx context.Context, r *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	s.mu.Lock()
	db, err := s.policyDB(r.GetResource())
	if err == nil {
		defer s.mu.Unlock()
		return iampolicy.Set(db, r.GetResource(), r.GetPolicy(), r.GetUpdateMask(), nil)
	}
	s.mu.Unlock()
	if fn, name := s.functionFor(r.GetResource(), err); fn != nil {
		if p, ferr := fn.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: name, Policy: r.GetPolicy(), UpdateMask: r.GetUpdateMask()}); status.Code(ferr) != codes.NotFound {
			return p, ferr
		}
	}
	return nil, err
}

func (s *Service) TestIamPermissions(ctx context.Context, r *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	s.mu.Lock()
	_, err := s.policyDB(r.GetResource())
	s.mu.Unlock()
	if fn, name := s.functionFor(r.GetResource(), err); fn != nil {
		if _, ferr := fn.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: name}); ferr == nil {
			err = nil
		}
	}
	if err != nil {
		return nil, err
	}
	return iampolicy.Test(ctx, r.GetResource(), r.GetPermissions()), nil
}
