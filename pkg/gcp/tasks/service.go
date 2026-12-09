// Package tasks emulates Cloud Tasks: queues, and HTTP tasks that are
// delivered to their URL (any URL, gcp-local's own Cloud Run services and
// functions included) with Cloud Tasks' rate limits and retries. Queues and
// tasks are kept per project, so tasks waiting to run survive a restart.
package tasks

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"math/big"
	mrand "math/rand/v2"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/cloudtasks/apiv2/cloudtaskspb"
	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/delivery"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
	"github.com/6cclab/stackyard/pkg/gcp/logging"
	"github.com/6cclab/stackyard/pkg/gcp/lro"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
)

const migrationKey = "tasks"

// migrations is the Cloud Tasks schema. Append new steps; never edit old ones.
var migrations = []string{`
CREATE TABLE tasks_queues (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
CREATE TABLE tasks_tasks (
	name  TEXT PRIMARY KEY,
	queue TEXT NOT NULL,
	spec  TEXT NOT NULL
);
CREATE TABLE tasks_tombstones (
	name  TEXT PRIMARY KEY,
	until INTEGER NOT NULL
);
`, `
CREATE TABLE tasks_cmek (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
` + lro.Schema("tasks_operations")}

// tombstone is how long a task's name stays taken after it ran or was
// deleted, as in Cloud Tasks.
const tombstone = time.Hour

// queueTombstone is how long a deleted queue's name stays taken, as in Cloud
// Tasks: seven days.
const queueTombstone = 7 * 24 * time.Hour

// Options configures the service.
type Options struct {
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Client sends the tasks; nil means a plain HTTP client.
	Client *http.Client
	// IDTokens signs OIDC tokens; nil sends unsigned ones.
	IDTokens delivery.IDTokenSource
	// Logs takes task attempt log entries for queues with a logging sampling
	// ratio; nil writes none.
	Logs logging.Writer
	// Sample returns a number in [0, 1) that decides whether an attempt is
	// logged (when it's below the queue's ratio); nil means math/rand.
	Sample func() float64
	// Keys checks the Cloud KMS key of a CMEK configuration; nil accepts any
	// key name.
	Keys KeyChecker
}

// KeyChecker is Cloud KMS, as far as Cloud Tasks needs it: gcp-local's
// kms.Service.
type KeyChecker interface {
	CheckKey(name, member string) (string, error)
}

// Service is the Cloud Tasks API and its dispatcher.
type Service struct {
	cloudtaskspb.UnimplementedCloudTasksServer
	*lro.Store

	stateDir string
	now      func() time.Time
	client   *http.Client
	idTokens delivery.IDTokenSource
	logs     logging.Writer
	sample   func() float64
	keys     KeyChecker

	mu      sync.Mutex
	dbs     map[string]*sql.DB
	queues  map[string]*queueState // by queue name
	changed chan struct{}          // closed and replaced on every change
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

type queueState struct {
	name     queueName
	q        *cloudtaskspb.Queue
	tasks    map[string]*taskState // by task ID
	bucket   bucket
	inflight int
}

type taskState struct {
	t       *cloudtaskspb.Task
	running bool
	force   bool // RunTask: dispatch now, paused or rate limited
	logged  bool // the current attempt is in the task log
	// previous is the last attempt's HTTP status, for the next attempt's
	// headers.
	previous int32
}

// Open loads the queues and tasks in stateDir and starts dispatching.
func Open(stateDir string, opts Options) (*Service, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Client == nil {
		opts.Client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	ctx, cancel := context.WithCancel(context.Background())
	if opts.Sample == nil {
		opts.Sample = mrand.Float64
	}
	s := &Service{stateDir: stateDir, now: opts.Now, client: opts.Client, dbs: map[string]*sql.DB{},
		queues: map[string]*queueState{}, changed: make(chan struct{}), ctx: ctx, cancel: cancel,
		idTokens: opts.IDTokens, logs: opts.Logs, sample: opts.Sample, keys: opts.Keys}
	s.Store = &lro.Store{Table: "tasks_operations", Lock: &s.mu, DB: s.db}
	projects, err := gcplocal.ListProjects(stateDir)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	for _, p := range projects {
		if err := s.loadLocked(p); err != nil {
			s.mu.Unlock()
			s.Close()
			return nil, err
		}
	}
	s.mu.Unlock()
	s.wg.Add(1)
	go s.dispatchLoop()
	return s, nil
}

func (s *Service) loadLocked(project string) error {
	db, err := s.db(project)
	if err != nil {
		return err
	}
	rows, err := db.Query(`SELECT spec FROM tasks_queues`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var spec string
		rows.Scan(&spec)
		q := &cloudtaskspb.Queue{}
		if err := protojson.Unmarshal([]byte(spec), q); err != nil {
			rows.Close()
			return err
		}
		n, _ := parseQueueName(q.Name)
		s.queues[q.Name] = &queueState{name: n, q: q, tasks: map[string]*taskState{}}
	}
	rows.Close()
	rows, err = db.Query(`SELECT queue, spec FROM tasks_tasks`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var queue, spec string
		rows.Scan(&queue, &spec)
		t := &cloudtaskspb.Task{}
		if err := protojson.Unmarshal([]byte(spec), t); err != nil {
			return err
		}
		if qs, ok := s.queues[queue]; ok {
			_, id, _ := parseTaskName(t.Name)
			qs.tasks[id] = &taskState{t: t}
		}
	}
	return rows.Err()
}

// Close stops dispatching, waits for attempts in flight, and closes the
// databases. Tasks in flight run again on the next start.
func (s *Service) Close() error {
	s.mu.Lock()
	s.cancel()
	s.notifyLocked()
	s.mu.Unlock()
	s.wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	s.dbs = map[string]*sql.DB{}
	return errors.Join(errs...)
}

// Handler serves the API on one port: gRPC, and REST under /v2/. The HTTP
// server must accept unencrypted HTTP/2.
func (s *Service) Handler() (http.Handler, error) {
	g := rest.NewGRPCServer()
	cloudtaskspb.RegisterCloudTasksServer(g, s)
	longrunningpb.RegisterOperationsServer(g, s.Store)
	r := &rest.Handler{}
	if err := r.Register(cloudtaskspb.File_google_cloud_tasks_v2_cloudtasks_proto.Services().Get(0), s); err != nil {
		return nil, err
	}
	if err := s.Store.RegisterRegionalREST(r, false); err != nil {
		return nil, err
	}
	return rest.Mux(g, r), nil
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

// notifyLocked wakes the dispatcher. Callers hold s.mu.
func (s *Service) notifyLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// Wake makes the dispatcher look again. The service calls it on every
// change; tests call it after moving a stepped clock.
func (s *Service) Wake() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notifyLocked()
}

func timestamp(t time.Time) *timestamppb.Timestamp { return timestamppb.New(t) }

func cloneTask(t *cloudtaskspb.Task) *cloudtaskspb.Task { return proto.Clone(t).(*cloudtaskspb.Task) }

func cloneQueue(q *cloudtaskspb.Queue) *cloudtaskspb.Queue {
	return proto.Clone(q).(*cloudtaskspb.Queue)
}

func queueNotFound(name string) error {
	return status.Errorf(codes.NotFound, "Requested entity was not found. (queue %s)", name)
}

func (s *Service) saveQueueLocked(qs *queueState) error {
	db, err := s.db(qs.name.Project)
	if err != nil {
		return err
	}
	data, err := protojson.Marshal(qs.q)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO tasks_queues (name, spec) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET spec = excluded.spec`, qs.q.Name, string(data))
	return err
}

func (s *Service) saveTaskLocked(qs *queueState, t *cloudtaskspb.Task) error {
	db, err := s.db(qs.name.Project)
	if err != nil {
		return err
	}
	data, err := protojson.Marshal(t)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO tasks_tasks (name, queue, spec) VALUES (?, ?, ?) ON CONFLICT (name) DO UPDATE SET spec = excluded.spec`, t.Name, qs.q.Name, string(data))
	return err
}

// removeTaskLocked deletes a task and keeps its name taken for a while.
func (s *Service) removeTaskLocked(qs *queueState, id string) error {
	name := qs.name.String() + "/tasks/" + id
	delete(qs.tasks, id)
	db, err := s.db(qs.name.Project)
	if err != nil {
		return err
	}
	if _, err := db.Exec(`DELETE FROM tasks_tasks WHERE name = ?`, name); err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO tasks_tombstones (name, until) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET until = excluded.until`,
		name, s.now().Add(tombstone).Unix())
	return err
}

// ---- Queues ----

func (s *Service) CreateQueue(_ context.Context, r *cloudtaskspb.CreateQueueRequest) (*cloudtaskspb.Queue, error) {
	if _, _, err := parseParent(r.GetParent()); err != nil {
		return nil, err
	}
	in := r.GetQueue()
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "The request needs a queue.")
	}
	n, err := parseQueueName(in.GetName())
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(in.GetName(), r.GetParent()+"/queues/") {
		return nil, status.Errorf(codes.InvalidArgument, "The queue %s isn't in %s.", in.GetName(), r.GetParent())
	}
	q := cloneQueue(in)
	q.State, q.PurgeTime = cloudtaskspb.Queue_RUNNING, nil
	if err := fillQueueDefaults(q); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.queues[q.Name]; ok {
		return nil, status.Errorf(codes.AlreadyExists, "Queue already exists. (queue %s)", q.Name)
	}
	if err := s.checkQueueNameFreeLocked(n); err != nil {
		return nil, err
	}
	qs := &queueState{name: n, q: q, tasks: map[string]*taskState{}}
	if err := s.saveQueueLocked(qs); err != nil {
		return nil, err
	}
	s.queues[q.Name] = qs
	return cloneQueue(q), nil
}

func (s *Service) GetQueue(_ context.Context, r *cloudtaskspb.GetQueueRequest) (*cloudtaskspb.Queue, error) {
	if _, err := parseQueueName(r.GetName()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	qs, ok := s.queues[r.GetName()]
	if !ok {
		return nil, queueNotFound(r.GetName())
	}
	return cloneQueue(qs.q), nil
}

func (s *Service) ListQueues(_ context.Context, r *cloudtaskspb.ListQueuesRequest) (*cloudtaskspb.ListQueuesResponse, error) {
	if _, _, err := parseParent(r.GetParent()); err != nil {
		return nil, err
	}
	var want cloudtaskspb.Queue_State
	if f := strings.ReplaceAll(r.GetFilter(), " ", ""); f != "" {
		v, ok := cloudtaskspb.Queue_State_value[strings.TrimPrefix(f, "state:")]
		if !strings.HasPrefix(f, "state:") || !ok {
			return nil, status.Errorf(codes.InvalidArgument, "Invalid filter %q: use state: RUNNING, PAUSED or DISABLED.", r.GetFilter())
		}
		want = cloudtaskspb.Queue_State(v)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	for name, qs := range s.queues {
		if strings.HasPrefix(name, r.GetParent()+"/queues/") && (want == 0 || qs.q.State == want) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	page, next := pageOf(names, r.GetPageSize(), r.GetPageToken())
	out := &cloudtaskspb.ListQueuesResponse{NextPageToken: next}
	for _, n := range page {
		out.Queues = append(out.Queues, cloneQueue(s.queues[n].q))
	}
	return out, nil
}

// pageOf returns the names after token, at most size of them, and the token
// for the next page.
func pageOf(names []string, size int32, token string) ([]string, string) {
	if size <= 0 || size > 1000 {
		size = 1000
	}
	start := sort.SearchStrings(names, token)
	if start < len(names) && names[start] == token {
		start++
	}
	end := min(len(names), start+int(size))
	next := ""
	if end < len(names) {
		next = names[end-1]
	}
	return names[start:end], next
}

// UpdateQueue changes a queue, or creates it if it doesn't exist, as Cloud
// Tasks does.
func (s *Service) UpdateQueue(ctx context.Context, r *cloudtaskspb.UpdateQueueRequest) (*cloudtaskspb.Queue, error) {
	in := r.GetQueue()
	n, err := parseQueueName(in.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	qs, ok := s.queues[in.GetName()]
	s.mu.Unlock()
	if !ok {
		return s.CreateQueue(ctx, &cloudtaskspb.CreateQueueRequest{Parent: "projects/" + n.Project + "/locations/" + n.Location, Queue: in})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	q := cloneQueue(qs.q)
	if paths := r.GetUpdateMask().GetPaths(); len(paths) > 0 {
		if err := rest.ApplyMask(q, in, paths, "name", "state", "purge_time"); err != nil {
			return nil, err
		}
	} else {
		q = cloneQueue(in)
		q.State, q.PurgeTime = qs.q.State, qs.q.PurgeTime
	}
	if err := fillQueueDefaults(q); err != nil {
		return nil, err
	}
	old := qs.q
	qs.q = q
	if err := s.saveQueueLocked(qs); err != nil {
		qs.q = old
		return nil, err
	}
	s.notifyLocked()
	return cloneQueue(q), nil
}

func (s *Service) DeleteQueue(_ context.Context, r *cloudtaskspb.DeleteQueueRequest) (*emptypb.Empty, error) {
	n, err := parseQueueName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.queues[r.GetName()]; !ok {
		return nil, queueNotFound(r.GetName())
	}
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`DELETE FROM tasks_tasks WHERE queue = ?`, r.GetName()); err != nil {
		return nil, err
	}
	if _, err := db.Exec(`DELETE FROM tasks_queues WHERE name = ?`, r.GetName()); err != nil {
		return nil, err
	}
	iampolicy.Delete(db, r.GetName())
	delete(s.queues, r.GetName())
	if _, err := db.Exec(`INSERT INTO tasks_tombstones (name, until) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET until = excluded.until`,
		r.GetName(), s.now().Add(queueTombstone).Unix()); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

// setState pauses or resumes a queue.
func (s *Service) setState(name string, st cloudtaskspb.Queue_State) (*cloudtaskspb.Queue, error) {
	if _, err := parseQueueName(name); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	qs, ok := s.queues[name]
	if !ok {
		return nil, queueNotFound(name)
	}
	qs.q.State = st
	if err := s.saveQueueLocked(qs); err != nil {
		return nil, err
	}
	s.notifyLocked()
	return cloneQueue(qs.q), nil
}

func (s *Service) PauseQueue(_ context.Context, r *cloudtaskspb.PauseQueueRequest) (*cloudtaskspb.Queue, error) {
	return s.setState(r.GetName(), cloudtaskspb.Queue_PAUSED)
}

func (s *Service) ResumeQueue(_ context.Context, r *cloudtaskspb.ResumeQueueRequest) (*cloudtaskspb.Queue, error) {
	return s.setState(r.GetName(), cloudtaskspb.Queue_RUNNING)
}

// PurgeQueue deletes every task created before now. Tasks in flight finish.
func (s *Service) PurgeQueue(_ context.Context, r *cloudtaskspb.PurgeQueueRequest) (*cloudtaskspb.Queue, error) {
	if _, err := parseQueueName(r.GetName()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	qs, ok := s.queues[r.GetName()]
	if !ok {
		return nil, queueNotFound(r.GetName())
	}
	now := s.now()
	for id, ts := range qs.tasks {
		if !ts.t.GetCreateTime().AsTime().After(now) {
			if err := s.removeTaskLocked(qs, id); err != nil {
				return nil, err
			}
		}
	}
	qs.q.PurgeTime = timestamp(now)
	if err := s.saveQueueLocked(qs); err != nil {
		return nil, err
	}
	return cloneQueue(qs.q), nil
}

// ---- IAM ----

func (s *Service) policyDB(resource string) (*sql.DB, error) {
	n, err := parseQueueName(resource)
	if err != nil {
		return nil, err
	}
	if _, ok := s.queues[resource]; !ok {
		return nil, queueNotFound(resource)
	}
	return s.db(n.Project)
}

func (s *Service) GetIamPolicy(_ context.Context, r *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.policyDB(r.GetResource())
	if err != nil {
		return nil, err
	}
	return iampolicy.Get(db, r.GetResource(), nil)
}

func (s *Service) SetIamPolicy(ctx context.Context, r *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.policyDB(r.GetResource())
	if err != nil {
		return nil, err
	}
	return iampolicy.SetChecked(ctx, db, r.GetResource(), r.GetPolicy(), r.GetUpdateMask(), nil)
}

func (s *Service) TestIamPermissions(ctx context.Context, r *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	s.mu.Lock()
	_, err := s.policyDB(r.GetResource())
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return iampolicy.Test(ctx, r.GetResource(), r.GetPermissions()), nil
}

// ---- Tasks ----

// newTaskID is a task ID like Cloud Tasks generates: a large decimal number.
func newTaskID() string {
	n, _ := rand.Int(rand.Reader, new(big.Int).Exp(big.NewInt(10), big.NewInt(19), nil))
	return "1" + n.String()
}

func (s *Service) queueFor(parent string) (*queueState, error) {
	if _, err := parseQueueName(parent); err != nil {
		return nil, err
	}
	qs, ok := s.queues[parent]
	if !ok {
		return nil, queueNotFound(parent)
	}
	return qs, nil
}

func (s *Service) CreateTask(_ context.Context, r *cloudtaskspb.CreateTaskRequest) (*cloudtaskspb.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.createTaskLocked(r)
}

// createTaskLocked creates one task. Callers hold s.mu.
func (s *Service) createTaskLocked(r *cloudtaskspb.CreateTaskRequest) (*cloudtaskspb.Task, error) {
	in := r.GetTask()
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "The request needs a task.")
	}
	t := cloneTask(in)
	now := s.now()
	qs, err := s.queueFor(r.GetParent())
	if err != nil {
		return nil, err
	}
	if err := checkTask(t, now, qs.q.GetHttpTarget()); err != nil {
		return nil, err
	}
	id := newTaskID()
	if t.Name != "" {
		q, tid, err := parseTaskName(t.Name)
		if err != nil {
			return nil, err
		}
		if q.String() != r.GetParent() {
			return nil, status.Errorf(codes.InvalidArgument, "The task %s isn't in the queue %s.", t.Name, r.GetParent())
		}
		id = tid
		if _, exists := qs.tasks[id]; exists {
			return nil, status.Errorf(codes.AlreadyExists, "Requested entity already exists. (task %s)", t.Name)
		}
		db, err := s.db(q.Project)
		if err != nil {
			return nil, err
		}
		var until int64
		if db.QueryRow(`SELECT until FROM tasks_tombstones WHERE name = ?`, t.Name).Scan(&until) == nil && until > now.Unix() {
			return nil, status.Errorf(codes.AlreadyExists, "The task name %s was used recently; a deleted or finished task's name stays taken for about an hour.", t.Name)
		}
	}
	t.Name = r.GetParent() + "/tasks/" + id
	t.CreateTime = timestamp(now)
	t.DispatchCount, t.ResponseCount, t.FirstAttempt, t.LastAttempt, t.View = 0, 0, nil, nil, 0
	if err := s.saveTaskLocked(qs, t); err != nil {
		return nil, err
	}
	qs.tasks[id] = &taskState{t: t}
	s.notifyLocked()
	return view(t, r.GetResponseView()), nil
}

func (s *Service) GetTask(_ context.Context, r *cloudtaskspb.GetTaskRequest) (*cloudtaskspb.Task, error) {
	q, id, err := parseTaskName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	qs, err := s.queueFor(q.String())
	if err != nil {
		return nil, err
	}
	ts, ok := qs.tasks[id]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "Requested entity was not found. (task %s)", r.GetName())
	}
	return view(ts.t, r.GetResponseView()), nil
}

func (s *Service) ListTasks(_ context.Context, r *cloudtaskspb.ListTasksRequest) (*cloudtaskspb.ListTasksResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	qs, err := s.queueFor(r.GetParent())
	if err != nil {
		return nil, err
	}
	var names []string
	for _, ts := range qs.tasks {
		names = append(names, ts.t.Name)
	}
	sort.Strings(names)
	page, next := pageOf(names, r.GetPageSize(), r.GetPageToken())
	out := &cloudtaskspb.ListTasksResponse{NextPageToken: next}
	for _, n := range page {
		_, id, _ := parseTaskName(n)
		out.Tasks = append(out.Tasks, view(qs.tasks[id].t, r.GetResponseView()))
	}
	return out, nil
}

func (s *Service) DeleteTask(_ context.Context, r *cloudtaskspb.DeleteTaskRequest) (*emptypb.Empty, error) {
	q, id, err := parseTaskName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	qs, err := s.queueFor(q.String())
	if err != nil {
		return nil, err
	}
	if _, ok := qs.tasks[id]; !ok {
		return nil, status.Errorf(codes.NotFound, "Requested entity was not found. (task %s)", r.GetName())
	}
	if err := s.removeTaskLocked(qs, id); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

// RunTask dispatches a task now, even if its queue is paused or at its rate
// limit.
func (s *Service) RunTask(_ context.Context, r *cloudtaskspb.RunTaskRequest) (*cloudtaskspb.Task, error) {
	q, id, err := parseTaskName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	qs, err := s.queueFor(q.String())
	if err != nil {
		return nil, err
	}
	ts, ok := qs.tasks[id]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "Requested entity was not found. (task %s)", r.GetName())
	}
	if !ts.running {
		ts.force = true
		ts.t.ScheduleTime = timestamp(s.now())
		s.notifyLocked()
	}
	return view(ts.t, r.GetResponseView()), nil
}

// QueueSummary describes a queue for the console.
type QueueSummary struct {
	ID, Location, State string
	Rate                float64
	Waiting, Running    int
}

// Summaries lists a project's queues.
func (s *Service) Summaries(project string) []QueueSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []QueueSummary
	for _, qs := range s.queues {
		if qs.name.Project != project {
			continue
		}
		sum := QueueSummary{ID: qs.name.ID, Location: qs.name.Location, State: strings.ToLower(qs.q.State.String()),
			Rate: qs.q.GetRateLimits().GetMaxDispatchesPerSecond()}
		for _, ts := range qs.tasks {
			if ts.running {
				sum.Running++
			} else {
				sum.Waiting++
			}
		}
		out = append(out, sum)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Location+out[i].ID < out[j].Location+out[j].ID })
	return out
}
