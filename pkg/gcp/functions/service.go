// Package functions emulates Cloud Run functions (the Cloud Functions v2
// API). Deploying a function builds its source with Google's buildpacks in
// Docker, as Cloud Run functions does; calling it runs the image in a
// container and proxies the request. Event triggers (Pub/Sub, and Cloud
// Storage through bucket notifications) get a push subscription that
// delivers CloudEvents, as Eventarc sets up.
package functions

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	fnv1 "cloud.google.com/go/functions/apiv1/functionspb"
	"cloud.google.com/go/functions/apiv2/functionspb"
	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/firestore"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
	"github.com/6cclab/stackyard/pkg/gcp/logging"
	"github.com/6cclab/stackyard/pkg/gcp/lro"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/gcp/run"
	"github.com/6cclab/stackyard/pkg/gcp/storage"
	"github.com/6cclab/stackyard/pkg/local"
)

const serviceName = "functions"

// migrations is the Functions schema. Append new steps; never edit old ones.
// spec is the function as protojson; image is the last image that built
// (what calls run, even while a new revision deploys); trigger is what its
// event trigger set up (triggerState as JSON).
var migrations = []string{`
CREATE TABLE fn_functions (
	name     TEXT PRIMARY KEY,
	spec     TEXT NOT NULL,
	image    TEXT NOT NULL DEFAULT '',
	revision INTEGER NOT NULL DEFAULT 0,
	trigger  TEXT NOT NULL DEFAULT ''
);
CREATE TABLE fn_operations (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
`}

// Storage is what functions need from Cloud Storage: sources, upload
// buckets, and notifications for storage triggers.
type Storage interface {
	ReadObject(bucket, name string, generation int64) (io.ReadCloser, int64, error)
	EnsureBucket(project, bucket, location string) error
	InsertNotification(bucket string, n storage.Notification) (storage.Notification, error)
	DeleteNotification(bucket, id string) error
}

// PubSub is what event triggers need from the Pub/Sub service.
type PubSub interface {
	CreateTopic(context.Context, *pubsubpb.Topic) (*pubsubpb.Topic, error)
	CreateSubscription(context.Context, *pubsubpb.Subscription) (*pubsubpb.Subscription, error)
	GetSubscription(context.Context, *pubsubpb.GetSubscriptionRequest) (*pubsubpb.Subscription, error)
	DeleteSubscription(context.Context, *pubsubpb.DeleteSubscriptionRequest) (*emptypb.Empty, error)
	DeleteTopic(context.Context, *pubsubpb.DeleteTopicRequest) (*emptypb.Empty, error)
}

// Secrets resolves secret environment variables.
type Secrets interface {
	AccessSecretVersion(context.Context, *secretmanagerpb.AccessSecretVersionRequest) (*secretmanagerpb.AccessSecretVersionResponse, error)
}

// Options wires the service to the rest of gcp-local.
// Firestore is what Firestore triggers need: the emulator posts matching
// changes to the functions port.
type Firestore interface {
	SetTrigger(project, id string, t firestore.Trigger) error
	RemoveTrigger(project, id string) error
}

type Options struct {
	// RuntimeConfig is snapshotted when a first-generation function deploys.
	RuntimeConfig func(project string) (map[string]any, error)
	Invoker       *iamcheck.Guard
	IDTokens      iamcheck.IDTokenVerifier
	InternalKey   string
	After         func(time.Duration) <-chan time.Time
	Metrics       gcplocal.MetricRecorder
	// BaseURL is the functions port's URL, which function URLs start with.
	BaseURL string
	// StorageURL is the Cloud Storage port's URL, for upload URLs.
	StorageURL string
	Runtime    containers.Runtime
	Storage    Storage
	PubSub     PubSub
	Firestore  Firestore
	Secrets    Secrets
	// ContainerEnv is added to every function's environment: where
	// gcp-local's services are, as seen from a container.
	ContainerEnv map[string]string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// WrapAPI wraps the Admin API (gRPC, and REST under /v2/), which gcp-local
	// guards when it enforces IAM; calling a function isn't wrapped. Nil
	// leaves the API as it is.
	WrapAPI func(http.Handler) http.Handler
	// ColdStart caps how long a call waits for a new container to listen.
	ColdStart time.Duration
	// Logs receives what functions print and a request log per call; nil
	// drops them.
	Logs logging.Writer
}

// Service is the Cloud Functions emulator.
type Service struct {
	eventarc Eventarc
	functionspb.UnimplementedFunctionServiceServer
	*lro.Store // the Operations API

	opts     Options
	stateDir string
	stateKey string // short hash of stateDir, in container and image names

	mu   sync.Mutex
	dbs  map[string]*sql.DB
	pool *containers.Pool // the functions' running containers

	ctx    context.Context // ends when the service closes
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// Open starts the service on stateDir. Operations a previous run left
// unfinished are marked failed, and leftover containers removed.
func Open(stateDir string, opts Options) (*Service, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.ColdStart == 0 {
		opts.ColdStart = 2 * time.Minute
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		opts: opts, stateDir: stateDir, stateKey: local.StateKey(stateDir),
		dbs: map[string]*sql.DB{}, pool: &containers.Pool{Runtime: opts.Runtime, ColdStart: opts.ColdStart, Now: opts.Now, After: opts.After},
		ctx: ctx, cancel: cancel,
	}
	s.Store = &lro.Store{Table: "fn_operations", Lock: &s.mu, DB: s.db}
	projects, err := gcplocal.ListProjects(stateDir)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range projects {
		if err := s.recoverLocked(p); err != nil {
			s.closeDBs()
			return nil, fmt.Errorf("load functions state for %s: %w", p, err)
		}
	}
	if opts.Runtime != nil {
		opts.Runtime.StopAll(ctx, s.containerLabels())
	}
	return s, nil
}

// recoverLocked fails the operations and deploys an earlier run didn't finish.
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
		s.finishOpLocked(db, op, nil, status.New(codes.Aborted, "gcp-local stopped before this operation finished. Deploy again."))
	}
	fns, err := s.listLocked(db, "")
	if err != nil {
		return err
	}
	for _, r := range fns {
		switch r.fn.State {
		case functionspb.Function_DEPLOYING:
			r.fn.State = functionspb.Function_FAILED
			r.fn.StateMessages = []*functionspb.StateMessage{{Severity: functionspb.StateMessage_ERROR, Type: "Deploy", Message: "gcp-local stopped before the deploy finished. Deploy again."}}
			if err := s.saveLocked(db, r); err != nil {
				return err
			}
		case functionspb.Function_DELETING:
			db.Exec(`DELETE FROM fn_functions WHERE name = ?`, r.fn.Name)
		}
	}
	return nil
}

// Close stops deploys in progress, removes running containers and closes
// the databases.
func (s *Service) Close() error {
	s.cancel()
	s.wg.Wait()
	if s.opts.Runtime != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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
	if err := local.Migrate(db, serviceName, migrations); err != nil {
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

// Handler serves the API (gRPC, and REST under /v2/) and the functions
// themselves (/{project}/{region}/{function}/...) on one port. The HTTP
// server must accept unencrypted HTTP/2.
func (s *Service) Handler() (http.Handler, error) {
	g := grpc.NewServer()
	functionspb.RegisterFunctionServiceServer(g, s)
	v1 := functionsV1{s: s}
	fnv1.RegisterCloudFunctionsServiceServer(g, v1)
	longrunningpb.RegisterOperationsServer(g, s)
	iampb.RegisterIAMPolicyServer(g, s)

	r := &rest.Handler{}
	if err := r.Register(functionspb.File_google_cloud_functions_v2_functions_proto.Services().ByName("FunctionService"), s); err != nil {
		return nil, err
	}
	if err := r.Register(fnv1.File_google_cloud_functions_v1_functions_proto.Services().ByName("CloudFunctionsService"), v1); err != nil {
		return nil, err
	}
	// Cloud Functions' service config routes operations and IAM under /v2/;
	// the shared protos annotate other paths.
	ops := longrunningpb.File_google_longrunning_operations_proto.Services().ByName("Operations")
	iam := iampb.File_google_iam_v1_iam_policy_proto.Services().ByName("IAMPolicy")
	for _, x := range []struct {
		desc string
		svc  string
		rule *annotations.HttpRule
	}{
		{"GetOperation", "ops", &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v2/{name=projects/*/locations/*/operations/*}"}}},
		{"ListOperations", "ops", &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v2/{name=projects/*/locations/*}/operations"}}},
		{"GetIamPolicy", "iam", &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v2/{resource=projects/*/locations/*/functions/*}:getIamPolicy"}}},
		{"SetIamPolicy", "iam", &annotations.HttpRule{Pattern: &annotations.HttpRule_Post{Post: "/v2/{resource=projects/*/locations/*/functions/*}:setIamPolicy"}, Body: "*"}},
		{"TestIamPermissions", "iam", &annotations.HttpRule{Pattern: &annotations.HttpRule_Post{Post: "/v2/{resource=projects/*/locations/*/functions/*}:testIamPermissions"}, Body: "*"}},
	} {
		sd := ops
		if x.svc == "iam" {
			sd = iam
		}
		if err := r.AddRule(sd.Methods().ByName(protoreflect.Name(x.desc)), x.rule, s); err != nil {
			return nil, err
		}
	}
	for _, route := range []struct {
		name protoreflect.Name
		rule *annotations.HttpRule
		impl any
	}{
		{"GetOperation", &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/locations/*/operations/*}"}}, v1},
		{"GetIamPolicy", &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v1/{resource=projects/*/locations/*/functions/*}:getIamPolicy"}}, v1},
	} {
		desc := iam
		if route.name == "GetOperation" {
			desc = ops
		}
		if err := r.AddRule(desc.Methods().ByName(route.name), route.rule, route.impl); err != nil {
			return nil, err
		}
	}
	api := rest.Mux(g, r)
	if s.opts.WrapAPI != nil {
		api = s.opts.WrapAPI(api)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if s.ServeHost(w, req) {
			return
		}
		if strings.HasPrefix(req.URL.Path, "/v1/") || strings.HasPrefix(req.URL.Path, "/v2/") || req.ProtoMajor == 2 && strings.HasPrefix(req.Header.Get("Content-Type"), "application/grpc") {
			api.ServeHTTP(w, req)
			return
		}
		if clean := run.ContainerInvocation(req, s.opts.InternalKey); clean != nil {
			req = clean
		}
		s.serveInvoke(w, req)
	}), nil
}

func now(s *Service) time.Time { return s.opts.Now() }

func timestampOf(t time.Time) *timestamppb.Timestamp { return timestamppb.New(t) }

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// ---- Storage of functions and operations ----

type record struct {
	fn       *functionspb.Function
	image    string
	revision int
	trigger  triggerState
}

func (s *Service) loadLocked(n functionName) (*sql.DB, *record, error) {
	db, err := s.db(n.Project)
	if err != nil {
		return nil, nil, err
	}
	var spec string
	r := &record{}
	var trigger string
	err = db.QueryRow(`SELECT spec, image, revision, trigger FROM fn_functions WHERE name = ?`, n.String()).Scan(&spec, &r.image, &r.revision, &trigger)
	if err == sql.ErrNoRows {
		return db, nil, status.Errorf(codes.NotFound, "Function %s doesn't exist.", n.ID)
	}
	if err != nil {
		return nil, nil, err
	}
	r.fn = &functionspb.Function{}
	if err := protojson.Unmarshal([]byte(spec), r.fn); err != nil {
		return nil, nil, err
	}
	r.trigger = decodeTrigger(trigger, r.fn)
	return db, r, nil
}

func (s *Service) saveLocked(db *sql.DB, r *record) error {
	data, err := protojson.Marshal(r.fn)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO fn_functions (name, spec, image, revision, trigger) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET spec = excluded.spec, image = excluded.image, revision = excluded.revision, trigger = excluded.trigger`,
		r.fn.Name, string(data), r.image, r.revision, encodeTrigger(r.trigger))
	return err
}

// listLocked lists a project's functions under parent ("" for all).
func (s *Service) listLocked(db *sql.DB, prefix string) ([]*record, error) {
	rows, err := db.Query(`SELECT spec, image, revision, trigger FROM fn_functions WHERE name LIKE ? ORDER BY name`, prefix+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*record
	for rows.Next() {
		var spec, trigger string
		r := &record{fn: &functionspb.Function{}}
		if err := rows.Scan(&spec, &r.image, &r.revision, &trigger); err != nil {
			return nil, err
		}
		if err := protojson.Unmarshal([]byte(spec), r.fn); err != nil {
			return nil, err
		}
		r.trigger = decodeTrigger(trigger, r.fn)
		out = append(out, r)
	}
	return out, rows.Err()
}

// newOpLocked records a new, unfinished operation on a function.
func (s *Service) newOpLocked(db *sql.DB, n functionName, verb string, t functionspb.OperationType, req proto.Message) (*longrunningpb.Operation, error) {
	md := &functionspb.OperationMetadata{
		CreateTime:    timestampOf(now(s)),
		Target:        n.String(),
		Verb:          verb,
		ApiVersion:    "v2",
		OperationType: t,
	}
	if f, ok := req.(*functionspb.Function); ok && f.Environment == functionspb.Environment_GEN_1 {
		md.ApiVersion = "v1"
	}
	if req != nil && verb != "delete" {
		if a, err := anypb.New(req); err == nil {
			md.RequestResource = a
		}
	}
	mda, err := anypb.New(md)
	if err != nil {
		return nil, err
	}
	op := &longrunningpb.Operation{
		Name:     n.parent() + "/operations/operation-" + fmt.Sprint(now(s).UnixMicro()) + "-" + randomHex(6),
		Metadata: mda,
	}
	return op, s.SaveLocked(db, op)
}

// finishOpLocked completes an operation with a response or an error.
func (s *Service) finishOpLocked(db *sql.DB, op *longrunningpb.Operation, res proto.Message, st *status.Status) error {
	var md functionspb.OperationMetadata
	if op.Metadata.UnmarshalTo(&md) == nil {
		md.EndTime = timestampOf(now(s))
		if a, err := anypb.New(&md); err == nil {
			op.Metadata = a
		}
	}
	return s.FinishLocked(db, op, res, st)
}

// ---- FunctionService ----

func (s *Service) GetFunction(_ context.Context, r *functionspb.GetFunctionRequest) (*functionspb.Function, error) {
	n, err := parseFunctionName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, rec, err := s.loadLocked(n)
	if err != nil {
		return nil, err
	}
	return rec.fn, nil
}

func (s *Service) ListFunctions(_ context.Context, r *functionspb.ListFunctionsRequest) (*functionspb.ListFunctionsResponse, error) {
	parent := r.GetParent()
	prefix := parent + "/functions/"
	if strings.HasSuffix(parent, "/locations/-") {
		prefix = strings.TrimSuffix(parent, "-")
		parent = strings.TrimSuffix(parent, "/locations/-") + "/locations/europe-west1" // for validation only
	}
	project, _, err := parseParent(parent)
	if err != nil {
		return nil, err
	}
	var environment functionspb.Environment
	switch strings.ReplaceAll(r.GetFilter(), " ", "") {
	case "":
	case `environment="GEN_2"`, "environment=GEN_2":
		environment = functionspb.Environment_GEN_2
	case `environment="GEN_1"`, "environment=GEN_1":
		environment = functionspb.Environment_GEN_1
	default:
		return nil, status.Error(codes.Unimplemented, `gcp-local only filters ListFunctions by environment="GEN_2" or "GEN_1".`)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	recs, err := s.listLocked(db, prefix)
	if err != nil {
		return nil, err
	}
	res := &functionspb.ListFunctionsResponse{}
	for _, rec := range recs {
		if environment != functionspb.Environment_ENVIRONMENT_UNSPECIFIED && rec.fn.Environment != environment {
			continue
		}
		if rec.fn.Name > r.GetPageToken() {
			res.Functions = append(res.Functions, rec.fn)
		}
	}
	if size := int(r.GetPageSize()); size > 0 && len(res.Functions) > size {
		res.Functions = res.Functions[:size]
		res.NextPageToken = res.Functions[size-1].Name
	}
	return res, nil
}

func (s *Service) CreateFunction(_ context.Context, r *functionspb.CreateFunctionRequest) (*longrunningpb.Operation, error) {
	if _, _, err := parseParent(r.GetParent()); err != nil {
		return nil, err
	}
	n, err := parseFunctionName(r.GetParent() + "/functions/" + r.GetFunctionId())
	if err != nil {
		return nil, err
	}
	f := proto.Clone(r.GetFunction()).(*functionspb.Function)
	if err := validateFunction(f); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, existing, err := s.loadLocked(n)
	if existing != nil {
		return nil, status.Errorf(codes.AlreadyExists, "Function %s already exists.", n.ID)
	}
	if db == nil {
		return nil, err
	}
	// Functions share a region's Cloud Run service names, which ignore case.
	others, err := s.listLocked(db, n.parent()+"/functions/")
	if err != nil {
		return nil, err
	}
	for _, o := range others {
		if on, _ := parseFunctionName(o.fn.Name); on.serviceID() == n.serviceID() {
			return nil, status.Errorf(codes.AlreadyExists, "Function %s would run as Cloud Run service %s, which function %s already uses.", n.ID, n.serviceID(), on.ID)
		}
	}
	f.CreateTime = nil
	f.State = functionspb.Function_DEPLOYING
	f.StateMessages = nil
	fillDefaults(f, n, s.opts.BaseURL, 1, now(s))
	rec := &record{fn: f, revision: 1}
	if err := s.saveLocked(db, rec); err != nil {
		return nil, err
	}
	op, err := s.newOpLocked(db, n, "create", functionspb.OperationType_CREATE_FUNCTION, f)
	if err != nil {
		return nil, err
	}
	res := proto.Clone(op).(*longrunningpb.Operation) // the deploy goroutine updates op
	s.startDeploy(n, op, true)
	return res, nil
}

// ignoredMaskPaths are fields of Google's API that the protos gcp-local is
// built on don't have yet, for features it doesn't emulate (Direct VPC
// egress). firebase-tools names them in its update masks.
var ignoredMaskPaths = map[string]bool{
	"service_config.direct_vpc_network_interface": true,
	"service_config.direct_vpc_egress":            true,
}

func (s *Service) UpdateFunction(_ context.Context, r *functionspb.UpdateFunctionRequest) (*longrunningpb.Operation, error) {
	n, err := parseFunctionName(r.GetFunction().GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, rec, err := s.loadLocked(n)
	if err != nil {
		return nil, err
	}
	if rec.fn.State == functionspb.Function_DEPLOYING || rec.fn.State == functionspb.Function_DELETING {
		return nil, status.Errorf(codes.FailedPrecondition, "Function %s is being deployed or deleted. Wait for that to finish, then try again.", n.ID)
	}
	next := proto.Clone(rec.fn).(*functionspb.Function)
	in := r.GetFunction()
	// "name" may be in the mask (firebase-tools sends it): the function is
	// named by the request's own name, so copying it changes nothing.
	immutable := []string{"environment", "state", "update_time", "create_time", "url", "state_messages"}
	paths := slices.DeleteFunc(slices.Clone(r.GetUpdateMask().GetPaths()), func(p string) bool { return ignoredMaskPaths[p] })
	if len(paths) > 0 {
		if err := rest.ApplyMask(next, in, paths, immutable...); err != nil {
			return nil, err
		}
	} else {
		next = proto.Clone(in).(*functionspb.Function)
		next.CreateTime = rec.fn.CreateTime
		next.Environment = rec.fn.Environment
	}
	if err := validateFunction(next); err != nil {
		return nil, err
	}
	rebuild := needsRebuild(rec.fn, next) || rec.image == ""
	rec.revision++
	next.State = functionspb.Function_DEPLOYING
	next.StateMessages = nil
	fillDefaults(next, n, s.opts.BaseURL, rec.revision, now(s))
	rec.fn = next
	if err := s.saveLocked(db, rec); err != nil {
		return nil, err
	}
	op, err := s.newOpLocked(db, n, "update", functionspb.OperationType_UPDATE_FUNCTION, next)
	if err != nil {
		return nil, err
	}
	res := proto.Clone(op).(*longrunningpb.Operation) // the deploy goroutine updates op
	s.startDeploy(n, op, rebuild)
	return res, nil
}

func (s *Service) DeleteFunction(_ context.Context, r *functionspb.DeleteFunctionRequest) (*longrunningpb.Operation, error) {
	n, err := parseFunctionName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, rec, err := s.loadLocked(n)
	if err != nil {
		return nil, err
	}
	if rec.fn.State == functionspb.Function_DEPLOYING {
		return nil, status.Errorf(codes.FailedPrecondition, "Function %s is being deployed. Wait for that to finish, then delete it.", n.ID)
	}
	rec.fn.State = functionspb.Function_DELETING
	if err := s.saveLocked(db, rec); err != nil {
		return nil, err
	}
	var deleted proto.Message
	if rec.fn.Environment == functionspb.Environment_GEN_1 {
		deleted = rec.fn
	}
	op, err := s.newOpLocked(db, n, "delete", functionspb.OperationType_DELETE_FUNCTION, deleted)
	if err != nil {
		return nil, err
	}
	res := proto.Clone(op).(*longrunningpb.Operation) // the delete goroutine updates op
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.delete(n, rec, op)
	}()
	return res, nil
}

func (s *Service) delete(n functionName, rec *record, op *longrunningpb.Operation) {
	ctx := context.WithoutCancel(s.ctx)
	if s.opts.Runtime != nil {
		s.pool.Stop(ctx, n.String())
	}
	if s.opts.Runtime != nil && rec.image != "" {
		s.opts.Runtime.RemoveImage(ctx, rec.image)
	}
	s.removeTrigger(rec.trigger)
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(n.Project)
	if err != nil {
		return
	}
	db.Exec(`DELETE FROM fn_functions WHERE name = ?`, n.String())
	iampolicy.Delete(db, n.String())
	s.finishOpLocked(db, op, &emptypb.Empty{}, nil)
}

func (s *Service) GenerateUploadUrl(_ context.Context, r *functionspb.GenerateUploadUrlRequest) (*functionspb.GenerateUploadUrlResponse, error) {
	project, location, err := parseParent(r.GetParent())
	if err != nil {
		return nil, err
	}
	if s.opts.Storage == nil || s.opts.StorageURL == "" {
		return nil, status.Error(codes.Unavailable, "Cloud Storage isn't running, so gcp-local can't take function uploads.")
	}
	bucket := "gcf-v2-uploads-" + gcplocal.ProjectNumber(project) + "-" + location
	if err := s.opts.Storage.EnsureBucket(project, bucket, strings.ToUpper(location)); err != nil {
		return nil, err
	}
	object := randomHex(16) + ".zip"
	return &functionspb.GenerateUploadUrlResponse{
		UploadUrl:     strings.TrimSuffix(s.opts.StorageURL, "/") + "/" + bucket + "/" + object,
		StorageSource: &functionspb.StorageSource{Bucket: bucket, Object: object},
	}, nil
}

// runtimes gcp-local lists; any runtime the buildpacks support builds.
var runtimes = []struct{ name, display string }{
	{"nodejs22", "Node.js 22"}, {"nodejs20", "Node.js 20"},
	{"python313", "Python 3.13"}, {"python312", "Python 3.12"},
	{"go125", "Go 1.25"}, {"go124", "Go 1.24"},
	{"java21", "Java 21"}, {"ruby34", "Ruby 3.4"}, {"php84", "PHP 8.4"}, {"dotnet8", ".NET 8"},
}

func (s *Service) ListRuntimes(_ context.Context, r *functionspb.ListRuntimesRequest) (*functionspb.ListRuntimesResponse, error) {
	if _, _, err := parseParent(r.GetParent()); err != nil {
		return nil, err
	}
	res := &functionspb.ListRuntimesResponse{}
	for _, rt := range runtimes {
		res.Runtimes = append(res.Runtimes, &functionspb.ListRuntimesResponse_Runtime{
			Name: rt.name, DisplayName: rt.display, Stage: functionspb.ListRuntimesResponse_GA,
			Environment: functionspb.Environment_GEN_2,
		})
	}
	return res, nil
}

// ---- Deploying ----

func (s *Service) startDeploy(n functionName, op *longrunningpb.Operation, rebuild bool) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.deploy(n, op, rebuild)
	}()
}

// deploy builds the function (when its source or build settings changed),
// sets up its event trigger and finishes the operation.
func (s *Service) deploy(n functionName, op *longrunningpb.Operation, rebuild bool) {
	s.mu.Lock()
	_, rec, err := s.loadLocked(n)
	s.mu.Unlock()
	if err != nil {
		return
	}
	f := rec.fn
	image := rec.image
	var buildLog bytes.Buffer
	var failure error
	if rebuild {
		image = imageName(s.stateKey, n, fmt.Sprintf("r%d-%s", rec.revision, randomHex(3)))
		failure = s.build(n, f, image, &buildLog)
	}
	trigger := rec.trigger
	if failure == nil {
		trigger, failure = s.setTrigger(n, f, rec.trigger)
	}

	s.mu.Lock()
	var warm *record
	defer func() {
		s.mu.Unlock()
		if warm != nil {
			_ = s.pool.Warm(s.ctx, n.String(), s.instanceRequest(n, warm))
		}
	}()
	db, cur, err := s.loadLocked(n)
	if err != nil {
		return
	}
	if failure != nil {
		cur.fn.State = functionspb.Function_FAILED
		cur.fn.StateMessages = []*functionspb.StateMessage{{Severity: functionspb.StateMessage_ERROR, Type: "Build", Message: failure.Error()}}
		s.saveLocked(db, cur)
		code := codes.InvalidArgument
		if st, ok := status.FromError(failure); ok && st.Code() != codes.Unknown {
			code = st.Code()
		}
		s.finishOpLocked(db, op, nil, status.New(code, failure.Error()))
		return
	}
	old := cur.image
	if s.opts.Runtime != nil {
		s.pool.Stop(s.ctx, n.String())
	}
	cur.fn = f
	cur.fn.State = functionspb.Function_ACTIVE
	cur.image, cur.trigger = image, trigger
	s.saveLocked(db, cur)
	s.finishOpLocked(db, op, cur.fn, nil)
	if s.opts.Runtime != nil && cur.fn.GetServiceConfig().GetMinInstanceCount() > 0 {
		warm = cur
	}
	if old != "" && old != image && s.opts.Runtime != nil {
		go s.opts.Runtime.RemoveImage(context.WithoutCancel(s.ctx), old)
	}
}

// build fetches the source archive and builds it into image.
func (s *Service) build(n functionName, f *functionspb.Function, image string, log *bytes.Buffer) error {
	if s.opts.Runtime == nil {
		return status.Error(codes.Unavailable, "gcp-local can't build functions: no container runtime is set up.")
	}
	ss := f.BuildConfig.Source.GetStorageSource()
	if s.opts.Storage == nil {
		return status.Error(codes.Unavailable, "Cloud Storage isn't running, so gcp-local can't read the function's source.")
	}
	rc, gen, err := s.opts.Storage.ReadObject(ss.Bucket, ss.Object, ss.Generation)
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "Couldn't read the source gs://%s/%s: %v", ss.Bucket, ss.Object, err)
	}
	data, err := io.ReadAll(io.LimitReader(rc, maxSourceBytes))
	rc.Close()
	if err != nil {
		return err
	}
	f.BuildConfig.SourceProvenance = &functionspb.SourceProvenance{ResolvedStorageSource: &functionspb.StorageSource{Bucket: ss.Bucket, Object: ss.Object, Generation: gen}}
	f.BuildConfig.Build = "projects/" + gcplocal.ProjectNumber(n.Project) + "/locations/" + n.Location + "/builds/" + randomHex(16)

	dir := s.functionDir(n)
	src := filepath.Join(dir, "source")
	os.RemoveAll(src)
	if err := os.MkdirAll(src, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(src)
	if err := unzip(data, src); err != nil {
		return status.Errorf(codes.InvalidArgument, "Couldn't unpack the source gs://%s/%s: %v", ss.Bucket, ss.Object, err)
	}
	err = s.opts.Runtime.Build(s.ctx, src, image, buildEnv(f), log)
	logPath := s.buildLogPath(n)
	containers.WriteLog(logPath, log)
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "Build failed: %s. The full build log is in %s.", containers.LastLines(strings.TrimSpace(err.Error()), 3), logPath)
	}
	return nil
}

// ---- Operations ----

// ---- IAM ----

// policyDB returns where a function's policy is kept and the function's
// name. The resource is the function, or the Cloud Run service it runs as
// (projects/P/locations/L/services/S), which Cloud Run's IAM hands over.
func (s *Service) policyDB(resource string) (*sql.DB, string, error) {
	if parent, _, ok := strings.Cut(resource, "/services/"); ok {
		project, _, err := parseParent(parent)
		if err != nil {
			return nil, "", err
		}
		db, err := s.db(project)
		if err != nil {
			return nil, "", err
		}
		recs, err := s.listLocked(db, parent+"/functions/")
		if err != nil {
			return nil, "", err
		}
		for _, rec := range recs {
			if rec.fn.GetServiceConfig().GetService() == resource {
				return db, rec.fn.Name, nil
			}
		}
		return nil, "", status.Errorf(codes.NotFound, "No function runs as service %s.", resource)
	}
	n, err := parseFunctionName(resource)
	if err != nil {
		return nil, "", err
	}
	db, _, err := s.loadLocked(n)
	if err != nil {
		return nil, "", err
	}
	return db, n.String(), nil
}

func (s *Service) GetIamPolicy(_ context.Context, r *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, name, err := s.policyDB(r.GetResource())
	if err != nil {
		return nil, err
	}
	return iampolicy.Get(db, name, nil)
}

func (s *Service) SetIamPolicy(_ context.Context, r *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, name, err := s.policyDB(r.GetResource())
	if err != nil {
		return nil, err
	}
	return iampolicy.Set(db, name, r.GetPolicy(), r.GetUpdateMask(), nil)
}

func (s *Service) TestIamPermissions(ctx context.Context, r *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	s.mu.Lock()
	_, _, err := s.policyDB(r.GetResource())
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return iampolicy.Test(ctx, r.GetResource(), r.GetPermissions()), nil
}

// containerLabels select the function containers of this gcp-local home.
func (s *Service) containerLabels() map[string]string {
	return map[string]string{containers.LabelState: s.stateKey, containers.LabelKind: containers.KindFunction}
}

// Tick removes idle function instances using the shared container pool.
func (s *Service) Tick(ctx context.Context) {
	if s.opts.Runtime != nil {
		s.pool.Sweep(ctx)
		s.warmInstances(ctx)
	}
}
