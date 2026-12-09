// Package workflows emulates Cloud Workflows: the Workflows API (workflows,
// their revisions, long-running operations) and the Executions API, with an
// interpreter for the Workflows language that runs each execution in the
// background, calls HTTP endpoints and gcp-local's own services, and writes
// sys.log output to Cloud Logging.
package workflows

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/workflows/apiv1/workflowspb"
	"cloud.google.com/go/workflows/executions/apiv1/executionspb"
	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	ltype "google.golang.org/genproto/googleapis/logging/type"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/logging"
	"github.com/6cclab/stackyard/pkg/gcp/lro"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
)

const migrationKey = "workflows"

var migrations = []string{`
CREATE TABLE workflows_workflows (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
CREATE TABLE workflows_revisions (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
CREATE TABLE workflows_executions (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
` + lro.Schema("workflows_operations"), `
CREATE TABLE workflows_step_entries (
	execution TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);`}

// Options wires the service to the rest of gcp-local.
type Options struct {
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Sleep waits on the clock, for sys.sleep and retry backoff; nil means
	// real time. A test that steps Now steps Sleep too.
	Sleep func(ctx context.Context, d time.Duration) error
	// Endpoints maps a gcp-local service name to its base URL, for the
	// googleapis connectors; a service that's missing can't be called.
	Endpoints map[string]string
	// Client sends http.* calls and connector calls; nil means a plain
	// HTTP client.
	Client *http.Client
	// ConnectorToken returns an access token for a workflow's service
	// account (projects/P/serviceAccounts/EMAIL), which its connector calls
	// carry, so a service that enforces IAM checks them as that account. Nil
	// sends no token: gcp-local isn't enforcing IAM.
	ConnectorToken func(serviceAccount string) (string, error)
	// Logs receives sys.log output and call logs; nil drops them.
	Logs          logging.Writer
	CallbackGuard *iamcheck.Guard
}

// Service is the Workflows API, the Executions API and the interpreter.
type Service struct {
	workflowspb.UnimplementedWorkflowsServer
	executionspb.UnimplementedExecutionsServer
	*lro.Store

	stateDir string
	opts     Options
	conn     *Connectors

	mu        sync.Mutex
	dbs       map[string]*sql.DB
	running   map[string]*run // active executions, by name
	callbacks callbacks
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
}

// run is an active execution.
type run struct {
	cancel  context.CancelFunc
	machine *Machine
}

// Open opens the service. Executions that were active when gcp-local
// stopped are marked failed: their steps can't be picked up again.
func Open(stateDir string, opts Options) (*Service, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Client == nil {
		opts.Client = &http.Client{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{stateDir: stateDir, opts: opts, dbs: map[string]*sql.DB{}, running: map[string]*run{}, ctx: ctx, cancel: cancel}
	s.Store = &lro.Store{Table: "workflows_operations", Lock: &s.mu, DB: s.db}
	s.conn = &Connectors{Endpoints: opts.Endpoints, Client: opts.Client, Sleep: opts.Sleep}
	projects, err := gcplocal.ListProjects(stateDir)
	if err != nil {
		cancel()
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range projects {
		db, err := s.db(p)
		if err != nil {
			s.closeLocked()
			return nil, err
		}
		exs, err := listRows(db, "workflows_executions", "", func() *executionspb.Execution { return &executionspb.Execution{} })
		if err != nil {
			s.closeLocked()
			return nil, err
		}
		for _, ex := range exs {
			if ex.State == executionspb.Execution_ACTIVE {
				s.finishLocked(db, ex, nil, &wfError{val: map[string]any{"message": "InternalError: gcp-local stopped while this execution was running", "tags": []any{"InternalError"}}})
			}
		}
	}
	return s, nil
}

// Close stops the executions in flight and closes the databases.
func (s *Service) Close() error {
	s.cancel()
	s.wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeLocked()
}

func (s *Service) closeLocked() error {
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	s.dbs = map[string]*sql.DB{}
	return errors.Join(errs...)
}

// Handler serves both APIs on one port: gRPC, and REST under /v1/.
func (s *Service) Handler() (http.Handler, error) {
	g := grpc.NewServer()
	workflowspb.RegisterWorkflowsServer(g, s)
	executionspb.RegisterExecutionsServer(g, s)
	longrunningpb.RegisterOperationsServer(g, s.Store)
	r := &rest.Handler{}
	if err := r.Register(workflowspb.File_google_cloud_workflows_v1_workflows_proto.Services().Get(0), s); err != nil {
		return nil, err
	}
	if err := r.Register(executionspb.File_google_cloud_workflows_executions_v1_executions_proto.Services().Get(0), s); err != nil {
		return nil, err
	}
	ops := longrunningpb.File_google_longrunning_operations_proto.Services().ByName("Operations").Methods()
	if err := r.AddRule(ops.ByName("GetOperation"), &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/locations/*/operations/*}"}}, s.Store); err != nil {
		return nil, err
	}
	if err := r.AddRule(ops.ByName("ListOperations"), &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/locations/*}/operations"}}, s.Store); err != nil {
		return nil, err
	}
	mux := rest.Mux(g, r)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !s.extraRoutes(w, req) {
			mux.ServeHTTP(w, req)
		}
	}), nil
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

// ---- storage ----

func load(db *sql.DB, table, name string, m proto.Message) (bool, error) {
	var spec string
	err := db.QueryRow(`SELECT spec FROM `+table+` WHERE name = ?`, name).Scan(&spec)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, protojson.Unmarshal([]byte(spec), m)
}

func save(db *sql.DB, table, name string, m proto.Message) error {
	spec, err := protojson.Marshal(m)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO `+table+` (name, spec) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET spec = excluded.spec`, name, string(spec))
	return err
}

// listRows reads the rows whose name starts with prefix, in name order.
func listRows[T proto.Message](db *sql.DB, table, prefix string, mk func() T) ([]T, error) {
	rows, err := db.Query(`SELECT spec FROM `+table+` WHERE name >= ? AND name < ? ORDER BY name`, prefix, prefix+"\xff")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var spec string
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		m := mk()
		if err := protojson.Unmarshal([]byte(spec), m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func randomID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// ---- names ----

var (
	locationPattern = regexp.MustCompile(`^[a-z]+(-[a-z]+)*[0-9]*$`)
	workflowPattern = regexp.MustCompile(`^[A-Za-z]([A-Za-z0-9_-]{0,62}[A-Za-z0-9])?$`)
)

func parseParent(parent string) (project, location string, err error) {
	p := strings.Split(parent, "/")
	if len(p) != 4 || p[0] != "projects" || p[2] != "locations" || gcplocal.ValidateProjectID(p[1]) != nil || !locationPattern.MatchString(p[3]) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT_ID/locations/LOCATION.", parent)
	}
	return p[1], p[3], nil
}

// workflowName is a parsed projects/P/locations/L/workflows/W.
type workflowName struct{ Project, Location, ID string }

func (n workflowName) String() string {
	return "projects/" + n.Project + "/locations/" + n.Location + "/workflows/" + n.ID
}

func parseWorkflowName(name string) (workflowName, error) {
	p := strings.Split(name, "/")
	if len(p) != 6 || p[4] != "workflows" {
		return workflowName{}, status.Errorf(codes.InvalidArgument, "Invalid workflow name %q: use projects/PROJECT_ID/locations/LOCATION/workflows/WORKFLOW_ID.", name)
	}
	project, location, err := parseParent(strings.Join(p[:4], "/"))
	if err != nil {
		return workflowName{}, err
	}
	if !workflowPattern.MatchString(p[5]) {
		return workflowName{}, status.Errorf(codes.InvalidArgument, "Invalid workflow ID %q: start with a letter, then use letters, digits, hyphens and underscores, up to 64 characters.", p[5])
	}
	return workflowName{project, location, p[5]}, nil
}

// execName is a parsed .../workflows/W/executions/E.
type execName struct {
	Workflow workflowName
	ID       string
}

func (n execName) String() string { return n.Workflow.String() + "/executions/" + n.ID }

func parseExecName(name string) (execName, error) {
	p := strings.Split(name, "/")
	if len(p) != 8 || p[6] != "executions" || p[7] == "" {
		return execName{}, status.Errorf(codes.InvalidArgument, "Invalid execution name %q: use projects/PROJECT_ID/locations/LOCATION/workflows/WORKFLOW_ID/executions/EXECUTION_ID.", name)
	}
	w, err := parseWorkflowName(strings.Join(p[:6], "/"))
	return execName{w, p[7]}, err
}

func workflowNotFound(n workflowName) error {
	return status.Errorf(codes.NotFound, "Workflow %s not found. Deploy it first.", n.ID)
}

// ---- operations ----

// opLocked records a finished operation, as Terraform and the client
// libraries poll one.
func (s *Service) opLocked(db *sql.DB, project, location, target, verb string, res proto.Message, st *status.Status) (*longrunningpb.Operation, error) {
	now := timestamppb.New(s.opts.Now())
	md, _ := anypb.New(&workflowspb.OperationMetadata{CreateTime: now, EndTime: now, Target: target, Verb: verb, ApiVersion: "v1"})
	op := &longrunningpb.Operation{Name: "projects/" + project + "/locations/" + location + "/operations/operation-" + randomID(), Metadata: md}
	if err := s.SaveLocked(db, op); err != nil {
		return nil, err
	}
	return op, s.FinishLocked(db, op, res, st)
}

// ---- Workflows API ----

// checkWorkflow validates a workflow's fields and its source, as a deploy
// does.
func checkWorkflow(w *workflowspb.Workflow) error {
	src := w.GetSourceContents()
	if src == "" {
		return status.Error(codes.InvalidArgument, "The workflow has no source. Set source_contents to the workflow's YAML or JSON.")
	}
	if _, err := Parse(src); err != nil {
		return status.Errorf(codes.InvalidArgument, "The workflow source is invalid. %s", err)
	}
	for k := range w.GetUserEnvVars() {
		if strings.HasPrefix(k, "GOOGLE_") {
			return status.Errorf(codes.InvalidArgument, "The user_env_vars name %s is reserved: names starting with GOOGLE_ are set by Workflows.", k)
		}
	}
	return nil
}

func newRevisionID(prev string) string {
	n := 0
	if head, _, ok := strings.Cut(prev, "-"); ok {
		n, _ = strconv.Atoi(head)
	}
	return fmt.Sprintf("%06d-%s", n+1, randomID()[:3])
}

func (s *Service) CreateWorkflow(_ context.Context, r *workflowspb.CreateWorkflowRequest) (*longrunningpb.Operation, error) {
	project, location, err := parseParent(r.GetParent())
	if err != nil {
		return nil, err
	}
	n, err := parseWorkflowName(r.GetParent() + "/workflows/" + r.GetWorkflowId())
	if err != nil {
		return nil, err
	}
	w := &workflowspb.Workflow{}
	if in := r.GetWorkflow(); in != nil {
		w = proto.Clone(in).(*workflowspb.Workflow)
	}
	w.Name = n.String()
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	if ok, err := load(db, "workflows_workflows", w.Name, &workflowspb.Workflow{}); err != nil {
		return nil, err
	} else if ok {
		return nil, status.Errorf(codes.AlreadyExists, "Workflow %s already exists.", n.ID)
	}
	if err := checkWorkflow(w); err != nil {
		return s.opLocked(db, project, location, w.Name, "create", nil, status.Convert(err))
	}
	now := timestamppb.New(s.opts.Now())
	w.State = workflowspb.Workflow_ACTIVE
	w.RevisionId = newRevisionID("")
	w.CreateTime, w.UpdateTime, w.RevisionCreateTime = now, now, now
	if w.ServiceAccount == "" {
		w.ServiceAccount = "projects/" + project + "/serviceAccounts/" + gcplocal.ProjectNumber(project) + "-compute@developer.gserviceaccount.com"
	}
	if err := s.saveWorkflowLocked(db, w); err != nil {
		return nil, err
	}
	return s.opLocked(db, project, location, w.Name, "create", w, nil)
}

func (s *Service) saveWorkflowLocked(db *sql.DB, w *workflowspb.Workflow) error {
	if err := save(db, "workflows_workflows", w.Name, w); err != nil {
		return err
	}
	return save(db, "workflows_revisions", w.Name+"/revisions/"+w.RevisionId, w)
}

func (s *Service) workflowLocked(n workflowName) (*sql.DB, *workflowspb.Workflow, error) {
	db, err := s.db(n.Project)
	if err != nil {
		return nil, nil, err
	}
	w := &workflowspb.Workflow{}
	ok, err := load(db, "workflows_workflows", n.String(), w)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		return db, nil, workflowNotFound(n)
	}
	return db, w, nil
}

func (s *Service) GetWorkflow(_ context.Context, r *workflowspb.GetWorkflowRequest) (*workflowspb.Workflow, error) {
	n, err := parseWorkflowName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, w, err := s.workflowLocked(n)
	if err != nil {
		return nil, err
	}
	if rev := r.GetRevisionId(); rev != "" {
		w = &workflowspb.Workflow{}
		ok, err := load(db, "workflows_revisions", n.String()+"/revisions/"+rev, w)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, status.Errorf(codes.NotFound, "Revision %s of workflow %s not found.", rev, n.ID)
		}
	}
	return w, nil
}

func page[T any](items []T, size int32, token string) ([]T, string, error) {
	start := 0
	if token != "" {
		n, err := strconv.Atoi(token)
		if err != nil || n < 0 {
			return nil, "", status.Errorf(codes.InvalidArgument, "Invalid page token %q.", token)
		}
		start = min(n, len(items))
	}
	sz := int(size)
	if sz <= 0 || sz > 1000 {
		sz = 1000
	}
	end := min(start+sz, len(items))
	next := ""
	if end < len(items) {
		next = strconv.Itoa(end)
	}
	return items[start:end], next, nil
}

func (s *Service) ListWorkflows(_ context.Context, r *workflowspb.ListWorkflowsRequest) (*workflowspb.ListWorkflowsResponse, error) {
	project, _, err := parseParent(r.GetParent())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	all, err := listRows(db, "workflows_workflows", r.GetParent()+"/workflows/", func() *workflowspb.Workflow { return &workflowspb.Workflow{} })
	if err != nil {
		return nil, err
	}
	all, err = filterItems(all, r.GetFilter(), workflowFilterSchema, workflowFields)
	if err != nil {
		return nil, err
	}
	items, next, err := page(all, r.GetPageSize(), r.GetPageToken())
	return &workflowspb.ListWorkflowsResponse{Workflows: items, NextPageToken: next}, err
}

func (s *Service) ListWorkflowRevisions(_ context.Context, r *workflowspb.ListWorkflowRevisionsRequest) (*workflowspb.ListWorkflowRevisionsResponse, error) {
	n, err := parseWorkflowName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, _, err := s.workflowLocked(n)
	if err != nil {
		return nil, err
	}
	all, err := listRows(db, "workflows_revisions", n.String()+"/revisions/", func() *workflowspb.Workflow { return &workflowspb.Workflow{} })
	if err != nil {
		return nil, err
	}
	for i, j := 0, len(all)-1; i < j; i, j = i+1, j-1 { // newest first
		all[i], all[j] = all[j], all[i]
	}
	items, next, err := page(all, r.GetPageSize(), r.GetPageToken())
	return &workflowspb.ListWorkflowRevisionsResponse{Workflows: items, NextPageToken: next}, err
}

// A new revision is made when the workflow's behaviour changes; labels and
// the update time alone don't.
func revisionKey(w *workflowspb.Workflow) *workflowspb.Workflow {
	c := proto.Clone(w).(*workflowspb.Workflow)
	c.Labels, c.UpdateTime = nil, nil
	return c
}

func (s *Service) UpdateWorkflow(_ context.Context, r *workflowspb.UpdateWorkflowRequest) (*longrunningpb.Operation, error) {
	in := r.GetWorkflow()
	n, err := parseWorkflowName(in.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, cur, err := s.workflowLocked(n)
	if err != nil {
		return nil, err
	}
	upd := proto.Clone(cur).(*workflowspb.Workflow)
	paths := r.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		paths = []string{"description", "service_account", "source_contents", "labels", "call_log_level", "user_env_vars", "crypto_key_name", "execution_history_level"}
	}
	if err := rest.ApplyMask(upd, in, paths, "name", "state", "revision_id", "create_time", "update_time", "revision_create_time", "state_error"); err != nil {
		return nil, err
	}
	if err := checkWorkflow(upd); err != nil {
		return s.opLocked(db, n.Project, n.Location, upd.Name, "update", nil, status.Convert(err))
	}
	now := timestamppb.New(s.opts.Now())
	upd.UpdateTime = now
	if !proto.Equal(revisionKey(cur), revisionKey(upd)) {
		upd.RevisionId, upd.RevisionCreateTime = newRevisionID(cur.RevisionId), now
	}
	if err := s.saveWorkflowLocked(db, upd); err != nil {
		return nil, err
	}
	return s.opLocked(db, n.Project, n.Location, upd.Name, "update", upd, nil)
}

func (s *Service) DeleteWorkflow(_ context.Context, r *workflowspb.DeleteWorkflowRequest) (*longrunningpb.Operation, error) {
	n, err := parseWorkflowName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, _, err := s.workflowLocked(n)
	if err != nil {
		return nil, err
	}
	prefix := n.String() + "/"
	for name, rn := range s.running {
		if strings.HasPrefix(name, prefix) {
			rn.cancel()
		}
	}
	for _, table := range []string{"workflows_revisions", "workflows_executions"} {
		if _, err := db.Exec(`DELETE FROM `+table+` WHERE name >= ? AND name < ?`, prefix, prefix+"\xff"); err != nil {
			return nil, err
		}
	}
	if _, err := db.Exec(`DELETE FROM workflows_workflows WHERE name = ?`, n.String()); err != nil {
		return nil, err
	}
	return s.opLocked(db, n.Project, n.Location, n.String(), "delete", &emptypb.Empty{}, nil)
}

// ---- Executions API ----

func (s *Service) CreateExecution(ctx context.Context, r *executionspb.CreateExecutionRequest) (*executionspb.Execution, error) {
	return s.createExecution(ctx, r, workflowspb.ExecutionHistoryLevel_EXECUTION_HISTORY_LEVEL_UNSPECIFIED)
}

func (s *Service) createExecution(_ context.Context, r *executionspb.CreateExecutionRequest, level workflowspb.ExecutionHistoryLevel) (*executionspb.Execution, error) {
	wn, err := parseWorkflowName(r.GetParent())
	if err != nil {
		return nil, err
	}
	ex := &executionspb.Execution{}
	if in := r.GetExecution(); in != nil {
		ex = proto.Clone(in).(*executionspb.Execution)
	}
	var arg any
	if ex.Argument != "" {
		if arg, err = decodeJSON([]byte(ex.Argument)); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "The execution argument isn't valid JSON: %s. Pass JSON, for example {\"name\": \"Ann\"}.", err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return nil, status.Error(codes.Unavailable, "gcp-local is stopping.")
	}
	db, w, err := s.workflowLocked(wn)
	if err != nil {
		return nil, err
	}
	prog, err := Parse(w.GetSourceContents())
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "The workflow source is invalid. %s", err)
	}
	now := s.opts.Now()
	n := execName{wn, uuid.NewString()}
	ex.Name = n.String()
	ex.StartTime, ex.EndTime, ex.Duration = timestamppb.New(now), nil, nil
	ex.State = executionspb.Execution_ACTIVE
	ex.Result, ex.Error, ex.StateError = "", nil, nil
	ex.WorkflowRevisionId = w.RevisionId
	if len(w.Labels) > 0 {
		labels := maps.Clone(w.Labels)
		maps.Copy(labels, ex.Labels)
		ex.Labels = labels
	}
	if ex.CallLogLevel == executionspb.Execution_CALL_LOG_LEVEL_UNSPECIFIED {
		ex.CallLogLevel = executionspb.Execution_CallLogLevel(w.CallLogLevel)
	}
	if err := save(db, "workflows_executions", ex.Name, ex); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(s.ctx)
	rn := &run{cancel: cancel}
	if level == workflowspb.ExecutionHistoryLevel_EXECUTION_HISTORY_LEVEL_UNSPECIFIED {
		level = w.GetExecutionHistoryLevel()
	}
	env := s.envFor(w, ex)
	env.DetailedHistory = level == workflowspb.ExecutionHistoryLevel_EXECUTION_HISTORY_DETAILED
	rn.machine = NewMachine(prog, env)
	s.running[ex.Name] = rn
	s.wg.Add(1)
	go s.execute(ctx, rn, n, arg)
	return proto.Clone(ex).(*executionspb.Execution), nil
}

// envFor is what an execution reaches: the environment variables, the
// clock, HTTP, the connectors and the logs.
func (s *Service) envFor(w *workflowspb.Workflow, ex *executionspb.Execution) *Env {
	n, _ := parseExecName(ex.Name)
	vars := map[string]string{}
	for k, v := range w.GetUserEnvVars() {
		vars[k] = v
	}
	vars["GOOGLE_CLOUD_PROJECT_ID"] = n.Workflow.Project
	vars["GOOGLE_CLOUD_PROJECT_NUMBER"] = gcplocal.ProjectNumber(n.Workflow.Project)
	vars["GOOGLE_CLOUD_LOCATION"] = n.Workflow.Location
	vars["GOOGLE_CLOUD_WORKFLOW_ID"] = n.Workflow.ID
	vars["GOOGLE_CLOUD_WORKFLOW_REVISION_ID"] = w.RevisionId
	vars["GOOGLE_CLOUD_WORKFLOW_EXECUTION_ID"] = n.ID
	conn := s.conn
	if s.opts.ConnectorToken != nil {
		// Connector calls are the workflow's service account's.
		c := *s.conn
		c.Token = func() (string, error) { return s.opts.ConnectorToken(w.GetServiceAccount()) }
		conn = &c
	}
	env := &Env{Now: s.opts.Now, Sleep: s.opts.Sleep, HTTP: s.opts.Client, Vars: vars, Connect: conn.Call}
	if s.opts.Logs != nil {
		env.Log = func(severity string, payload any) {
			s.writeLog(n, w, "workflows.googleapis.com/executions", severity, payload)
		}
		level := ex.CallLogLevel
		if level == executionspb.Execution_CALL_LOG_LEVEL_UNSPECIFIED {
			level = executionspb.Execution_CallLogLevel(w.CallLogLevel)
		}
		if level == executionspb.Execution_LOG_ALL_CALLS || level == executionspb.Execution_LOG_ERRORS_ONLY {
			env.CallLog = func(name string, _ map[string]any, _ any, err error) {
				switch {
				case err != nil && s.ctx.Err() == nil:
					s.writeLog(n, w, "workflows.googleapis.com/executions_system", "ERROR", "Call "+name+" failed: "+err.Error())
				case err == nil && level == executionspb.Execution_LOG_ALL_CALLS:
					s.writeLog(n, w, "workflows.googleapis.com/executions_system", "INFO", "Called "+name)
				}
			}
		}
	}
	s.callbackHooks(env, n)
	return env
}

func (s *Service) writeLog(n execName, w *workflowspb.Workflow, logID, severity string, payload any) {
	sev := ltype.LogSeverity(ltype.LogSeverity_value[strings.ToUpper(severity)])
	e := &loggingpb.LogEntry{
		LogName:   "projects/" + n.Workflow.Project + "/logs/" + strings.ReplaceAll(url.PathEscape(logID), "/", "%2F"),
		Timestamp: timestamppb.New(s.opts.Now()),
		Severity:  sev,
		Resource: &monitoredres.MonitoredResource{Type: "workflows.googleapis.com/Workflow", Labels: map[string]string{
			"resource_container": n.Workflow.Project, "location": n.Workflow.Location, "workflow_id": n.Workflow.ID, "revision_id": w.RevisionId}},
		Labels: map[string]string{"workflows.googleapis.com/execution_id": n.ID},
	}
	switch p := payload.(type) {
	case string:
		e.Payload = &loggingpb.LogEntry_TextPayload{TextPayload: p}
	default:
		if st, err := structpb.NewStruct(toStructMap(payload)); err == nil {
			e.Payload = &loggingpb.LogEntry_JsonPayload{JsonPayload: st}
		} else {
			e.Payload = &loggingpb.LogEntry_TextPayload{TextPayload: jsonString(payload)}
		}
	}
	s.opts.Logs.Write(e)
}

// toStructMap makes a map structpb accepts: its numbers are doubles, and it
// has no bytes.
func toStructMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	out := make(map[string]any, len(m))
	for k, e := range m {
		out[k] = toStructValue(e)
	}
	return out
}

func toStructValue(v any) any {
	switch x := v.(type) {
	case int64:
		return float64(x)
	case []byte:
		return string(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = toStructValue(e)
		}
		return out
	case map[string]any:
		return toStructMap(x)
	case funcRef:
		return string(x)
	}
	return v
}

// execute runs an execution to its end and records the outcome.
func (s *Service) execute(ctx context.Context, rn *run, n execName, arg any) {
	defer s.wg.Done()
	res, err := rn.machine.Run(ctx, arg)
	rn.cancel()
	s.callbacks.drop(n.String())
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.running, n.String())
	if s.ctx.Err() != nil {
		return // stopped by Close; Open marks it failed
	}
	db, err2 := s.db(n.Workflow.Project)
	if err2 != nil {
		return
	}
	if hist, jerr := json.Marshal(rn.machine.History()); jerr == nil {
		db.Exec(`INSERT OR REPLACE INTO workflows_step_entries (execution, spec) VALUES (?, ?)`, n.String(), string(hist))
	}
	ex := &executionspb.Execution{}
	if ok, _ := load(db, "workflows_executions", n.String(), ex); !ok || ex.State != executionspb.Execution_ACTIVE {
		return // cancelled, or its workflow was deleted
	}
	var we *wfError
	switch {
	case err == nil:
		out, jerr := encodeJSON(res)
		if jerr != nil {
			we = newErr("ValueError", "the result can't be written as JSON: %s", jerr)
			break
		}
		s.finishLocked(db, ex, out, nil)
		return
	case errors.Is(err, context.Canceled):
		ex.State = executionspb.Execution_CANCELLED
		s.stampLocked(db, ex)
		return
	default:
		var ok bool
		if we, ok = err.(*wfError); !ok {
			we = &wfError{val: map[string]any{"message": "InternalError: " + err.Error(), "tags": []any{"InternalError"}}}
		}
	}
	s.finishLocked(db, ex, nil, we)
}

// stampLocked ends an execution now and saves it.
func (s *Service) stampLocked(db *sql.DB, ex *executionspb.Execution) {
	now := s.opts.Now()
	ex.EndTime = timestamppb.New(now)
	ex.Duration = durationpb.New(now.Sub(ex.GetStartTime().AsTime()))
	ex.Status = nil
	save(db, "workflows_executions", ex.Name, ex)
}

// finishLocked ends an execution with a result, or with the error.
func (s *Service) finishLocked(db *sql.DB, ex *executionspb.Execution, result []byte, we *wfError) {
	if we == nil {
		ex.State, ex.Result = executionspb.Execution_SUCCEEDED, string(result)
	} else {
		ex.State = executionspb.Execution_FAILED
		msg := we.Error()
		st := &executionspb.Execution_StackTrace{}
		for _, t := range we.trace {
			st.Elements = append(st.Elements, &executionspb.Execution_StackTraceElement{Step: t.step, Routine: t.routine})
		}
		if len(we.trace) > 0 {
			msg += fmt.Sprintf("\nin step %s, routine %s", we.trace[0].step, we.trace[0].routine)
		}
		ex.Error = &executionspb.Execution_Error{Payload: jsonString(we.val), Context: msg, StackTrace: st}
	}
	s.stampLocked(db, ex)
}

func (s *Service) executionLocked(n execName) (*sql.DB, *executionspb.Execution, error) {
	db, _, err := s.workflowLocked(n.Workflow)
	if err != nil {
		return nil, nil, err
	}
	ex := &executionspb.Execution{}
	ok, err := load(db, "workflows_executions", n.String(), ex)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		return db, nil, status.Errorf(codes.NotFound, "Execution %s not found in workflow %s.", n.ID, n.Workflow.ID)
	}
	if rn := s.running[ex.Name]; rn != nil && ex.State == executionspb.Execution_ACTIVE {
		ex.Status = &executionspb.Execution_Status{}
		for _, c := range rn.machine.CurrentSteps() {
			ex.Status.CurrentSteps = append(ex.Status.CurrentSteps, &executionspb.Execution_Status_Step{Routine: c.Routine, Step: c.Step})
		}
	}
	return db, ex, nil
}

func basic(ex *executionspb.Execution) *executionspb.Execution {
	return &executionspb.Execution{Name: ex.Name, StartTime: ex.StartTime, EndTime: ex.EndTime, Duration: ex.Duration,
		State: ex.State, WorkflowRevisionId: ex.WorkflowRevisionId}
}

func (s *Service) GetExecution(_ context.Context, r *executionspb.GetExecutionRequest) (*executionspb.Execution, error) {
	n, err := parseExecName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ex, err := s.executionLocked(n)
	if err != nil {
		return nil, err
	}
	if r.GetView() == executionspb.ExecutionView_BASIC {
		return basic(ex), nil
	}
	return ex, nil
}

func (s *Service) ListExecutions(_ context.Context, r *executionspb.ListExecutionsRequest) (*executionspb.ListExecutionsResponse, error) {
	wn, err := parseWorkflowName(r.GetParent())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, _, err := s.workflowLocked(wn)
	if err != nil {
		return nil, err
	}
	all, err := listRows(db, "workflows_executions", wn.String()+"/executions/", func() *executionspb.Execution { return &executionspb.Execution{} })
	if err != nil {
		return nil, err
	}
	all, err = filterItems(all, r.GetFilter(), executionFilterSchema, executionFields)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].StartTime.AsTime().After(all[j].StartTime.AsTime()) })
	items, next, err := page(all, r.GetPageSize(), r.GetPageToken())
	if err != nil {
		return nil, err
	}
	for i, ex := range items {
		if rn := s.running[ex.Name]; rn != nil && ex.State == executionspb.Execution_ACTIVE {
			ex.Status = &executionspb.Execution_Status{}
			for _, c := range rn.machine.CurrentSteps() {
				ex.Status.CurrentSteps = append(ex.Status.CurrentSteps, &executionspb.Execution_Status_Step{Routine: c.Routine, Step: c.Step})
			}
		}
		if r.GetView() == executionspb.ExecutionView_BASIC || r.GetView() == executionspb.ExecutionView_EXECUTION_VIEW_UNSPECIFIED {
			items[i] = basic(ex)
		}
	}
	return &executionspb.ListExecutionsResponse{Executions: items, NextPageToken: next}, nil
}

func (s *Service) CancelExecution(_ context.Context, r *executionspb.CancelExecutionRequest) (*executionspb.Execution, error) {
	n, err := parseExecName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, ex, err := s.executionLocked(n)
	if err != nil {
		return nil, err
	}
	if ex.State != executionspb.Execution_ACTIVE {
		return nil, status.Errorf(codes.FailedPrecondition, "Execution %s has already ended (%s), so it can't be cancelled.", n.ID, ex.State)
	}
	ex.State = executionspb.Execution_CANCELLED
	s.stampLocked(db, ex)
	if rn := s.running[ex.Name]; rn != nil {
		rn.cancel()
	}
	return ex, nil
}
