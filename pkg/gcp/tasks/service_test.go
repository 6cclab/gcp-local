package tasks

// These tests drive the emulator with the real Go client over gRPC, with a
// stepped clock: time moves only when a test moves it.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	cloudtasks "cloud.google.com/go/cloudtasks/apiv2"
	"cloud.google.com/go/cloudtasks/apiv2/cloudtaskspb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const parent = "projects/my-project/locations/europe-west1"

type stepClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// received is one request a task made.
type received struct {
	path   string
	header http.Header
	body   string
}

type env struct {
	t      *testing.T
	ctx    context.Context
	dir    string
	clock  *stepClock
	svc    *Service
	srv    *httptest.Server
	client *cloudtasks.Client
	opts   Options // what open() adds to the clock
	// target is the app tasks are sent to. It answers with the next code
	// in codes (200 once they run out) and reports each request.
	target     *httptest.Server
	mu         sync.Mutex
	codes      []int
	deliveries chan received
}

func newEnv(t *testing.T) *env {
	e := &env{t: t, ctx: context.Background(), dir: t.TempDir(), deliveries: make(chan received, 100),
		clock: &stepClock{t: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}}
	e.target = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		e.mu.Lock()
		code := 200
		if len(e.codes) > 0 {
			code, e.codes = e.codes[0], e.codes[1:]
		}
		e.mu.Unlock()
		w.WriteHeader(code)
		e.deliveries <- received{r.URL.RequestURI(), r.Header.Clone(), string(body)}
	}))
	t.Cleanup(e.target.Close)
	e.open()
	t.Cleanup(e.close)
	return e
}

func (e *env) open() {
	opts := e.opts
	opts.Now = e.clock.Now
	svc, err := Open(e.dir, opts)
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
	c, err := cloudtasks.NewClient(e.ctx, option.WithEndpoint(srv.Listener.Addr().String()), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		e.t.Fatal(err)
	}
	e.svc, e.srv, e.client = svc, srv, c
}

func (e *env) close() {
	if e.svc == nil {
		return
	}
	e.client.Close()
	e.srv.Close()
	e.svc.Close()
	e.svc = nil
}

func (e *env) advance(d time.Duration) {
	e.clock.mu.Lock()
	e.clock.t = e.clock.t.Add(d)
	e.clock.mu.Unlock()
	e.svc.Wake()
}

func (e *env) respond(codes ...int) {
	e.mu.Lock()
	e.codes = append(e.codes, codes...)
	e.mu.Unlock()
}

// next waits for the next delivery. The deadline is a backstop for a hang;
// with the clock stepped, deliveries happen as soon as they're due.
func (e *env) next() received {
	e.t.Helper()
	select {
	case d := <-e.deliveries:
		return d
	case <-time.After(30 * time.Second):
		e.t.Fatal("no delivery")
		return received{}
	}
}

func (e *env) queue(id string, q *cloudtaskspb.Queue) string {
	e.t.Helper()
	if q == nil {
		q = &cloudtaskspb.Queue{}
	}
	q.Name = parent + "/queues/" + id
	if _, err := e.client.CreateQueue(e.ctx, &cloudtaskspb.CreateQueueRequest{Parent: parent, Queue: q}); err != nil {
		e.t.Fatal(err)
	}
	return q.Name
}

func (e *env) task(queue, id, path string, body string) *cloudtaskspb.Task {
	e.t.Helper()
	t := &cloudtaskspb.Task{MessageType: &cloudtaskspb.Task_HttpRequest{HttpRequest: &cloudtaskspb.HttpRequest{
		Url: e.target.URL + path, Body: []byte(body), Headers: map[string]string{"Content-Type": "application/json"},
	}}}
	if id != "" {
		t.Name = queue + "/tasks/" + id
	}
	created, err := e.client.CreateTask(e.ctx, &cloudtaskspb.CreateTaskRequest{Parent: queue, Task: t})
	if err != nil {
		e.t.Fatal(err)
	}
	return created
}

// waitGone waits until a task has been deleted after its last attempt: the
// attempt's outcome is recorded after the target answers.
func (e *env) waitGone(name string) {
	e.t.Helper()
	backstop := time.Now().Add(30 * time.Second)
	for {
		_, err := e.client.GetTask(e.ctx, &cloudtaskspb.GetTaskRequest{Name: name})
		if status.Code(err) == codes.NotFound {
			return
		}
		if time.Now().After(backstop) {
			e.t.Fatalf("%s is still there: %v", name, err)
		}
		e.svc.mu.Lock() // wait for the attempt to record, not for time
		changed := e.svc.changed
		e.svc.mu.Unlock()
		select {
		case <-changed:
		case <-time.After(time.Second):
		}
	}
}

// waitFor waits until a task shows n dispatches.
func (e *env) waitFor(name string, n int32) *cloudtaskspb.Task {
	e.t.Helper()
	backstop := time.Now().Add(30 * time.Second)
	for {
		e.svc.mu.Lock()
		changed := e.svc.changed
		e.svc.mu.Unlock()
		task, err := e.client.GetTask(e.ctx, &cloudtaskspb.GetTaskRequest{Name: name})
		if err != nil {
			e.t.Fatal(err)
		}
		if task.DispatchCount == n {
			return task
		}
		if time.Now().After(backstop) {
			e.t.Fatalf("%s: %d dispatches, want %d", name, task.DispatchCount, n)
		}
		select {
		case <-changed:
		case <-time.After(time.Second):
		}
	}
}

func TestDelivery(t *testing.T) {
	e := newEnv(t)
	q := e.queue("emails", nil)
	got, err := e.client.GetQueue(e.ctx, &cloudtaskspb.GetQueueRequest{Name: q})
	if err != nil || got.State != cloudtaskspb.Queue_RUNNING || got.RateLimits.MaxBurstSize != 100 || got.RetryConfig.MaxAttempts != 100 {
		t.Fatalf("queue: %v %v", got, err)
	}

	created := e.task(q, "welcome-1", "/send?to=ann", `{"user":"ann"}`)
	if created.GetHttpRequest().Body != nil || created.View != cloudtaskspb.Task_BASIC {
		t.Errorf("a created task's BASIC view shows its body: %v", created)
	}
	d := e.next()
	if d.path != "/send?to=ann" || d.body != `{"user":"ann"}` || d.header.Get("Content-Type") != "application/json" {
		t.Errorf("delivery: %+v", d)
	}
	for k, want := range map[string]string{
		"User-Agent": "Google-Cloud-Tasks", "X-Cloudtasks-Queuename": "emails", "X-Cloudtasks-Taskname": "welcome-1",
		"X-Cloudtasks-Taskretrycount": "0", "X-Cloudtasks-Taskexecutioncount": "0", "X-Cloudtasks-Tasketa": "1796299200.000000",
	} {
		if got := d.header.Get(k); got != want {
			t.Errorf("header %s: %q, want %q", k, got, want)
		}
	}
	e.waitGone(created.Name)

	// A finished task's name stays taken for an hour.
	_, err = e.client.CreateTask(e.ctx, &cloudtaskspb.CreateTaskRequest{Parent: q, Task: &cloudtaskspb.Task{Name: created.Name,
		MessageType: &cloudtaskspb.Task_HttpRequest{HttpRequest: &cloudtaskspb.HttpRequest{Url: e.target.URL}}}})
	if status.Code(err) != codes.AlreadyExists {
		t.Errorf("reusing a name: %v", err)
	}
	e.advance(61 * time.Minute)
	e.task(q, "welcome-1", "/send", "")
	e.next()
}

func TestRetries(t *testing.T) {
	e := newEnv(t)
	q := e.queue("flaky", &cloudtaskspb.Queue{RetryConfig: &cloudtaskspb.RetryConfig{
		MaxAttempts: 3, MinBackoff: durationpb.New(10 * time.Second), MaxBackoff: durationpb.New(time.Minute), MaxDoublings: 2,
	}})
	e.respond(500, 503, 500)
	task := e.task(q, "", "/work", "x")
	start := e.clock.Now()

	e.next()
	got := e.waitFor(task.Name, 1)
	// The retry waits min_backoff, on the service's clock.
	if !got.ScheduleTime.AsTime().Equal(start.Add(10*time.Second)) || got.ResponseCount != 1 || got.LastAttempt.ResponseStatus.GetCode() != int32(codes.Internal) {
		t.Fatalf("after the first failure: %v", got)
	}
	e.advance(10 * time.Second)
	d := e.next()
	if d.header.Get("X-Cloudtasks-Taskretrycount") != "1" || d.header.Get("X-Cloudtasks-Taskpreviousresponse") != "500" {
		t.Errorf("retry headers: %v", d.header)
	}
	got = e.waitFor(task.Name, 2)
	if !got.ScheduleTime.AsTime().Equal(start.Add(30 * time.Second)) { // then twice that
		t.Fatalf("after the second failure: %v", got.ScheduleTime.AsTime())
	}
	e.advance(20 * time.Second)
	e.next()
	// Three attempts used: Cloud Tasks drops the task.
	e.waitGone(task.Name)
}

func TestPauseRunAndSchedule(t *testing.T) {
	e := newEnv(t)
	q := e.queue("batch", nil)
	if _, err := e.client.PauseQueue(e.ctx, &cloudtaskspb.PauseQueueRequest{Name: q}); err != nil {
		t.Fatal(err)
	}
	waiting := e.task(q, "waiting", "/waiting", "")
	forced := e.task(q, "forced", "/forced", "")
	// RunTask dispatches even from a paused queue; the dispatcher passed the
	// other task by in the same look.
	if _, err := e.client.RunTask(e.ctx, &cloudtaskspb.RunTaskRequest{Name: forced.Name}); err != nil {
		t.Fatal(err)
	}
	if d := e.next(); d.path != "/forced" {
		t.Fatalf("first delivery from a paused queue: %s", d.path)
	}
	e.waitGone(forced.Name)
	if got := e.waitFor(waiting.Name, 0); got.DispatchCount != 0 {
		t.Fatal("the paused queue dispatched")
	}

	// A task scheduled for later waits for its time.
	later := &cloudtaskspb.Task{ScheduleTime: timestamppb.New(e.clock.Now().Add(time.Hour)),
		MessageType: &cloudtaskspb.Task_HttpRequest{HttpRequest: &cloudtaskspb.HttpRequest{Url: e.target.URL + "/later"}}}
	if _, err := e.client.CreateTask(e.ctx, &cloudtaskspb.CreateTaskRequest{Parent: q, Task: later}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.ResumeQueue(e.ctx, &cloudtaskspb.ResumeQueueRequest{Name: q}); err != nil {
		t.Fatal(err)
	}
	if d := e.next(); d.path != "/waiting" {
		t.Fatalf("after resuming: %s", d.path)
	}
	e.advance(time.Hour)
	if d := e.next(); d.path != "/later" {
		t.Fatalf("after an hour: %s", d.path)
	}
}

func TestRateLimit(t *testing.T) {
	e := newEnv(t)
	slow := e.queue("slow", &cloudtaskspb.Queue{RateLimits: &cloudtaskspb.RateLimits{MaxDispatchesPerSecond: 1}})
	other := e.queue("other", nil)
	if _, err := e.client.PauseQueue(e.ctx, &cloudtaskspb.PauseQueueRequest{Name: other}); err != nil {
		t.Fatal(err)
	}
	a := e.task(slow, "a", "/a", "")
	e.next()
	e.waitGone(a.Name)
	b := e.task(slow, "b", "/b", "")
	// A forced task in another queue: once it's delivered, the dispatcher
	// has looked at the slow queue with no token for b.
	sync := e.task(other, "sync", "/sync", "")
	e.client.RunTask(e.ctx, &cloudtaskspb.RunTaskRequest{Name: sync.Name})
	if d := e.next(); d.path != "/sync" {
		t.Fatalf("got %s before the sync task: the rate limit let b through", d.path)
	}
	if got := e.waitFor(b.Name, 0); got.DispatchCount != 0 {
		t.Fatal("b went out without a token")
	}
	e.advance(time.Second)
	if d := e.next(); d.path != "/b" {
		t.Fatalf("a second later: %s", d.path)
	}
}

func TestAuthAndOverrides(t *testing.T) {
	e := newEnv(t)
	// The queue sends every task to the target, whatever URL it names.
	q := e.queue("routed", &cloudtaskspb.Queue{HttpTarget: &cloudtaskspb.HttpTarget{
		UriOverride: &cloudtaskspb.UriOverride{
			Scheme: cloudtaskspb.UriOverride_HTTP.Enum(), Host: strPtr("127.0.0.1"), Port: int64Ptr(int64(e.target.Listener.Addr().(*net.TCPAddr).Port)),
			PathOverride: &cloudtaskspb.PathOverride{Path: "/routed"},
		},
		HeaderOverrides: []*cloudtaskspb.HttpTarget_HeaderOverride{{Header: &cloudtaskspb.HttpTarget_Header{Key: "X-Env", Value: "local"}}},
	}})
	_, err := e.client.CreateTask(e.ctx, &cloudtaskspb.CreateTaskRequest{Parent: q, Task: &cloudtaskspb.Task{
		MessageType: &cloudtaskspb.Task_HttpRequest{HttpRequest: &cloudtaskspb.HttpRequest{
			Url: "https://worker-abc123-ew.a.run.app/old",
			AuthorizationHeader: &cloudtaskspb.HttpRequest_OidcToken{OidcToken: &cloudtaskspb.OidcToken{
				ServiceAccountEmail: "tasks@my-project.iam.gserviceaccount.com"}},
		}}}})
	if err != nil {
		t.Fatal(err)
	}
	d := e.next()
	if d.path != "/routed" || d.header.Get("X-Env") != "local" {
		t.Errorf("override: %+v", d)
	}
	// An OIDC token with Google's claims; the audience defaults to the URL.
	tok := strings.TrimPrefix(d.header.Get("Authorization"), "Bearer ")
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("token: %q", tok)
	}
	raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims map[string]any
	json.Unmarshal(raw, &claims)
	if claims["email"] != "tasks@my-project.iam.gserviceaccount.com" || claims["aud"] != "http://127.0.0.1:"+portOf(e.target)+"/routed" || claims["iss"] != "https://accounts.google.com" {
		t.Errorf("claims: %v", claims)
	}

	// An OAuth token is the service account's access token, which
	// gcp-local's APIs accept as that account when IAM is enforced.
	if _, err := e.client.CreateTask(e.ctx, &cloudtaskspb.CreateTaskRequest{Parent: q, Task: &cloudtaskspb.Task{
		MessageType: &cloudtaskspb.Task_HttpRequest{HttpRequest: &cloudtaskspb.HttpRequest{
			Url: "https://pubsub.googleapis.com/v1/projects/p/topics/t:publish",
			AuthorizationHeader: &cloudtaskspb.HttpRequest_OauthToken{OauthToken: &cloudtaskspb.OAuthToken{
				ServiceAccountEmail: "publisher@my-project.iam.gserviceaccount.com"}},
		}}}}); err != nil {
		t.Fatal(err)
	}
	if got := e.next().header.Get("Authorization"); got != "Bearer gcp-local:serviceAccount:publisher@my-project.iam.gserviceaccount.com" {
		t.Errorf("OAuth token: %q", got)
	}
}

func TestPersistenceAndAdmin(t *testing.T) {
	e := newEnv(t)
	q := e.queue("jobs", nil)
	e.client.PauseQueue(e.ctx, &cloudtaskspb.PauseQueueRequest{Name: q})
	e.task(q, "kept", "/kept", "body")

	// Queues and waiting tasks survive a restart.
	e.close()
	e.open()
	tasks := listTasks(t, e, q)
	if len(tasks) != 1 || !strings.HasSuffix(tasks[0].Name, "/kept") {
		t.Fatalf("after a restart: %v", tasks)
	}
	full, _ := e.client.GetTask(e.ctx, &cloudtaskspb.GetTaskRequest{Name: tasks[0].Name, ResponseView: cloudtaskspb.Task_FULL})
	if string(full.GetHttpRequest().GetBody()) != "body" {
		t.Errorf("FULL view: %v", full)
	}
	e.client.ResumeQueue(e.ctx, &cloudtaskspb.ResumeQueueRequest{Name: q})
	if d := e.next(); d.path != "/kept" {
		t.Errorf("after resuming: %s", d.path)
	}

	// Update with a mask changes only what it names.
	upd, err := e.client.UpdateQueue(e.ctx, &cloudtaskspb.UpdateQueueRequest{
		Queue:      &cloudtaskspb.Queue{Name: q, RateLimits: &cloudtaskspb.RateLimits{MaxDispatchesPerSecond: 5}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"rate_limits.max_dispatches_per_second"}},
	})
	if err != nil || upd.RateLimits.MaxDispatchesPerSecond != 5 || upd.RateLimits.MaxBurstSize != 5 || upd.RetryConfig.MaxAttempts != 100 {
		t.Errorf("update: %v %v", upd, err)
	}

	// Purge removes waiting tasks; deleting the queue removes the rest.
	e.client.PauseQueue(e.ctx, &cloudtaskspb.PauseQueueRequest{Name: q})
	e.task(q, "", "/a", "")
	e.task(q, "", "/b", "")
	if _, err := e.client.PurgeQueue(e.ctx, &cloudtaskspb.PurgeQueueRequest{Name: q}); err != nil {
		t.Fatal(err)
	}
	if n := len(listTasks(t, e, q)); n != 0 {
		t.Errorf("after a purge: %d tasks", n)
	}
	// An update without a mask replaces the settings, not the state or the
	// purge time.
	upd, err = e.client.UpdateQueue(e.ctx, &cloudtaskspb.UpdateQueueRequest{Queue: &cloudtaskspb.Queue{Name: q}})
	if err != nil || upd.State != cloudtaskspb.Queue_PAUSED || upd.PurgeTime == nil || upd.RateLimits.MaxDispatchesPerSecond != 500 {
		t.Errorf("update without a mask: %v %v", upd, err)
	}
	if err := e.client.DeleteQueue(e.ctx, &cloudtaskspb.DeleteQueueRequest{Name: q}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.GetQueue(e.ctx, &cloudtaskspb.GetQueueRequest{Name: q}); status.Code(err) != codes.NotFound {
		t.Errorf("after delete: %v", err)
	}
	if _, err := e.client.CreateQueue(e.ctx, &cloudtaskspb.CreateQueueRequest{Parent: parent, Queue: &cloudtaskspb.Queue{Name: parent + "/queues/bad_name"}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("bad queue ID: %v", err)
	}

	// REST works on the same port, as Terraform calls it.
	res, err := http.Get(e.srv.URL + "/v2/" + parent + "/queues")
	if err != nil || res.StatusCode != 200 {
		t.Errorf("REST list: %v %v", res, err)
	}
}

func listTasks(t *testing.T, e *env, q string) []*cloudtaskspb.Task {
	var out []*cloudtaskspb.Task
	it := e.client.ListTasks(e.ctx, &cloudtaskspb.ListTasksRequest{Parent: q})
	for {
		task, err := it.Next()
		if err == iterator.Done {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, task)
	}
}

func strPtr(s string) *string { return &s }
func int64Ptr(n int64) *int64 { return &n }
func portOf(s *httptest.Server) string {
	return strconv.Itoa(s.Listener.Addr().(*net.TCPAddr).Port)
}
