package workflows

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	workflows "cloud.google.com/go/workflows/apiv1"
	"cloud.google.com/go/workflows/apiv1/workflowspb"
	executions "cloud.google.com/go/workflows/executions/apiv1"
	"cloud.google.com/go/workflows/executions/apiv1/executionspb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

const (
	parent = "projects/my-project/locations/europe-west1"
	wfName = parent + "/workflows/orders"
)

const hello = `
main:
  params: [args]
  steps:
    - greet:
        return: ${"Hello " + args.name}
`

// manualClock moves only when a test says so: Sleep waits for Advance.
type manualClock struct {
	mu       sync.Mutex
	now      time.Time
	sleepers []*sleeper
	changed  chan struct{}
}

type sleeper struct {
	at time.Time
	ch chan struct{}
}

func newManualClock() *manualClock {
	return &manualClock{now: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC), changed: make(chan struct{})}
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) notifyLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

func (c *manualClock) Sleep(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	s := &sleeper{at: c.now.Add(d), ch: make(chan struct{})}
	c.sleepers = append(c.sleepers, s)
	c.notifyLocked()
	c.mu.Unlock()
	select {
	case <-s.ch:
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		defer c.mu.Unlock()
		for i, x := range c.sleepers {
			if x == s {
				c.sleepers = append(c.sleepers[:i], c.sleepers[i+1:]...)
			}
		}
		c.notifyLocked()
		return ctx.Err()
	}
}

// Advance moves the clock and wakes the sleepers whose time has come.
func (c *manualClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	rest := c.sleepers[:0]
	for _, s := range c.sleepers {
		if s.at.After(c.now) {
			rest = append(rest, s)
		} else {
			close(s.ch)
		}
	}
	c.sleepers = rest
	c.notifyLocked()
}

// waitSleepers blocks until n workflows are asleep on the clock.
func (c *manualClock) waitSleepers(t *testing.T, n int) {
	t.Helper()
	backstop := time.After(30 * time.Second)
	for {
		c.mu.Lock()
		have, changed := len(c.sleepers), c.changed
		c.mu.Unlock()
		if have >= n {
			return
		}
		select {
		case <-changed:
		case <-backstop:
			t.Fatalf("waiting for %d sleepers: %d after 30s", n, have)
		}
	}
}

// driveUntil advances the clock by a second each time a workflow sleeps,
// until an execution arrives on done.
func (c *manualClock) driveUntil(t *testing.T, done <-chan *executionspb.Execution) *executionspb.Execution {
	t.Helper()
	backstop := time.After(30 * time.Second)
	for {
		c.mu.Lock()
		n, changed := len(c.sleepers), c.changed
		c.mu.Unlock()
		if n > 0 {
			c.Advance(time.Second)
			continue
		}
		select {
		case got := <-done:
			return got
		case <-changed:
		case <-backstop:
			t.Fatal("the execution didn't finish in 30s")
		}
	}
}

// waitNoSleepers blocks until no workflow is asleep on the clock: the
// sleepers were woken, or cancelled.
func (c *manualClock) waitNoSleepers(t *testing.T) {
	t.Helper()
	backstop := time.After(30 * time.Second)
	for {
		c.mu.Lock()
		have, changed := len(c.sleepers), c.changed
		c.mu.Unlock()
		if have == 0 {
			return
		}
		select {
		case <-changed:
		case <-backstop:
			t.Fatalf("%d sleepers still asleep after 30s", have)
		}
	}
}

type logSink struct {
	mu      sync.Mutex
	entries []*loggingpb.LogEntry
}

func (l *logSink) Write(es ...*loggingpb.LogEntry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, es...)
}

func (l *logSink) all() []*loggingpb.LogEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]*loggingpb.LogEntry(nil), l.entries...)
}

type env struct {
	t     *testing.T
	ctx   context.Context
	dir   string
	clock *manualClock
	logs  *logSink
	svc   *Service
	srv   *httptest.Server
	wf    *workflows.Client
	ex    *executions.Client
	opts  Options
}

func newEnv(t *testing.T, mutate ...func(*Options)) *env {
	e := &env{t: t, ctx: context.Background(), dir: t.TempDir(), clock: newManualClock(), logs: &logSink{}}
	e.opts = Options{Now: e.clock.Now, Sleep: e.clock.Sleep, Logs: e.logs}
	for _, m := range mutate {
		m(&e.opts)
	}
	e.open()
	t.Cleanup(e.close)
	return e
}

func (e *env) open() {
	if e.opts.Endpoints == nil {
		e.opts.Endpoints = map[string]string{}
	}
	svc, err := Open(e.dir, e.opts)
	if err != nil {
		e.t.Fatal(err)
	}
	h, err := svc.Handler()
	if err != nil {
		e.t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	e.opts.Endpoints["workflows"] = srv.URL // where callbacks are served
	opts := []option.ClientOption{option.WithEndpoint(srv.Listener.Addr().String()), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))}
	if e.wf, err = workflows.NewClient(e.ctx, opts...); err != nil {
		e.t.Fatal(err)
	}
	if e.ex, err = executions.NewClient(e.ctx, opts...); err != nil {
		e.t.Fatal(err)
	}
	e.svc, e.srv = svc, srv
}

func (e *env) close() {
	if e.svc == nil {
		return
	}
	e.wf.Close()
	e.ex.Close()
	e.srv.Close()
	e.svc.Close()
	e.svc = nil
}

func (e *env) deploy(id, source string, mutate ...func(*workflowspb.Workflow)) *workflowspb.Workflow {
	e.t.Helper()
	w := &workflowspb.Workflow{SourceCode: &workflowspb.Workflow_SourceContents{SourceContents: source}}
	for _, m := range mutate {
		m(w)
	}
	op, err := e.wf.CreateWorkflow(e.ctx, &workflowspb.CreateWorkflowRequest{Parent: parent, WorkflowId: id, Workflow: w})
	if err != nil {
		e.t.Fatal(err)
	}
	got, err := op.Wait(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

func (e *env) start(arg string, mutate ...func(*executionspb.Execution)) *executionspb.Execution {
	e.t.Helper()
	ex := &executionspb.Execution{Argument: arg}
	for _, m := range mutate {
		m(ex)
	}
	got, err := e.ex.CreateExecution(e.ctx, &executionspb.CreateExecutionRequest{Parent: wfName, Execution: ex})
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

// waitDone waits for an execution to leave ACTIVE: the deadline is a
// backstop, not an assertion.
func (e *env) waitDone(name string) *executionspb.Execution {
	e.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		got, err := e.ex.GetExecution(e.ctx, &executionspb.GetExecutionRequest{Name: name})
		if err != nil {
			e.t.Fatal(err)
		}
		if got.State != executionspb.Execution_ACTIVE {
			return got
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("execution %s still active after 30s: %v", name, got)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestWorkflowLifecycle(t *testing.T) {
	e := newEnv(t)
	created := e.deploy("orders", hello, func(w *workflowspb.Workflow) {
		w.Description = "Greets"
		w.Labels = map[string]string{"team": "shop"}
		w.UserEnvVars = map[string]string{"REGION": "eu"}
		w.CallLogLevel = workflowspb.Workflow_LOG_ERRORS_ONLY
	})
	if created.Name != wfName || created.State != workflowspb.Workflow_ACTIVE || !strings.HasPrefix(created.RevisionId, "000001-") {
		t.Fatalf("created: %v", created)
	}
	if !strings.HasSuffix(created.ServiceAccount, "-compute@developer.gserviceaccount.com") || created.CreateTime == nil {
		t.Errorf("defaults: %v", created)
	}

	if _, err := e.wf.CreateWorkflow(e.ctx, &workflowspb.CreateWorkflowRequest{Parent: parent, WorkflowId: "orders", Workflow: created}); status.Code(err) != codes.AlreadyExists {
		t.Errorf("creating twice: %v", err)
	}

	got, err := e.wf.GetWorkflow(e.ctx, &workflowspb.GetWorkflowRequest{Name: wfName})
	if err != nil || got.GetSourceContents() != hello || got.UserEnvVars["REGION"] != "eu" || got.CallLogLevel != workflowspb.Workflow_LOG_ERRORS_ONLY {
		t.Fatalf("get: %v %v", got, err)
	}

	// A change of source makes a revision; labels alone don't.
	update := func(w *workflowspb.Workflow, paths ...string) *workflowspb.Workflow {
		w.Name = wfName
		op, err := e.wf.UpdateWorkflow(e.ctx, &workflowspb.UpdateWorkflowRequest{Workflow: w, UpdateMask: &fieldmaskpb.FieldMask{Paths: paths}})
		if err != nil {
			t.Fatal(err)
		}
		r, err := op.Wait(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	v2 := update(&workflowspb.Workflow{SourceCode: &workflowspb.Workflow_SourceContents{SourceContents: "- r:\n    return: 2\n"}}, "source_contents")
	if !strings.HasPrefix(v2.RevisionId, "000002-") || v2.Description != "Greets" {
		t.Errorf("after a source change: %v", v2)
	}
	v2b := update(&workflowspb.Workflow{Labels: map[string]string{"team": "billing"}}, "labels")
	if v2b.RevisionId != v2.RevisionId || v2b.Labels["team"] != "billing" {
		t.Errorf("after a label change: %v", v2b)
	}

	revs, err := e.wf.ListWorkflowRevisions(e.ctx, &workflowspb.ListWorkflowRevisionsRequest{Name: wfName}).Next()
	if err != nil || revs.RevisionId != v2.RevisionId {
		t.Errorf("newest revision first: %v %v", revs, err)
	}
	var ids []string
	for it := e.wf.ListWorkflowRevisions(e.ctx, &workflowspb.ListWorkflowRevisionsRequest{Name: wfName}); ; {
		w, err := it.Next()
		if err != nil {
			break
		}
		ids = append(ids, w.RevisionId)
	}
	if len(ids) != 2 || ids[1] != created.RevisionId {
		t.Errorf("revisions %v, want %s then %s", ids, v2.RevisionId, created.RevisionId)
	}
	old, err := e.wf.GetWorkflow(e.ctx, &workflowspb.GetWorkflowRequest{Name: wfName, RevisionId: created.RevisionId})
	if err != nil || old.GetSourceContents() != hello {
		t.Errorf("old revision: %v %v", old, err)
	}
	if _, err := e.wf.GetWorkflow(e.ctx, &workflowspb.GetWorkflowRequest{Name: wfName, RevisionId: "000009-abc"}); status.Code(err) != codes.NotFound {
		t.Errorf("unknown revision: %v", err)
	}

	e.deploy("second", hello)
	n := 0
	for it := e.wf.ListWorkflows(e.ctx, &workflowspb.ListWorkflowsRequest{Parent: parent, PageSize: 1}); ; n++ {
		if _, err := it.Next(); err != nil {
			break
		}
	}
	if n != 2 {
		t.Errorf("listed %d workflows across pages, want 2", n)
	}

	op, err := e.wf.DeleteWorkflow(e.ctx, &workflowspb.DeleteWorkflowRequest{Name: wfName})
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Wait(e.ctx); err != nil {
		t.Fatal(err)
	}
	_, err = e.wf.GetWorkflow(e.ctx, &workflowspb.GetWorkflowRequest{Name: wfName})
	if status.Code(err) != codes.NotFound || !strings.Contains(err.Error(), "Workflow orders not found. Deploy it first.") {
		t.Errorf("after delete: %v", err)
	}
}

func TestDeployFailsOnABadSource(t *testing.T) {
	e := newEnv(t)
	cases := []struct{ name, source, want string }{
		{"empty", "", "has no source"},
		{"syntax", "- a:\n    next: nowhere\n", `no step has that name`},
		{"reserved env var", hello, "reserved"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := &workflowspb.Workflow{}
			if tc.source != "" {
				w.SourceCode = &workflowspb.Workflow_SourceContents{SourceContents: tc.source}
			}
			if tc.name == "reserved env var" {
				w.UserEnvVars = map[string]string{"GOOGLE_CLOUD_X": "1"}
			}
			op, err := e.wf.CreateWorkflow(e.ctx, &workflowspb.CreateWorkflowRequest{Parent: parent, WorkflowId: "bad", Workflow: w})
			if err != nil {
				t.Fatal(err)
			}
			_, err = op.Wait(e.ctx)
			if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("the operation's error = %v, want InvalidArgument with %q", err, tc.want)
			}
			if _, err := e.wf.GetWorkflow(e.ctx, &workflowspb.GetWorkflowRequest{Name: parent + "/workflows/bad"}); status.Code(err) != codes.NotFound {
				t.Errorf("a workflow that failed to deploy exists: %v", err)
			}
		})
	}

	e.deploy("orders", hello)
	op, err := e.wf.UpdateWorkflow(e.ctx, &workflowspb.UpdateWorkflowRequest{
		Workflow:   &workflowspb.Workflow{Name: wfName, SourceCode: &workflowspb.Workflow_SourceContents{SourceContents: "main: ["}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"source_contents"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(e.ctx); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a bad update: %v", err)
	}
	got, _ := e.wf.GetWorkflow(e.ctx, &workflowspb.GetWorkflowRequest{Name: wfName})
	if got.GetSourceContents() != hello {
		t.Errorf("a failed update changed the source: %q", got.GetSourceContents())
	}
}

func TestExecutionResultAndEnv(t *testing.T) {
	e := newEnv(t)
	e.deploy("orders", hello+`
other:
  steps: [{a: {return: 1}}]
`, func(w *workflowspb.Workflow) { w.UserEnvVars = map[string]string{"REGION": "eu"} })

	ex := e.start(`{"name": "Ann"}`)
	if ex.State != executionspb.Execution_ACTIVE && ex.State != executionspb.Execution_SUCCEEDED {
		t.Fatalf("a new execution is %v", ex.State)
	}
	if !strings.HasPrefix(ex.Name, wfName+"/executions/") || ex.WorkflowRevisionId == "" || ex.StartTime == nil {
		t.Errorf("created: %v", ex)
	}
	done := e.waitDone(ex.Name)
	if done.State != executionspb.Execution_SUCCEEDED || done.Result != `"Hello Ann"` || done.Argument != `{"name": "Ann"}` {
		t.Fatalf("done: %v", done)
	}
	if done.EndTime == nil || done.Duration == nil || done.WorkflowRevisionId != ex.WorkflowRevisionId {
		t.Errorf("times and revision: %v", done)
	}

	e.deploy("envs", `
- r:
    return:
      project: ${sys.get_env("GOOGLE_CLOUD_PROJECT_ID")}
      workflow: ${sys.get_env("GOOGLE_CLOUD_WORKFLOW_ID")}
      execution: ${sys.get_env("GOOGLE_CLOUD_WORKFLOW_EXECUTION_ID")}
      revision: ${sys.get_env("GOOGLE_CLOUD_WORKFLOW_REVISION_ID")}
      region: ${sys.get_env("REGION")}
      location: ${sys.get_env("GOOGLE_CLOUD_LOCATION")}`, func(w *workflowspb.Workflow) { w.UserEnvVars = map[string]string{"REGION": "eu"} })
	envEx, err := e.ex.CreateExecution(e.ctx, &executionspb.CreateExecutionRequest{Parent: parent + "/workflows/envs"})
	if err != nil {
		t.Fatal(err)
	}
	res := e.waitDone(envEx.Name)
	var got map[string]string
	if err := json.Unmarshal([]byte(res.Result), &got); err != nil {
		t.Fatalf("result %q: %v", res.Result, err)
	}
	id := envEx.Name[strings.LastIndex(envEx.Name, "/")+1:]
	if got["project"] != "my-project" || got["workflow"] != "envs" || got["execution"] != id || got["region"] != "eu" ||
		got["location"] != "europe-west1" || got["revision"] != res.WorkflowRevisionId {
		t.Errorf("environment: %v", got)
	}

	if _, err := e.ex.CreateExecution(e.ctx, &executionspb.CreateExecutionRequest{Parent: wfName, Execution: &executionspb.Execution{Argument: "{nope"}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("an argument that isn't JSON: %v", err)
	}
	if _, err := e.ex.CreateExecution(e.ctx, &executionspb.CreateExecutionRequest{Parent: parent + "/workflows/missing"}); status.Code(err) != codes.NotFound {
		t.Errorf("an unknown workflow: %v", err)
	}
	if _, err := e.ex.GetExecution(e.ctx, &executionspb.GetExecutionRequest{Name: wfName + "/executions/nope"}); status.Code(err) != codes.NotFound {
		t.Errorf("an unknown execution: %v", err)
	}
}

func TestExecutionFailure(t *testing.T) {
	e := newEnv(t)
	e.deploy("orders", `
main:
  steps:
    - prepare:
        assign: [{n: 1}]
    - go:
        call: inner
inner:
  steps:
    - fail:
        raise:
          code: 42
          message: out of stock
          tags: [StockError]
`)
	done := e.waitDone(e.start("").Name)
	if done.State != executionspb.Execution_FAILED || done.Result != "" {
		t.Fatalf("done: %v", done)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(done.Error.Payload), &payload); err != nil || payload["message"] != "out of stock" || payload["code"] != float64(42) {
		t.Errorf("payload %q: %v", done.Error.Payload, err)
	}
	if !strings.Contains(done.Error.Context, "out of stock") || !strings.Contains(done.Error.Context, "in step fail, routine inner") {
		t.Errorf("context %q", done.Error.Context)
	}
	st := done.Error.StackTrace.GetElements()
	if len(st) != 2 || st[0].Step != "fail" || st[0].Routine != "inner" || st[1].Step != "go" || st[1].Routine != "main" {
		t.Errorf("stack trace %v", st)
	}
}

func TestSleepFollowsTheClockAndShowsCurrentSteps(t *testing.T) {
	e := newEnv(t)
	e.deploy("orders", `
- before:
    assign: [{t0: "${sys.now()}"}]
- nap:
    call: sys.sleep
    args: {seconds: 3600}
- after:
    return: ${sys.now() - t0}`)
	ex := e.start("")
	e.clock.waitSleepers(t, 1)
	got, err := e.ex.GetExecution(e.ctx, &executionspb.GetExecutionRequest{Name: ex.Name})
	if err != nil || got.State != executionspb.Execution_ACTIVE {
		t.Fatalf("while asleep: %v %v", got, err)
	}
	if steps := got.Status.GetCurrentSteps(); len(steps) != 1 || steps[0].Routine != "main" || steps[0].Step != "nap" {
		t.Errorf("current steps %v", steps)
	}
	e.clock.Advance(59 * time.Minute)
	if again, _ := e.ex.GetExecution(e.ctx, &executionspb.GetExecutionRequest{Name: ex.Name}); again.State != executionspb.Execution_ACTIVE {
		t.Fatalf("after 59 minutes: %v", again.State)
	}
	e.clock.Advance(time.Minute)
	done := e.waitDone(ex.Name)
	if done.State != executionspb.Execution_SUCCEEDED || done.Result != "3600.0" {
		t.Errorf("done: %v", done)
	}
	if done.Duration.AsDuration() != time.Hour {
		t.Errorf("duration %v, want 1h on the clock", done.Duration.AsDuration())
	}
}

func TestCancelExecution(t *testing.T) {
	e := newEnv(t)
	e.deploy("orders", "- nap:\n    call: sys.sleep\n    args: {seconds: 3600}\n")
	ex := e.start("")
	e.clock.waitSleepers(t, 1)
	got, err := e.ex.CancelExecution(e.ctx, &executionspb.CancelExecutionRequest{Name: ex.Name})
	if err != nil || got.State != executionspb.Execution_CANCELLED || got.EndTime == nil {
		t.Fatalf("cancel: %v %v", got, err)
	}
	e.clock.waitNoSleepers(t)      // cancelling wakes the sleeper
	e.clock.Advance(2 * time.Hour) // the workflow must not finish after it
	again, _ := e.ex.GetExecution(e.ctx, &executionspb.GetExecutionRequest{Name: ex.Name})
	if again.State != executionspb.Execution_CANCELLED || again.Result != "" {
		t.Errorf("after the clock moved: %v", again)
	}
	if _, err := e.ex.CancelExecution(e.ctx, &executionspb.CancelExecutionRequest{Name: ex.Name}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("cancelling twice: %v", err)
	}
}

func TestListExecutions(t *testing.T) {
	e := newEnv(t)
	e.deploy("orders", hello)
	first := e.start(`{"name": "a"}`)
	e.waitDone(first.Name)
	e.clock.Advance(time.Minute)
	second := e.start(`{"name": "b"}`)
	e.waitDone(second.Name)

	list := func(view executionspb.ExecutionView) []*executionspb.Execution {
		var out []*executionspb.Execution
		for it := e.ex.ListExecutions(e.ctx, &executionspb.ListExecutionsRequest{Parent: wfName, View: view, PageSize: 1}); ; {
			x, err := it.Next()
			if err != nil {
				return out
			}
			out = append(out, x)
		}
	}
	basic := list(executionspb.ExecutionView_BASIC)
	if len(basic) != 2 || basic[0].Name != second.Name || basic[1].Name != first.Name {
		t.Fatalf("newest first: %v", basic)
	}
	if basic[0].Result != "" || basic[0].Argument != "" || basic[0].State != executionspb.Execution_SUCCEEDED {
		t.Errorf("a basic view has state but no result or argument: %v", basic[0])
	}
	if full := list(executionspb.ExecutionView_FULL); full[0].Result != `"Hello b"` {
		t.Errorf("a full view has the result: %v", full[0])
	}
}

func TestHTTPRetriesWaitOnTheClock(t *testing.T) {
	var calls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, "done")
	}))
	defer target.Close()
	e := newEnv(t)
	e.deploy("orders", `
- try_it:
    try:
      call: http.get
      args: {url: `+target.URL+`}
      result: res
    retry: ${http.default_retry}
- out:
    return: ${res.body}`)
	ex := e.start("")
	e.clock.waitSleepers(t, 1)
	if calls.Load() != 1 {
		t.Fatalf("calls before the first backoff: %d", calls.Load())
	}
	e.clock.Advance(time.Second) // the first backoff is 1s
	e.clock.waitSleepers(t, 1)
	if calls.Load() != 2 {
		t.Fatalf("calls before the second backoff: %d", calls.Load())
	}
	e.clock.Advance(2 * time.Second) // then 2s
	done := e.waitDone(ex.Name)
	if done.State != executionspb.Execution_SUCCEEDED || done.Result != `"done"` || calls.Load() != 3 {
		t.Errorf("done: %v after %d calls", done, calls.Load())
	}
}

func TestLogs(t *testing.T) {
	e := newEnv(t)
	e.deploy("orders", `
- say:
    call: sys.log
    args: {text: hello, severity: WARNING}
- say_json:
    call: sys.log
    args: {json: {order: 7}}
- hash:
    call: text.to_upper
    args: {source: x}
- bad:
    try:
      call: http.get
      args: {url: "http://127.0.0.1:1/"}
    except:
      as: e
      assign: [{x: 1}]`, func(w *workflowspb.Workflow) { w.CallLogLevel = workflowspb.Workflow_LOG_ALL_CALLS })
	e.waitDone(e.start("").Name)
	var user, system []*loggingpb.LogEntry
	for _, le := range e.logs.all() {
		switch le.LogName {
		case "projects/my-project/logs/workflows.googleapis.com%2Fexecutions":
			user = append(user, le)
		case "projects/my-project/logs/workflows.googleapis.com%2Fexecutions_system":
			system = append(system, le)
		default:
			t.Errorf("unexpected log %s", le.LogName)
		}
	}
	if len(user) != 2 || user[0].GetTextPayload() != "hello" || user[0].Severity.String() != "WARNING" || user[1].GetJsonPayload().AsMap()["order"] != float64(7) {
		t.Errorf("sys.log entries: %v", user)
	}
	if r := user[0].Resource; r.Type != "workflows.googleapis.com/Workflow" || r.Labels["workflow_id"] != "orders" || r.Labels["resource_container"] != "my-project" {
		t.Errorf("resource: %v", r)
	}
	var texts []string
	for _, le := range system {
		texts = append(texts, le.GetTextPayload())
	}
	joined := strings.Join(texts, "\n")
	if !strings.Contains(joined, "Called sys.log") || !strings.Contains(joined, "Called text.to_upper") || !strings.Contains(joined, "Call http.get failed: ConnectionError") {
		t.Errorf("call logs: %q", joined)
	}

	// Without a call log level, only sys.log writes.
	e2 := newEnv(t)
	e2.deploy("orders", "- say:\n    call: sys.log\n    args: {text: hi}\n")
	e2.waitDone(e2.start("").Name)
	if n := len(e2.logs.all()); n != 1 {
		t.Errorf("entries without call logging: %d, want 1", n)
	}
}

func TestExecutionsEndWhenTheWorkflowIsDeleted(t *testing.T) {
	e := newEnv(t)
	e.deploy("orders", "- nap:\n    call: sys.sleep\n    args: {seconds: 3600}\n")
	ex := e.start("")
	e.clock.waitSleepers(t, 1)
	op, err := e.wf.DeleteWorkflow(e.ctx, &workflowspb.DeleteWorkflowRequest{Name: wfName})
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Wait(e.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ex.GetExecution(e.ctx, &executionspb.GetExecutionRequest{Name: ex.Name}); status.Code(err) != codes.NotFound {
		t.Errorf("execution of a deleted workflow: %v", err)
	}
	e.clock.waitNoSleepers(t) // the sleeper was cancelled, not left behind
}

func TestStateSurvivesARestart(t *testing.T) {
	e := newEnv(t)
	e.deploy("orders", hello+"\n")
	finished := e.start(`{"name": "Ann"}`)
	e.waitDone(finished.Name)
	e.deploy("sleepy", "- nap:\n    call: sys.sleep\n    args: {seconds: 3600}\n")
	running, err := e.ex.CreateExecution(e.ctx, &executionspb.CreateExecutionRequest{Parent: parent + "/workflows/sleepy"})
	if err != nil {
		t.Fatal(err)
	}
	e.clock.waitSleepers(t, 1)

	e.close()
	e.open()

	got, err := e.ex.GetExecution(e.ctx, &executionspb.GetExecutionRequest{Name: finished.Name})
	if err != nil || got.Result != `"Hello Ann"` {
		t.Errorf("finished execution after a restart: %v %v", got, err)
	}
	got, err = e.ex.GetExecution(e.ctx, &executionspb.GetExecutionRequest{Name: running.Name})
	if err != nil || got.State != executionspb.Execution_FAILED || !strings.Contains(got.Error.Payload, "gcp-local stopped") {
		t.Errorf("execution that was running at the restart: %v %v", got, err)
	}
	if w, err := e.wf.GetWorkflow(e.ctx, &workflowspb.GetWorkflowRequest{Name: wfName}); err != nil || w.GetSourceContents() == "" {
		t.Errorf("workflow after a restart: %v %v", w, err)
	}
}

// The REST paths Terraform and gcloud use, both APIs on one port.
func TestREST(t *testing.T) {
	e := newEnv(t)
	do := func(method, path, body string) (int, map[string]any) {
		req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}
	src, _ := json.Marshal(hello)
	code, op := do("POST", "/v1/"+parent+"/workflows?workflowId=orders", `{"sourceContents": `+string(src)+`, "labels": {"a": "b"}}`)
	if code != 200 || op["done"] != true {
		t.Fatalf("create: %d %v", code, op)
	}
	if code, got := do("GET", "/v1/"+op["name"].(string), ""); code != 200 || got["done"] != true || got["response"].(map[string]any)["revisionId"] == nil {
		t.Errorf("operation: %d %v", code, got)
	}
	if code, got := do("GET", "/v1/"+wfName, ""); code != 200 || got["state"] != "ACTIVE" || got["labels"].(map[string]any)["a"] != "b" {
		t.Errorf("workflow: %d %v", code, got)
	}
	if code, got := do("PATCH", "/v1/"+wfName+"?updateMask=description", `{"description": "new"}`); code != 200 || got["done"] != true {
		t.Errorf("patch: %d %v", code, got)
	}
	if code, got := do("GET", "/v1/"+wfName+":listRevisions", ""); code != 200 || len(got["workflows"].([]any)) != 2 {
		t.Errorf("revisions: %d %v", code, got)
	}
	code, ex := do("POST", "/v1/"+wfName+"/executions", `{"argument": "{\"name\": \"Bo\"}"}`)
	if code != 200 || ex["name"] == nil {
		t.Fatalf("execution: %d %v", code, ex)
	}
	e.waitDone(ex["name"].(string))
	if code, got := do("GET", "/v1/"+ex["name"].(string), ""); code != 200 || got["result"] != `"Hello Bo"` || got["state"] != "SUCCEEDED" {
		t.Errorf("get execution: %d %v", code, got)
	}
	if code, got := do("GET", "/v1/"+wfName+"/executions", ""); code != 200 || len(got["executions"].([]any)) != 1 {
		t.Errorf("list executions: %d %v", code, got)
	}
	if code, _ := do("POST", "/v1/"+ex["name"].(string)+":cancel", "{}"); code != 400 {
		t.Errorf("cancel of a finished execution: %d, want 400 (FAILED_PRECONDITION)", code)
	}
	if code, got := do("DELETE", "/v1/"+wfName, ""); code != 200 || got["done"] != true {
		t.Errorf("delete: %d %v", code, got)
	}
}

func TestSummaries(t *testing.T) {
	e := newEnv(t)
	e.deploy("orders", hello)
	e.waitDone(e.start(`{"name": "Ann"}`).Name)
	e.waitDone(e.start(`{"name": "Ben"}`).Name)
	sums, err := e.svc.Summaries("my-project")
	if err != nil {
		t.Fatal(err)
	}
	if len(sums) != 1 || sums[0].ID != "orders" || sums[0].Location != "europe-west1" || sums[0].State != "ACTIVE" ||
		sums[0].Revision == "" || sums[0].Executions != 2 {
		t.Errorf("summaries: %+v", sums)
	}
}
