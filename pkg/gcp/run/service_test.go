package run

// These tests drive the service with the real Cloud Run client over REST (as
// Terraform calls it) and the real Secret Manager, with a fake container
// runtime whose "containers" echo what they receive. Docker itself is tested
// by the IaC acceptance test with STACKYARD_DOCKER_TESTS=1.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	ltype "google.golang.org/genproto/googleapis/logging/type"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	run "cloud.google.com/go/run/apiv2"
	"cloud.google.com/go/run/apiv2/runpb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/6cclab/stackyard/pkg/containers/containerstest"
	"github.com/6cclab/stackyard/pkg/gcp/secretmanager"
)

const parent = "projects/my-project/locations/europe-west1"

type env struct {
	t        *testing.T
	svc      *Service
	rt       *containerstest.Runtime
	srv      *httptest.Server
	services *run.ServicesClient
	revs     *run.RevisionsClient
	secrets  *secretmanager.Service
	jobs     *run.JobsClient
	execs    *run.ExecutionsClient
	tasks    *run.TasksClient
	timers   *timers
	logs     *logCollector
}

// logCollector keeps the entries Cloud Run writes.
type logCollector struct {
	mu      sync.Mutex
	entries []*loggingpb.LogEntry
	added   chan struct{} // signalled on each write
}

func (l *logCollector) Write(e ...*loggingpb.LogEntry) {
	l.mu.Lock()
	l.entries = append(l.entries, e...)
	l.mu.Unlock()
	select {
	case l.added <- struct{}{}:
	default:
	}
}

// waitFor returns the first entry in log (run.googleapis.com/LOG) that
// match accepts, waiting for it to be written.
func (l *logCollector) waitFor(t *testing.T, log string, match func(*loggingpb.LogEntry) bool) *loggingpb.LogEntry {
	t.Helper()
	backstop := time.After(30 * time.Second)
	for {
		l.mu.Lock()
		for _, e := range l.entries {
			if strings.HasSuffix(e.LogName, "/logs/run.googleapis.com%2F"+log) && match(e) {
				l.mu.Unlock()
				return e
			}
		}
		l.mu.Unlock()
		select {
		case <-l.added:
		case <-backstop:
			t.Fatalf("no %s entry like that was written", log)
		}
	}
}

// timers stands in for task timeouts: the test fires them.
type timers struct {
	mu      sync.Mutex
	pending []chan time.Time
	added   chan time.Duration
}

func (tm *timers) after(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	tm.mu.Lock()
	tm.pending = append(tm.pending, ch)
	tm.mu.Unlock()
	select {
	case tm.added <- d:
	default:
	}
	return ch
}

// fire ends every timeout started so far.
func (tm *timers) fire() {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	for _, ch := range tm.pending {
		ch <- time.Time{}
	}
	tm.pending = nil
}

func newEnv(t *testing.T) *env { t.Helper(); return newEnvWith(t, nil) }

// newEnvWith is newEnv with more options set by with.
func newEnvWith(t *testing.T, with func(*Options)) *env {
	t.Helper()
	dir := t.TempDir()
	clock := func() time.Time { return time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC) }
	sm, err := secretmanager.Open(dir, clock)
	if err != nil {
		t.Fatal(err)
	}
	rt := containerstest.New()
	tm := &timers{added: make(chan time.Duration, 100)}
	logs := &logCollector{added: make(chan struct{}, 1)}
	srv := httptest.NewUnstartedServer(nil)
	opts := Options{
		After: tm.after, Logs: logs,
		BaseURL: "http://" + srv.Listener.Addr().String(), Runtime: rt, Secrets: sm,
		ContainerEnv: map[string]string{"PUBSUB_EMULATOR_HOST": "host.docker.internal:9002"},
		Now:          clock, ColdStart: 30 * time.Second, // backstop
		Images: func(image string) string {
			return strings.Replace(image, "europe-west1-docker.pkg.dev/", "localhost:9012/", 1)
		},
	}
	if with != nil {
		with(&opts)
	}
	svc, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	h, err := svc.Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv.Config.Handler = h
	srv.Start()
	ctx := context.Background()
	copts := []option.ClientOption{option.WithEndpoint(srv.URL), option.WithoutAuthentication()}
	services, err := run.NewServicesRESTClient(ctx, copts...)
	if err != nil {
		t.Fatal(err)
	}
	revs, err := run.NewRevisionsRESTClient(ctx, copts...)
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := run.NewJobsRESTClient(ctx, copts...)
	if err != nil {
		t.Fatal(err)
	}
	execs, err := run.NewExecutionsRESTClient(ctx, copts...)
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := run.NewTasksRESTClient(ctx, copts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		services.Close()
		revs.Close()
		jobs.Close()
		execs.Close()
		tasks.Close()
		srv.Close()
		svc.Close()
		sm.Close()
	})
	return &env{t: t, svc: svc, rt: rt, srv: srv, services: services, revs: revs, secrets: sm, jobs: jobs, execs: execs, tasks: tasks, timers: tm, logs: logs}
}

// wait waits for an operation to finish and returns it.
func (e *env) wait(name string) *longrunningpb.Operation {
	e.t.Helper()
	op, err := e.svc.WaitOperation(context.Background(), &longrunningpb.WaitOperationRequest{Name: name, Timeout: durationpb.New(30 * time.Second)})
	if err != nil || !op.Done {
		e.t.Fatalf("operation %s didn't finish: %v %v", name, op, err)
	}
	return op
}

func (e *env) create(id string, s *runpb.Service) *runpb.Service {
	e.t.Helper()
	op, err := e.services.CreateService(context.Background(), &runpb.CreateServiceRequest{Parent: parent, ServiceId: id, Service: s})
	if err != nil {
		e.t.Fatal(err)
	}
	if res := e.wait(op.Name()); res.GetError() != nil {
		e.t.Fatalf("deploy %s: %v", id, res.GetError())
	}
	got, err := op.Wait(context.Background()) // the client reads the finished operation over REST
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

func (e *env) update(s *runpb.Service) *runpb.Service {
	e.t.Helper()
	op, err := e.services.UpdateService(context.Background(), &runpb.UpdateServiceRequest{Service: s})
	if err != nil {
		e.t.Fatal(err)
	}
	if res := e.wait(op.Name()); res.GetError() != nil {
		e.t.Fatalf("update: %v", res.GetError())
	}
	got, err := op.Wait(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

// call sends a request, to a Host when one is given, and decodes the echo.
func (e *env) call(method, host, path string) (int, containerstest.Echo) {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader("payload"))
	if host != "" {
		req.Host = host
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var out containerstest.Echo
	if json.Unmarshal(raw, &out) != nil {
		out.Body = string(raw) // an error from gcp-local
	}
	return res.StatusCode, out
}

func webService(image string) *runpb.Service {
	return &runpb.Service{Template: &runpb.RevisionTemplate{Containers: []*runpb.Container{{
		Image: image,
		Env:   []*runpb.EnvVar{{Name: "GREETING", Values: &runpb.EnvVar_Value{Value: "hi"}}},
	}}}}
}

func TestDeployAndCall(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.rt.Resets = 2 // the first connections fail, as while a container starts
	sec, err := e.secrets.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: "projects/my-project", SecretId: "db-password",
		Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}}}}})
	if err != nil {
		t.Fatal(err)
	}
	e.secrets.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: sec.Name, Payload: &secretmanagerpb.SecretPayload{Data: []byte("s3cret")}})

	s := webService("example.com/web:1")
	c := s.Template.Containers[0]
	c.Ports = []*runpb.ContainerPort{{ContainerPort: 9090}}
	c.Args = []string{"--verbose"}
	c.Env = append(c.Env, &runpb.EnvVar{Name: "DB_PASSWORD", Values: &runpb.EnvVar_ValueSource{ValueSource: &runpb.EnvVarSource{
		SecretKeyRef: &runpb.SecretKeySelector{Secret: "db-password", Version: "latest"}}}})
	got := e.create("web", s)
	if got.TerminalCondition.GetState() != runpb.Condition_CONDITION_SUCCEEDED || got.Reconciling || got.LatestReadyRevision == "" ||
		got.Uri != e.srv.URL+"/my-project/europe-west1/web" || got.Generation != 1 || got.ObservedGeneration != 1 {
		t.Fatalf("deployed: %v", got)
	}
	if len(e.rt.Pulls) != 1 || e.rt.Pulls[0] != "example.com/web:1" {
		t.Errorf("pulls: %v", e.rt.Pulls)
	}

	go func() {
		for range 2 {
			<-e.timers.added
			e.timers.fire()
		}
	}()
	code, echo := e.call("POST", "", "/my-project/europe-west1/web/api/items?x=1")
	if code != 200 || echo.Path != "/api/items" || echo.Query != "x=1" || echo.Body != "payload" || echo.Image != "example.com/web:1" {
		t.Fatalf("call: %d %+v", code, echo)
	}
	revision := got.LatestReadyRevision[strings.LastIndex(got.LatestReadyRevision, "/")+1:]
	if echo.Env["PORT"] != "9090" || echo.Env["K_SERVICE"] != "web" || echo.Env["K_REVISION"] != revision || echo.Env["GREETING"] != "hi" ||
		echo.Env["DB_PASSWORD"] != "s3cret" || echo.Env["PUBSUB_EMULATOR_HOST"] != "host.docker.internal:9002" ||
		len(echo.Args) != 1 || echo.Args[0] != "--verbose" {
		t.Errorf("container: %+v", echo)
	}
	if e.rt.Started[0].Port != "9090" {
		t.Errorf("container port: %q", e.rt.Started[0].Port)
	}

	// The same service at the root of its *.localhost name.
	_, port, _ := strings.Cut(strings.TrimPrefix(e.srv.URL, "http://"), ":")
	code, echo = e.call("GET", "web.europe-west1.my-project.localhost:"+port, "/static/app.js")
	if code != 200 || echo.Path != "/static/app.js" || got.Urls[1] != "http://web.europe-west1.my-project.localhost:"+port {
		t.Errorf("host-based call: %d %+v (urls %v)", code, echo, got.Urls)
	}
	if len(e.rt.Started) != 1 {
		t.Errorf("containers started: %d", len(e.rt.Started))
	}

	rev, err := e.revs.GetRevision(ctx, &runpb.GetRevisionRequest{Name: got.LatestReadyRevision})
	if err != nil || rev.Containers[0].Image != "example.com/web:1" || rev.Service != got.Name {
		t.Errorf("revision: %v %v", rev, err)
	}
	if code, _ := e.call("GET", "", "/my-project/europe-west1/missing"); code != 404 {
		t.Errorf("missing service: %d", code)
	}
}

// What a service prints, and each request it answers, are logged as Cloud
// Run logs them: about the revision, in run.googleapis.com/stdout, stderr
// and requests.
func TestServiceLogs(t *testing.T) {
	e := newEnv(t)
	got := e.create("web", webService("example.com/web:1"))
	revision := got.LatestReadyRevision[strings.LastIndex(got.LatestReadyRevision, "/")+1:]
	req, _ := http.NewRequest("POST", e.srv.URL+"/my-project/europe-west1/web/print", strings.NewReader("plain line\n"+`{"severity":"ERROR","message":"card declined"}`+"\n"))
	req.Header.Set("X-Cloud-Trace-Context", "abc123/7;o=1")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	e.call("POST", "", "/my-project/europe-west1/web/fail")
	big := strings.Repeat("x", 100<<10)
	if res, err := http.Post(e.srv.URL+"/my-project/europe-west1/web/print-stderr", "text/plain", strings.NewReader(big+"\n")); err == nil {
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
	}
	e.logs.waitFor(t, "stderr", func(x *loggingpb.LogEntry) bool { return x.GetTextPayload() == big })
	// The echo's response holds the body, so it's written in several parts.
	stderrCall := e.logs.waitFor(t, "requests", func(x *loggingpb.LogEntry) bool {
		return strings.HasSuffix(x.HttpRequest.GetRequestUrl(), "/print-stderr")
	})
	if stderrCall.HttpRequest.ResponseSize < 100<<10 {
		t.Errorf("response size: %d", stderrCall.HttpRequest.ResponseSize)
	}

	started := e.logs.waitFor(t, "stdout", func(x *loggingpb.LogEntry) bool { return x.GetTextPayload() == "started example.com/web:1" })
	r := started.Resource
	if r.Type != "cloud_run_revision" || r.Labels["service_name"] != "web" || r.Labels["revision_name"] != revision || r.Labels["location"] != "europe-west1" ||
		r.Labels["project_id"] != "my-project" || started.LogName != "projects/my-project/logs/run.googleapis.com%2Fstdout" {
		t.Errorf("started: %v", started)
	}
	e.logs.waitFor(t, "stdout", func(x *loggingpb.LogEntry) bool { return x.GetTextPayload() == "plain line" })
	structured := e.logs.waitFor(t, "stdout", func(x *loggingpb.LogEntry) bool { return x.GetJsonPayload() != nil })
	if structured.Severity != ltype.LogSeverity_ERROR || structured.GetJsonPayload().AsMap()["message"] != "card declined" {
		t.Errorf("structured: %v", structured)
	}
	printed := e.logs.waitFor(t, "requests", func(x *loggingpb.LogEntry) bool { return strings.HasSuffix(x.HttpRequest.GetRequestUrl(), "/print") })
	h := printed.HttpRequest
	if h.RequestMethod != "POST" || h.Status != 200 || h.RequestUrl != e.srv.URL+"/my-project/europe-west1/web/print" || h.RequestSize == 0 || h.ResponseSize == 0 ||
		printed.Severity != ltype.LogSeverity_INFO || printed.Trace != "projects/my-project/traces/abc123" || printed.Resource.Labels["service_name"] != "web" {
		t.Errorf("request log: %v", printed)
	}
	failed := e.logs.waitFor(t, "requests", func(x *loggingpb.LogEntry) bool { return strings.HasSuffix(x.HttpRequest.GetRequestUrl(), "/fail") })
	if failed.HttpRequest.Status != 500 || failed.Severity != ltype.LogSeverity_ERROR {
		t.Errorf("failed request log: %v", failed)
	}
}

// An image Artifact Registry would hold comes from gcp-local's registry,
// while the service keeps the name it was given.
func TestRegistryImage(t *testing.T) {
	e := newEnv(t)
	image := "europe-west1-docker.pkg.dev/my-project/docker/web:1"
	got := e.create("web", webService(image))
	if got.Template.Containers[0].Image != image {
		t.Errorf("service image: %s", got.Template.Containers[0].Image)
	}
	if code, echo := e.call("GET", "", "/my-project/europe-west1/web/"); code != 200 || echo.Image != "localhost:9012/my-project/docker/web:1" {
		t.Errorf("container: %d %s", code, echo.Image)
	}
	e.rt.Mu.Lock()
	defer e.rt.Mu.Unlock()
	if len(e.rt.Pulls) != 1 || e.rt.Pulls[0] != "localhost:9012/my-project/docker/web:1" {
		t.Errorf("pulls: %v", e.rt.Pulls)
	}
}

func TestMissingImage(t *testing.T) {
	e := newEnv(t)
	e.rt.Missing = map[string]bool{"example.com/nope:1": true}
	op, err := e.services.CreateService(context.Background(), &runpb.CreateServiceRequest{Parent: parent, ServiceId: "broken", Service: webService("example.com/nope:1")})
	if err != nil {
		t.Fatal(err)
	}
	res := e.wait(op.Name())
	if res.GetError() == nil || !strings.Contains(res.GetError().Message, "example.com/nope:1 couldn't be pulled") {
		t.Fatalf("operation: %v", res)
	}
	got, _ := e.services.GetService(context.Background(), &runpb.GetServiceRequest{Name: parent + "/services/broken"})
	if got.TerminalCondition.GetState() != runpb.Condition_CONDITION_FAILED || got.Reconciling {
		t.Errorf("service: %v", got)
	}
	if code, echo := e.call("GET", "", "/my-project/europe-west1/broken"); code != 503 || !strings.Contains(echo.Body, "failed to deploy") {
		t.Errorf("call: %d %s", code, echo.Body)
	}
}

// A template change makes a new revision and a new container; other
// changes (labels, say) don't.
func TestUpdateRevisions(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	s := e.create("api", webService("example.com/api:1"))
	first := s.LatestReadyRevision
	e.call("GET", "", "/my-project/europe-west1/api")

	s.Labels = map[string]string{"team": "web"}
	s = e.update(s)
	if s.LatestReadyRevision != first || s.Generation != 2 {
		t.Errorf("a label change made a revision: %s → %s", first, s.LatestReadyRevision)
	}
	e.call("GET", "", "/my-project/europe-west1/api")
	if len(e.rt.Started) != 1 || len(e.rt.Pulls) != 1 {
		t.Errorf("after a label change: %d starts, %d pulls", len(e.rt.Started), len(e.rt.Pulls))
	}

	s.Template.Containers[0].Image = "example.com/api:2"
	s = e.update(s)
	if s.LatestReadyRevision == first {
		t.Fatal("an image change didn't make a revision")
	}
	if _, echo := e.call("GET", "", "/my-project/europe-west1/api"); echo.Image != "example.com/api:2" {
		t.Errorf("after an image change, the container runs %s", echo.Image)
	}
	revs, err := e.revs.ListRevisions(ctx, &runpb.ListRevisionsRequest{Parent: s.Name}).Next()
	if err != nil || revs.Name != s.LatestReadyRevision {
		t.Errorf("newest revision: %v %v", revs, err)
	}
}

func TestDeleteAndIAM(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	s := e.create("gone", webService("example.com/gone:1"))
	pol, err := e.services.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: s.Name, Policy: &iampb.Policy{
		Bindings: []*iampb.Binding{{Role: "roles/run.invoker", Members: []string{"allUsers"}}}}})
	if err != nil || len(pol.Bindings) != 1 {
		t.Fatalf("set policy: %v %v", pol, err)
	}
	if got, err := e.services.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: s.Name}); err != nil || got.Bindings[0].Members[0] != "allUsers" {
		t.Errorf("get policy: %v %v", got, err)
	}
	e.call("GET", "", "/my-project/europe-west1/gone")

	op, err := e.services.DeleteService(ctx, &runpb.DeleteServiceRequest{Name: s.Name})
	if err != nil {
		t.Fatal(err)
	}
	e.wait(op.Name())
	if _, err := e.services.GetService(ctx, &runpb.GetServiceRequest{Name: s.Name}); status.Code(err) != codes.NotFound {
		t.Errorf("after delete: %v", err)
	}
	if _, err := e.revs.GetRevision(ctx, &runpb.GetRevisionRequest{Name: s.LatestReadyRevision}); status.Code(err) != codes.NotFound {
		t.Errorf("revision after delete: %v", err)
	}
	if running := e.rt.Running(); len(running) != 0 {
		t.Errorf("containers left: %v", running)
	}
	if code, _ := e.call("GET", "", "/my-project/europe-west1/gone"); code != 404 {
		t.Errorf("call after delete: %d", code)
	}
	e.create("gone", webService("example.com/gone:1")) // the name is free again
}

// While an image is pulled the service can't be updated, but it can be
// deleted; the held deploy then fails, even if the service was created
// again (with another image) meanwhile.
func TestDeployRaces(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	release := make(chan struct{})
	e.rt.Hold = map[string]chan struct{}{"example.com/slow:1": release}
	held, err := e.svc.CreateService(ctx, &runpb.CreateServiceRequest{Parent: parent, ServiceId: "web", Service: webService("example.com/slow:1")})
	if err != nil {
		t.Fatal(err)
	}
	name := parent + "/services/web"
	upd := webService("example.com/slow:2")
	upd.Name = name
	if _, err := e.svc.UpdateService(ctx, &runpb.UpdateServiceRequest{Service: upd}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("update while deploying: %v", err)
	}
	if code, echo := e.call("GET", "", "/my-project/europe-west1/web"); code != 503 || !strings.Contains(echo.Body, "still deploying") {
		t.Errorf("call while deploying: %d %s", code, echo.Body)
	}

	del, err := e.svc.DeleteService(ctx, &runpb.DeleteServiceRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	e.wait(del.Name)
	again := e.create("web", webService("example.com/fast:1"))

	close(release)
	if op := e.wait(held.Name); op.GetError() == nil || !strings.Contains(op.GetError().Message, "was deleted before this deploy finished") {
		t.Errorf("held deploy: %v", op)
	}
	now, err := e.services.GetService(ctx, &runpb.GetServiceRequest{Name: name})
	if err != nil || now.LatestReadyRevision != again.LatestReadyRevision || now.Template.Containers[0].Image != "example.com/fast:1" {
		t.Errorf("the held deploy changed the new service: %v %v", now, err)
	}

	// Deleted and not created again.
	release = make(chan struct{})
	e.rt.Mu.Lock()
	e.rt.Hold["example.com/slow:1"] = release
	e.rt.Mu.Unlock()
	held, err = e.svc.CreateService(ctx, &runpb.CreateServiceRequest{Parent: parent, ServiceId: "gone", Service: webService("example.com/slow:1")})
	if err != nil {
		t.Fatal(err)
	}
	del, err = e.svc.DeleteService(ctx, &runpb.DeleteServiceRequest{Name: parent + "/services/gone"})
	if err != nil {
		t.Fatal(err)
	}
	e.wait(del.Name)
	close(release)
	if op := e.wait(held.Name); op.GetError() == nil {
		t.Errorf("deploy of a deleted service: %v", op)
	}
}

// A deploy gcp-local stopped in the middle of fails when it starts again.
func TestRestartDuringDeploy(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	rt := containerstest.New()
	rt.Hold = map[string]chan struct{}{"example.com/slow:1": make(chan struct{})} // never released
	svc, err := Open(dir, Options{BaseURL: "http://localhost:9006", Runtime: rt})
	if err != nil {
		t.Fatal(err)
	}
	op, err := svc.CreateService(ctx, &runpb.CreateServiceRequest{Parent: parent, ServiceId: "web", Service: webService("example.com/slow:1")})
	if err != nil {
		t.Fatal(err)
	}
	svc.Close() // cancels the pull

	svc, err = Open(dir, Options{BaseURL: "http://localhost:9006", Runtime: rt})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	got, err := svc.GetOperation(ctx, &longrunningpb.GetOperationRequest{Name: op.Name})
	if err != nil || !got.Done || codes.Code(got.GetError().GetCode()) != codes.Aborted {
		t.Errorf("operation after restart: %v %v", got, err)
	}
	s, err := svc.GetService(ctx, &runpb.GetServiceRequest{Name: parent + "/services/web"})
	if err != nil || s.Reconciling || s.TerminalCondition.GetState() != runpb.Condition_CONDITION_FAILED {
		t.Errorf("service after restart: %v %v", s, err)
	}
}
