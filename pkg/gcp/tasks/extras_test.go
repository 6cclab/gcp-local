package tasks

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/cloudtasks/apiv2/cloudtaskspb"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/api/idtoken"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/kms"
	"github.com/6cclab/stackyard/pkg/gcp/oidc"
)

// raw is the generated gRPC client, for methods the Go client wraps in
// long-running operation helpers.
func (e *env) raw() (cloudtaskspb.CloudTasksClient, longrunningpb.OperationsClient) {
	conn, err := grpc.NewClient(e.srv.Listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { conn.Close() })
	return cloudtaskspb.NewCloudTasksClient(conn), longrunningpb.NewOperationsClient(conn)
}

func TestDeletedQueueNameWaitsSevenDays(t *testing.T) {
	e := newEnv(t)
	name := e.queue("reports", nil)
	if err := e.client.DeleteQueue(e.ctx, &cloudtaskspb.DeleteQueueRequest{Name: name}); err != nil {
		t.Fatal(err)
	}
	create := func() error {
		_, err := e.client.CreateQueue(e.ctx, &cloudtaskspb.CreateQueueRequest{Parent: parent, Queue: &cloudtaskspb.Queue{Name: name}})
		return err
	}
	if err := create(); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "existed in the last 7 days") {
		t.Fatalf("the name was free at once: %v", err)
	}
	// Another name is free.
	e.queue("other", nil)
	e.advance(7*24*time.Hour - time.Second)
	if err := create(); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("free a second early: %v", err)
	}
	e.advance(time.Second)
	if err := create(); err != nil {
		t.Fatalf("still taken after seven days: %v", err)
	}
	// The wait survives a restart.
	if err := e.client.DeleteQueue(e.ctx, &cloudtaskspb.DeleteQueueRequest{Name: name}); err != nil {
		t.Fatal(err)
	}
	e.close()
	e.open()
	if err := create(); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("the wait was lost on restart: %v", err)
	}
}

func TestBatchCreateAndDelete(t *testing.T) {
	e := newEnv(t)
	q := e.queue("batch", nil)
	if _, err := e.client.PauseQueue(e.ctx, &cloudtaskspb.PauseQueueRequest{Name: q}); err != nil {
		t.Fatal(err)
	}
	tasks, ops := e.raw()
	mk := func(id string) *cloudtaskspb.CreateTaskRequest {
		return &cloudtaskspb.CreateTaskRequest{Parent: q, Task: &cloudtaskspb.Task{Name: q + "/tasks/" + id,
			MessageType: &cloudtaskspb.Task_HttpRequest{HttpRequest: &cloudtaskspb.HttpRequest{Url: e.target.URL + "/" + id}}}}
	}
	bad := &cloudtaskspb.CreateTaskRequest{Parent: q, Task: &cloudtaskspb.Task{}} // no http_request
	op, err := tasks.BatchCreateTasks(e.ctx, &cloudtaskspb.BatchCreateTasksRequest{Parent: q, Requests: []*cloudtaskspb.CreateTaskRequest{mk("a"), bad, mk("c")}})
	if err != nil {
		t.Fatal(err)
	}
	if !op.Done || !strings.HasPrefix(op.Name, parent+"/operations/") {
		t.Fatalf("operation: %v", op)
	}
	var meta cloudtaskspb.BatchCreateTasksMetadata
	var resp cloudtaskspb.BatchCreateTasksResponse
	if err := op.Metadata.UnmarshalTo(&meta); err != nil {
		t.Fatal(err)
	}
	if err := op.GetResponse().UnmarshalTo(&resp); err != nil {
		t.Fatal(err)
	}
	if meta.State != cloudtaskspb.BatchCreateTasksMetadata_PARTIALLY_SUCCEEDED || len(resp.Tasks) != 2 ||
		meta.FailedRequests[1].GetCode() != int32(codes.InvalidArgument) || len(meta.FailedRequests) != 1 {
		t.Fatalf("meta %v, response %v", &meta, &resp)
	}
	// The operation can be read back through the Operations API.
	got, err := ops.GetOperation(e.ctx, &longrunningpb.GetOperationRequest{Name: op.Name})
	if err != nil || !got.Done {
		t.Fatalf("get operation: %v %v", got, err)
	}
	// Creating the same names again fails per request, and every request failing fails the operation.
	op, err = tasks.BatchCreateTasks(e.ctx, &cloudtaskspb.BatchCreateTasksRequest{Parent: q, Requests: []*cloudtaskspb.CreateTaskRequest{mk("a")}})
	if err != nil || op.GetError().GetCode() != int32(codes.AlreadyExists) {
		t.Fatalf("all failed: %v %v", op, err)
	}
	// A request for another queue's parent fails on its own.
	op, _ = tasks.BatchCreateTasks(e.ctx, &cloudtaskspb.BatchCreateTasksRequest{Parent: q, Requests: []*cloudtaskspb.CreateTaskRequest{
		{Parent: parent + "/queues/elsewhere", Task: mk("x").Task}}})
	if op.GetError().GetCode() != int32(codes.InvalidArgument) {
		t.Fatalf("wrong parent: %v", op)
	}

	op, err = tasks.BatchDeleteTasks(e.ctx, &cloudtaskspb.BatchDeleteTasksRequest{Parent: q, Names: []string{q + "/tasks/a", q + "/tasks/missing", q + "/tasks/c"}})
	if err != nil {
		t.Fatal(err)
	}
	var dmeta cloudtaskspb.BatchDeleteTasksMetadata
	op.Metadata.UnmarshalTo(&dmeta)
	if dmeta.State != cloudtaskspb.BatchDeleteTasksMetadata_PARTIALLY_SUCCEEDED || dmeta.FailedRequests[1].GetCode() != int32(codes.NotFound) {
		t.Fatalf("delete meta: %v", &dmeta)
	}
	list, err := tasks.ListTasks(e.ctx, &cloudtaskspb.ListTasksRequest{Parent: q})
	if err != nil || len(list.Tasks) != 0 {
		t.Fatalf("tasks left: %v %v", list, err)
	}
	// Deleted names stay taken for an hour, as for single deletes.
	op, _ = tasks.BatchCreateTasks(e.ctx, &cloudtaskspb.BatchCreateTasksRequest{Parent: q, Requests: []*cloudtaskspb.CreateTaskRequest{mk("a")}})
	if op.GetError().GetCode() != int32(codes.AlreadyExists) {
		t.Fatalf("a deleted task's name was free: %v", op)
	}

	if _, err := tasks.BatchCreateTasks(e.ctx, &cloudtaskspb.BatchCreateTasksRequest{Parent: q}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("empty batch: %v", err)
	}
	if _, err := tasks.BatchDeleteTasks(e.ctx, &cloudtaskspb.BatchDeleteTasksRequest{Parent: parent + "/queues/nope", Names: []string{"x"}}); status.Code(err) != codes.NotFound {
		t.Errorf("batch delete in a missing queue: %v", err)
	}
}

type fakeKeys struct{ errs map[string]error }

func (f fakeKeys) CheckKey(name, _ string) (string, error) {
	return name + "/cryptoKeyVersions/1", f.errs[name]
}

func TestCmekConfig(t *testing.T) {
	e := newEnv(t)
	const key = "projects/my-project/locations/europe-west1/keyRings/ring/cryptoKeys/tasks"
	const missing = "projects/my-project/locations/europe-west1/keyRings/ring/cryptoKeys/gone"
	const off = "projects/my-project/locations/europe-west1/keyRings/ring/cryptoKeys/off"
	e.close()
	e.opts.Keys = fakeKeys{map[string]error{
		missing: fmt.Errorf("%w: %s", kms.ErrKeyNotFound, missing),
		off:     fmt.Errorf("%w: %s", kms.ErrKeyDisabled, off),
	}}
	e.open()
	tasks, _ := e.raw()
	name := parent + "/cmekConfig"
	got, err := tasks.GetCmekConfig(e.ctx, &cloudtaskspb.GetCmekConfigRequest{Name: name})
	if err != nil || got.KmsKey != "" || got.Name != name {
		t.Fatalf("default config: %v %v", got, err)
	}
	if got, err = tasks.UpdateCmekConfig(e.ctx, &cloudtaskspb.UpdateCmekConfigRequest{CmekConfig: &cloudtaskspb.CmekConfig{Name: name, KmsKey: key}}); err != nil || got.KmsKey != key {
		t.Fatalf("update: %v %v", got, err)
	}
	if got, _ = tasks.GetCmekConfig(e.ctx, &cloudtaskspb.GetCmekConfigRequest{Name: name}); got.KmsKey != key {
		t.Errorf("not stored: %v", got)
	}
	for k, want := range map[string]codes.Code{missing: codes.NotFound, off: codes.FailedPrecondition, "keys/nope": codes.InvalidArgument} {
		if _, err := tasks.UpdateCmekConfig(e.ctx, &cloudtaskspb.UpdateCmekConfigRequest{CmekConfig: &cloudtaskspb.CmekConfig{Name: name, KmsKey: k}}); status.Code(err) != want {
			t.Errorf("key %s: %v, want %v", k, err, want)
		}
	}
	if got, _ = tasks.GetCmekConfig(e.ctx, &cloudtaskspb.GetCmekConfigRequest{Name: name}); got.KmsKey != key {
		t.Errorf("a refused key replaced the stored one: %v", got)
	}
	if got, err = tasks.UpdateCmekConfig(e.ctx, &cloudtaskspb.UpdateCmekConfigRequest{CmekConfig: &cloudtaskspb.CmekConfig{Name: name}}); err != nil || got.KmsKey != "" {
		t.Errorf("turning CMEK off: %v %v", got, err)
	}
	if _, err := tasks.GetCmekConfig(e.ctx, &cloudtaskspb.GetCmekConfigRequest{Name: parent}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("bad name: %v", err)
	}
}

type logCollector struct {
	mu      sync.Mutex
	entries []*loggingpb.LogEntry
}

func (c *logCollector) Write(e ...*loggingpb.LogEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = append(c.entries, e...)
}

func (c *logCollector) all() []*loggingpb.LogEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*loggingpb.LogEntry(nil), c.entries...)
}

func TestTaskLogging(t *testing.T) {
	e := newEnv(t)
	logs := &logCollector{}
	roll := 0.5
	e.close()
	e.opts.Logs, e.opts.Sample = logs, func() float64 { return roll }
	e.open()

	always := e.queue("always", &cloudtaskspb.Queue{StackdriverLoggingConfig: &cloudtaskspb.StackdriverLoggingConfig{SamplingRatio: 1}})
	never := e.queue("never", nil)
	quarter := e.queue("quarter", &cloudtaskspb.Queue{StackdriverLoggingConfig: &cloudtaskspb.StackdriverLoggingConfig{SamplingRatio: 0.25}})
	threeQuarters := e.queue("three-quarters", &cloudtaskspb.Queue{StackdriverLoggingConfig: &cloudtaskspb.StackdriverLoggingConfig{SamplingRatio: 0.75}})

	e.respond(503, 200) // the first attempt fails, the retry works
	task := e.task(always, "t1", "/work", "{}")
	e.next()
	e.waitFor(task.Name, 1)
	e.advance(time.Hour)
	e.next()
	e.waitGone(task.Name)

	for _, q := range []string{never, quarter} {
		task := e.task(q, "", "/quiet", "{}")
		e.next()
		e.waitGone(task.Name)
	}
	task = e.task(threeQuarters, "", "/sampled", "{}")
	e.next()
	e.waitGone(task.Name)

	var kinds []string
	for _, en := range logs.all() {
		if en.LogName != "projects/my-project/logs/cloudtasks.googleapis.com%2Ftask_operations_log" || en.Resource.Type != "cloud_tasks_queue" {
			t.Errorf("entry: %v", en)
		}
		f := en.GetJsonPayload().Fields
		if f["@type"].GetStringValue() != "type.googleapis.com/google.cloud.tasks.logging.v1.TaskActivityLog" {
			t.Errorf("@type: %v", f["@type"])
		}
		for kind := range f {
			if strings.HasPrefix(kind, "attempt") {
				kinds = append(kinds, en.Resource.Labels["queue_id"]+":"+kind+":"+en.Severity.String()+":"+f["task"].GetStringValue()[strings.LastIndex(f["task"].GetStringValue(), "/")+1:])
			}
		}
	}
	// The queue at 1 logs both halves of both attempts; 0.75 logs the roll of 0.5; the others log nothing.
	want := []string{
		"always:attemptDispatchLog:INFO:t1", "always:attemptResponseLog:ERROR:t1",
		"always:attemptDispatchLog:INFO:t1", "always:attemptResponseLog:INFO:t1",
	}
	got := kinds[:min(len(kinds), 4)]
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("always queue's log:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	var rest []string
	for _, k := range kinds[len(got):] {
		rest = append(rest, strings.SplitN(k, ":", 3)[0]+":"+strings.SplitN(k, ":", 3)[1])
	}
	if strings.Join(rest, ",") != "three-quarters:attemptDispatchLog,three-quarters:attemptResponseLog" {
		t.Errorf("sampled entries: %v", rest)
	}

	// The failed attempt's response entry has the status and retry time.
	for _, en := range logs.all() {
		r := en.GetJsonPayload().Fields["attemptResponseLog"].GetStructValue()
		if r != nil && en.Severity.String() == "ERROR" {
			if r.Fields["retryTime"].GetStringValue() == "" || r.Fields["status"].GetStringValue() != "UNAVAILABLE" || r.Fields["dispatchCount"].GetNumberValue() != 1 {
				t.Errorf("response log: %v", r)
			}
		}
	}
}

// redirect sends the idtoken validator's fixed certs URL to gcp-local.
type redirect struct{ to *url.URL }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host = r.to.Scheme, r.to.Host
	return http.DefaultTransport.RoundTrip(req)
}

func TestOIDCTokenVerifiesAgainstGcpLocalKeys(t *testing.T) {
	e := newEnv(t)
	// Google's validator reads the wall clock, so this test's clock starts there.
	e.clock.mu.Lock()
	e.clock.t = time.Now()
	e.clock.mu.Unlock()
	signer, err := oidc.Open(t.TempDir(), e.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	e.close()
	e.opts.IDTokens = signer
	e.open()
	certs := httptest.NewServer(http.StripPrefix("/oauth2", signer.Handler(nil)))
	defer certs.Close()
	u, _ := url.Parse(certs.URL)
	validator, err := idtoken.NewValidator(context.Background(), option.WithHTTPClient(&http.Client{Transport: redirect{u}}))
	if err != nil {
		t.Fatal(err)
	}

	q := e.queue("oidc", nil)
	const email = "invoker@my-project.iam.gserviceaccount.com"
	task := &cloudtaskspb.Task{MessageType: &cloudtaskspb.Task_HttpRequest{HttpRequest: &cloudtaskspb.HttpRequest{
		Url:                 e.target.URL + "/secure",
		AuthorizationHeader: &cloudtaskspb.HttpRequest_OidcToken{OidcToken: &cloudtaskspb.OidcToken{ServiceAccountEmail: email, Audience: "https://app.example"}}}}}
	if _, err := e.client.CreateTask(e.ctx, &cloudtaskspb.CreateTaskRequest{Parent: q, Task: task}); err != nil {
		t.Fatal(err)
	}
	d := e.next()
	token := strings.TrimPrefix(d.header.Get("Authorization"), "Bearer ")
	if token == "" {
		t.Fatal("no token sent")
	}
	// The token the task carried passes Google's validator, pointed at gcp-local's keys.
	payload, err := validator.Validate(e.ctx, token, "https://app.example")
	if err != nil || payload.Issuer != oidc.Issuer {
		t.Fatalf("Google's validator refused the task's token: %v", err)
	}
	if _, err := validator.Validate(e.ctx, token, "https://other.example"); err == nil {
		t.Error("the wrong audience passed")
	}
	if c, err := signer.VerifyOIDC(token, "https://app.example"); err != nil || c.Email != email {
		t.Errorf("VerifyOIDC: %v %v", c, err)
	}
	// A token with a changed payload fails.
	parts := strings.Split(token, ".")
	tampered := parts[0] + "." + parts[1][:len(parts[1])-2] + "AA." + parts[2]
	if _, err := validator.Validate(e.ctx, tampered, "https://app.example"); err == nil {
		t.Error("a tampered token passed Google's validator")
	}
	if _, err := signer.VerifyOIDC(tampered, ""); err == nil {
		t.Error("a tampered token passed VerifyOIDC")
	}
}
