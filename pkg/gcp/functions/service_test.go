package functions

// These tests drive the service with the real Go client (REST, as Terraform
// uses it) against the real Storage, Pub/Sub and Secret Manager services, with
// a fake container runtime: "containers" are in-process HTTP servers that
// echo what they receive. The Docker runtime itself is tested by the
// Terraform acceptance test (cmd/stackyard/gcp) when STACKYARD_DOCKER_TESTS=1.

import (
	"bytes"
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

	functions "cloud.google.com/go/functions/apiv2"
	"cloud.google.com/go/functions/apiv2/functionspb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/containers/containerstest"
	"github.com/6cclab/stackyard/pkg/gcp/firestore"
	"github.com/6cclab/stackyard/pkg/gcp/pubsub"
	"github.com/6cclab/stackyard/pkg/gcp/secretmanager"
	"github.com/6cclab/stackyard/pkg/gcp/storage"
)

const parent = "projects/my-project/locations/europe-west1"

type env struct {
	t       *testing.T
	svc     *Service
	rt      *containerstest.Runtime
	srv     *httptest.Server
	storage *httptest.Server
	ps      *pubsub.Service
	secrets *secretmanager.Service
	client  *functions.FunctionClient
	fs      *fakeFirestore
	logs    *logCollector
}

// logCollector keeps the entries functions write, and signals each write.
type logCollector struct {
	mu      sync.Mutex
	entries []*loggingpb.LogEntry
	added   chan struct{}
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

// waitFor returns the first entry match accepts, waiting for it.
func (l *logCollector) waitFor(t *testing.T, match func(*loggingpb.LogEntry) bool) *loggingpb.LogEntry {
	t.Helper()
	backstop := time.After(30 * time.Second)
	for {
		l.mu.Lock()
		for _, e := range l.entries {
			if match(e) {
				l.mu.Unlock()
				return e
			}
		}
		l.mu.Unlock()
		select {
		case <-l.added:
		case <-backstop:
			t.Fatal("no entry like that was written")
		}
	}
}

// fakeFirestore records the triggers functions set up in Firestore.
type fakeFirestore struct {
	mu       sync.Mutex
	triggers map[string]firestore.Trigger // by project/ID
	sets     int
}

func (f *fakeFirestore) SetTrigger(project, id string, t firestore.Trigger) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.triggers[project+"/"+id] = t
	f.sets++
	return nil
}

func (f *fakeFirestore) RemoveTrigger(project, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.triggers, project+"/"+id)
	return nil
}

func newEnv(t *testing.T) *env {
	t.Helper()
	return newEnvWith(t, nil)
}

func newEnvWith(t *testing.T, configure func(string, *Options)) *env {
	t.Helper()
	dir := t.TempDir()
	clock := func() time.Time { return time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC) }
	st, err := storage.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	stSrv := httptest.NewServer(st.Handler())
	ps, err := pubsub.Open(dir, nil) // real clock: push delivery is part of the flow
	if err != nil {
		t.Fatal(err)
	}
	sm, err := secretmanager.Open(dir, clock)
	if err != nil {
		t.Fatal(err)
	}
	st.SetNotifier(ps, stSrv.URL)
	rt := containerstest.New()
	fs := &fakeFirestore{triggers: map[string]firestore.Trigger{}}
	srv := httptest.NewUnstartedServer(nil)
	logs := &logCollector{added: make(chan struct{}, 1)}
	opts := Options{
		Logs:    logs,
		BaseURL: "http://" + srv.Listener.Addr().String(), StorageURL: stSrv.URL,
		Runtime: rt, Storage: st, PubSub: ps, Secrets: sm, Firestore: fs,
		ContainerEnv: map[string]string{"STORAGE_EMULATOR_HOST": "host.docker.internal:9001"},
		Now:          clock, ColdStart: 30 * time.Second, // backstop
	}
	if configure != nil {
		configure(dir, &opts)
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
	client, err := functions.NewFunctionRESTClient(context.Background(), option.WithEndpoint(srv.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t, svc, rt, srv, stSrv, ps, sm, client, fs, logs}
	t.Cleanup(func() {
		client.Close()
		srv.Close()
		svc.Close()
		ps.Close()
		sm.Close()
		stSrv.Close()
		st.Close()
	})
	return e
}

// upload puts a source zip in Cloud Storage through an upload URL, as gcloud does.
func (e *env) upload(files map[string]string) *functionspb.StorageSource {
	e.t.Helper()
	res, err := e.client.GenerateUploadUrl(context.Background(), &functionspb.GenerateUploadUrlRequest{Parent: parent})
	if err != nil {
		e.t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPut, res.UploadUrl, bytes.NewReader(zipOf(e.t, files)))
	req.Header.Set("Content-Type", "application/zip")
	put, err := http.DefaultClient.Do(req)
	if err != nil || put.StatusCode != 200 {
		e.t.Fatalf("upload: %v %v", put, err)
	}
	put.Body.Close()
	return res.StorageSource
}

// wait waits for an operation to finish (WaitOperation blocks until it does).
func (e *env) wait(opName string) *longrunningpb.Operation {
	e.t.Helper()
	op, err := e.svc.WaitOperation(context.Background(), &longrunningpb.WaitOperationRequest{Name: opName, Timeout: durationpb.New(30 * time.Second)})
	if err != nil || !op.Done {
		e.t.Fatalf("operation %s didn't finish: %v %v", opName, op, err)
	}
	return op
}

func (e *env) deploy(id string, f *functionspb.Function) *functionspb.Function {
	e.t.Helper()
	op, err := e.client.CreateFunction(context.Background(), &functionspb.CreateFunctionRequest{Parent: parent, FunctionId: id, Function: f})
	if err != nil {
		e.t.Fatal(err)
	}
	if res := e.wait(op.Name()); res.GetError() != nil {
		e.t.Fatalf("deploy %s: %v", id, res.GetError())
	}
	got, err := op.Poll(context.Background()) // the client reads the finished operation over REST
	if err != nil || got == nil {
		e.t.Fatalf("poll: %v %v", got, err)
	}
	return got
}

func (e *env) call(method, path, body string) (int, containerstest.Echo) {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var out containerstest.Echo
	if json.Unmarshal(raw, &out) != nil {
		out.Body = string(raw) // an error from gcp-local, not the function's echo
	}
	return res.StatusCode, out
}

func httpFunction(src *functionspb.StorageSource) *functionspb.Function {
	return &functionspb.Function{
		BuildConfig: &functionspb.BuildConfig{Runtime: "nodejs22", EntryPoint: "hello",
			Source: &functionspb.Source{Source: &functionspb.Source_StorageSource{StorageSource: src}}},
		ServiceConfig: &functionspb.ServiceConfig{EnvironmentVariables: map[string]string{"GREETING": "hi"}},
	}
}

func TestDeployAndCall(t *testing.T) {
	e := newEnv(t)
	e.rt.Resets = 2 // the first two connections fail, as during a cold start
	src := e.upload(map[string]string{"index.js": "exports.hello = () => {}"})
	f := e.deploy("hello", httpFunction(src))
	if f.State != functionspb.Function_ACTIVE || f.Url != e.srv.URL+"/my-project/europe-west1/hello" ||
		f.BuildConfig.SourceProvenance.GetResolvedStorageSource().GetGeneration() == 0 {
		t.Fatalf("deployed: %v", f)
	}
	if b := e.rt.Builds[0]; b["GOOGLE_FUNCTION_TARGET"] != "hello" || b["GOOGLE_FUNCTION_SIGNATURE_TYPE"] != "http" || b["GOOGLE_RUNTIME"] != "nodejs22" {
		t.Errorf("build env: %v", b)
	}

	code, got := e.call("POST", "/my-project/europe-west1/hello/orders/7?verbose=1", "payload")
	if code != 200 || got.Path != "/orders/7" || got.Query != "verbose=1" || got.Body != "payload" || got.Method != "POST" {
		t.Fatalf("call: %d %+v", code, got)
	}
	if got.Env["GREETING"] != "hi" || got.Env["K_SERVICE"] != "hello" || got.Env["PORT"] != "8080" ||
		got.Env["FUNCTION_TARGET"] != "hello" || got.Env["STORAGE_EMULATOR_HOST"] != "host.docker.internal:9001" {
		t.Errorf("container env: %v", got.Env)
	}
	// The container stays up between calls.
	e.call("GET", "/my-project/europe-west1/hello", "")
	if len(e.rt.Started) != 1 {
		t.Errorf("containers started: %d", len(e.rt.Started))
	}
	sums, err := e.svc.Summaries("my-project")
	if err != nil || len(sums) != 1 || !sums[0].Running || sums[0].BuildLog == "" || sums[0].Function.State != functionspb.Function_ACTIVE {
		t.Errorf("summary: %+v %v", sums, err)
	}
	if e.svc.BuildLog(parent+"/functions/hello") != sums[0].BuildLog || e.svc.BuildLog("projects/../x") != "" {
		t.Error("BuildLog doesn't find the log, or accepts a bad name")
	}
	if code, _ := e.call("GET", "/my-project/europe-west1/missing", ""); code != 404 {
		t.Errorf("missing function: %d", code)
	}
}

// What a function prints, and each call, are logged as Cloud Run logs
// them for the service a function runs on.
func TestFunctionLogs(t *testing.T) {
	e := newEnv(t)
	e.deploy("hello", httpFunction(e.upload(map[string]string{"index.js": "v1"})))
	e.call("POST", "/my-project/europe-west1/hello/print", "handled order 42\n")
	printed := e.logs.waitFor(t, func(x *loggingpb.LogEntry) bool { return x.GetTextPayload() == "handled order 42" })
	r := printed.Resource
	if printed.LogName != "projects/my-project/logs/run.googleapis.com%2Fstdout" || r.Type != "cloud_run_revision" || r.Labels["service_name"] != "hello" ||
		r.Labels["revision_name"] != "hello-00001-lcl" || r.Labels["location"] != "europe-west1" {
		t.Errorf("output entry: %v", printed)
	}
	call := e.logs.waitFor(t, func(x *loggingpb.LogEntry) bool { return x.HttpRequest != nil })
	if call.LogName != "projects/my-project/logs/run.googleapis.com%2Frequests" || call.HttpRequest.Status != 200 || call.HttpRequest.RequestMethod != "POST" ||
		!strings.HasSuffix(call.HttpRequest.RequestUrl, "/my-project/europe-west1/hello/print") || call.Resource.Labels["service_name"] != "hello" {
		t.Errorf("request entry: %v", call)
	}
}

func TestUpdateRebuildsOnlyWhenNeeded(t *testing.T) {
	e := newEnv(t)
	src := e.upload(map[string]string{"index.js": "v1"})
	f := e.deploy("svc", httpFunction(src))
	e.call("GET", "/my-project/europe-west1/svc", "")

	// A new environment variable: no rebuild, but a new container.
	f.ServiceConfig.EnvironmentVariables = map[string]string{"GREETING": "hello"}
	op, err := e.client.UpdateFunction(context.Background(), &functionspb.UpdateFunctionRequest{
		Function: f, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"service_config.environment_variables"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.wait(op.Name())
	if len(e.rt.Builds) != 1 {
		t.Errorf("builds after an env change: %d", len(e.rt.Builds))
	}
	if _, got := e.call("GET", "/my-project/europe-west1/svc", ""); got.Env["GREETING"] != "hello" {
		t.Errorf("env after update: %v", got.Env)
	}

	// New source: rebuilt, and the new image serves.
	_, before := e.call("GET", "/my-project/europe-west1/svc", "")
	f.BuildConfig.Source = &functionspb.Source{Source: &functionspb.Source_StorageSource{StorageSource: e.upload(map[string]string{"index.js": "v2"})}}
	op, err = e.client.UpdateFunction(context.Background(), &functionspb.UpdateFunctionRequest{
		Function: f, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"build_config.source"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.wait(op.Name())
	_, after := e.call("GET", "/my-project/europe-west1/svc", "")
	if len(e.rt.Builds) != 2 || after.Image == before.Image {
		t.Errorf("after a source change: %d builds, image %q → %q", len(e.rt.Builds), before.Image, after.Image)
	}
}

func TestFailedBuild(t *testing.T) {
	e := newEnv(t)
	e.rt.FailBuild = true
	src := e.upload(map[string]string{"index.js": "broken"})
	op, err := e.client.CreateFunction(context.Background(), &functionspb.CreateFunctionRequest{Parent: parent, FunctionId: "broken", Function: httpFunction(src)})
	if err != nil {
		t.Fatal(err)
	}
	res := e.wait(op.Name())
	if res.GetError() == nil || !strings.Contains(res.GetError().Message, "Build failed") || !strings.Contains(res.GetError().Message, "build.log") {
		t.Fatalf("operation: %v", res)
	}
	f, _ := e.client.GetFunction(context.Background(), &functionspb.GetFunctionRequest{Name: parent + "/functions/broken"})
	if f.State != functionspb.Function_FAILED || len(f.StateMessages) == 0 {
		t.Errorf("function: %v", f)
	}
	if code, _ := e.call("GET", "/my-project/europe-west1/broken", ""); code != 503 {
		t.Errorf("call to a failed function: %d", code)
	}
}

func TestPubSubTrigger(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	if _, err := e.ps.CreateTopic(ctx, &pubsubpb.Topic{Name: "projects/my-project/topics/orders"}); err != nil {
		t.Fatal(err)
	}
	f := httpFunction(e.upload(map[string]string{"index.js": "x"}))
	f.EventTrigger = &functionspb.EventTrigger{EventType: pubsubEvent, PubsubTopic: "projects/my-project/topics/orders"}
	got := e.deploy("on-order", f)
	if got.EventTrigger.Trigger == "" || got.EventTrigger.TriggerRegion != "europe-west1" {
		t.Errorf("trigger: %v", got.EventTrigger)
	}
	if b := e.rt.Builds[0]; b["GOOGLE_FUNCTION_SIGNATURE_TYPE"] != "cloudevent" {
		t.Errorf("signature type: %v", b)
	}

	res, err := e.ps.Publish(ctx, &pubsubpb.PublishRequest{Topic: "projects/my-project/topics/orders", Messages: []*pubsubpb.PubsubMessage{{Data: []byte("order-1")}}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-e.rt.Events:
		if ev.Headers["Ce-Type"] != pubsubEvent || ev.Headers["Ce-Id"] != res.MessageIds[0] ||
			ev.Headers["Ce-Source"] != "//pubsub.googleapis.com/projects/my-project/topics/orders" ||
			!strings.Contains(ev.Body, `"data":"b3JkZXItMQ=="`) {
			t.Errorf("event: %+v", ev)
		}
	case <-time.After(30 * time.Second): // backstop
		t.Fatal("the event never reached the function")
	}

	// Deleting the function removes its subscription.
	op, err := e.client.DeleteFunction(ctx, &functionspb.DeleteFunctionRequest{Name: parent + "/functions/on-order"})
	if err != nil {
		t.Fatal(err)
	}
	e.wait(op.Name())
	subs, _ := e.ps.ListTopicSubscriptions(ctx, &pubsubpb.ListTopicSubscriptionsRequest{Topic: "projects/my-project/topics/orders"})
	if len(subs.Subscriptions) != 0 {
		t.Errorf("subscriptions left: %v", subs.Subscriptions)
	}
}

func TestSecretEnvironmentVariables(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	sec, err := e.secrets.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: "projects/my-project", SecretId: "api-key",
		Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}}}}})
	if err != nil {
		t.Fatal(err)
	}
	e.secrets.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: sec.Name, Payload: &secretmanagerpb.SecretPayload{Data: []byte("s3cret")}})
	f := httpFunction(e.upload(map[string]string{"index.js": "x"}))
	f.ServiceConfig.SecretEnvironmentVariables = []*functionspb.SecretEnvVar{{Key: "API_KEY", Secret: "api-key", Version: "latest"}}
	e.deploy("uses-secret", f)
	if _, got := e.call("GET", "/my-project/europe-west1/uses-secret", ""); got.Env["API_KEY"] != "s3cret" {
		t.Errorf("secret env: %v", got.Env)
	}
}

func TestDeleteAndRecreate(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	src := e.upload(map[string]string{"index.js": "x"})
	e.deploy("temp", httpFunction(src))
	if _, err := e.client.CreateFunction(ctx, &functionspb.CreateFunctionRequest{Parent: parent, FunctionId: "temp", Function: httpFunction(src)}); err == nil {
		t.Error("a duplicate function was accepted")
	}
	list := e.client.ListFunctions(ctx, &functionspb.ListFunctionsRequest{Parent: parent})
	if f, err := list.Next(); err != nil || f.Name != parent+"/functions/temp" {
		t.Errorf("list: %v %v", f, err)
	}
	op, err := e.client.DeleteFunction(ctx, &functionspb.DeleteFunctionRequest{Name: parent + "/functions/temp"})
	if err != nil {
		t.Fatal(err)
	}
	e.wait(op.Name())
	if _, err := e.client.GetFunction(ctx, &functionspb.GetFunctionRequest{Name: parent + "/functions/temp"}); err == nil {
		t.Error("function still there after delete")
	}
	if code, _ := e.call("GET", "/my-project/europe-west1/temp", ""); code != 404 {
		t.Errorf("call after delete: %d", code)
	}
	e.deploy("temp", httpFunction(src))
}

// Once a container has answered, a dropped connection means the function
// failed: the call isn't retried, which could run it twice.
func TestNoRetryAfterContainerAnswered(t *testing.T) {
	e := newEnv(t)
	e.deploy("crashy", httpFunction(e.upload(map[string]string{"index.js": "x"})))
	if code, _ := e.call("GET", "/my-project/europe-west1/crashy", ""); code != 200 {
		t.Fatalf("first call: %d", code)
	}
	if code, _ := e.call("POST", "/my-project/europe-west1/crashy/hang-up", "x"); code != http.StatusBadGateway {
		t.Errorf("call to a crashing function: %d", code)
	}
	e.rt.Mu.Lock()
	defer e.rt.Mu.Unlock()
	if n := e.rt.Requests["/hang-up"]; n != 1 {
		t.Errorf("the crashing request ran %d times", n)
	}
}

// A failed event goes back to Pub/Sub for redelivery only with
// RETRY_POLICY_RETRY; otherwise it's acknowledged.
func TestEventRetryPolicy(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.ps.CreateTopic(ctx, &pubsubpb.Topic{Name: "projects/my-project/topics/jobs"})
	f := httpFunction(e.upload(map[string]string{"index.js": "x"}))
	f.EventTrigger = &functionspb.EventTrigger{EventType: pubsubEvent, PubsubTopic: "projects/my-project/topics/jobs"}
	f = e.deploy("worker", f)

	deliver := func() int {
		body := `{"message":{"data":"eA==","messageId":"fail","publishTime":"2026-12-03T12:00:00Z"},"subscription":"projects/my-project/subscriptions/s"}`
		res, err := http.Post(e.srv.URL+eventPath+parent+"/functions/worker", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if got := res.Header.Get(FunctionStatusHeader); got != "500" {
			t.Errorf("%s: %q, want the function's 500", FunctionStatusHeader, got)
		}
		return res.StatusCode
	}
	if code := deliver(); code != http.StatusNoContent {
		t.Errorf("failed event without a retry policy: %d, want 204", code)
	}
	f.EventTrigger.RetryPolicy = functionspb.EventTrigger_RETRY_POLICY_RETRY
	op, err := e.client.UpdateFunction(ctx, &functionspb.UpdateFunctionRequest{Function: f, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"event_trigger.retry_policy"}}})
	if err != nil {
		t.Fatal(err)
	}
	e.wait(op.Name())
	if code := deliver(); code != http.StatusInternalServerError {
		t.Errorf("failed event with RETRY_POLICY_RETRY: %d, want 500", code)
	}
}

// An update that keeps the topic keeps the subscription, and so the messages
// waiting in it; a new topic moves the function to a new subscription.
func TestTriggerSurvivesUpdates(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	for _, topic := range []string{"topic-a", "topic-b"} {
		if _, err := e.ps.CreateTopic(ctx, &pubsubpb.Topic{Name: "projects/my-project/topics/" + topic}); err != nil {
			t.Fatal(err)
		}
	}
	subsOf := func(topic string) []string {
		res, err := e.ps.ListTopicSubscriptions(ctx, &pubsubpb.ListTopicSubscriptionsRequest{Topic: "projects/my-project/topics/" + topic})
		if err != nil {
			t.Fatal(err)
		}
		return res.Subscriptions
	}
	update := func(f *functionspb.Function, paths ...string) *functionspb.Function {
		op, err := e.client.UpdateFunction(ctx, &functionspb.UpdateFunctionRequest{Function: f, UpdateMask: &fieldmaskpb.FieldMask{Paths: paths}})
		if err != nil {
			t.Fatal(err)
		}
		e.wait(op.Name())
		got, _ := e.client.GetFunction(ctx, &functionspb.GetFunctionRequest{Name: f.Name})
		return got
	}

	f := httpFunction(e.upload(map[string]string{"index.js": "x"}))
	f.EventTrigger = &functionspb.EventTrigger{EventType: pubsubEvent, PubsubTopic: "projects/my-project/topics/topic-a"}
	f = e.deploy("listener", f)
	before := subsOf("topic-a")

	f.ServiceConfig.EnvironmentVariables = map[string]string{"X": "1"}
	f = update(f, "service_config.environment_variables")
	if after := subsOf("topic-a"); len(after) != 1 || after[0] != before[0] {
		t.Errorf("an env change replaced the subscription: %v → %v", before, after)
	}

	f.EventTrigger.PubsubTopic = "projects/my-project/topics/topic-b"
	update(f, "event_trigger.pubsub_topic")
	if len(subsOf("topic-a")) != 0 || len(subsOf("topic-b")) != 1 {
		t.Errorf("after moving topics: a %v, b %v", subsOf("topic-a"), subsOf("topic-b"))
	}
}

// A Cloud Storage trigger watches its bucket through a notification on an
// Eventarc topic; each change arrives as a storage CloudEvent with the object
// as data. Deleting the function removes all three.
func TestStorageTrigger(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	st := e.svc.opts.Storage
	if err := st.EnsureBucket("my-project", "my-project-photos", "EU"); err != nil {
		t.Fatal(err)
	}
	f := httpFunction(e.upload(map[string]string{"index.js": "x"}))
	f.EventTrigger = &functionspb.EventTrigger{EventType: "google.cloud.storage.object.v1.finalized",
		EventFilters: []*functionspb.EventFilter{{Attribute: "bucket", Value: "my-project-photos"}}}
	got := e.deploy("on-photo", f)
	topic := got.EventTrigger.PubsubTopic
	if !strings.HasPrefix(topic, "projects/my-project/topics/eventarc-europe-west1-on-photo-") || got.EventTrigger.Trigger == "" {
		t.Fatalf("trigger: %v", got.EventTrigger)
	}
	if b := e.rt.Builds[0]; b["GOOGLE_FUNCTION_SIGNATURE_TYPE"] != "cloudevent" {
		t.Errorf("signature type: %v", b)
	}

	res, err := http.Post(e.storage.URL+"/upload/storage/v1/b/my-project-photos/o?uploadType=media&name=cats/tom.jpg", "image/jpeg", strings.NewReader("meow"))
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("upload: %v %v", res, err)
	}
	res.Body.Close()
	select {
	case ev := <-e.rt.Events:
		if ev.Headers["Ce-Type"] != "google.cloud.storage.object.v1.finalized" || ev.Headers["Ce-Subject"] != "objects/cats/tom.jpg" ||
			ev.Headers["Ce-Source"] != "//storage.googleapis.com/projects/_/buckets/my-project-photos" ||
			!strings.Contains(ev.Body, `"name":"cats/tom.jpg"`) || !strings.Contains(ev.Body, `"size":"4"`) {
			t.Errorf("event: %+v", ev)
		}
	case <-time.After(30 * time.Second): // backstop
		t.Fatal("the storage event never reached the function")
	}

	op, err := e.client.DeleteFunction(ctx, &functionspb.DeleteFunctionRequest{Name: parent + "/functions/on-photo"})
	if err != nil {
		t.Fatal(err)
	}
	e.wait(op.Name())
	s := e.svc.opts.Storage.(*storage.Service)
	if list, _ := s.ListNotifications("my-project-photos"); len(list) != 0 {
		t.Errorf("notifications left: %v", list)
	}
	if _, err := e.ps.GetTopic(ctx, &pubsubpb.GetTopicRequest{Topic: topic}); err == nil {
		t.Errorf("the Eventarc topic %s is still there", topic)
	}
}

// A Firestore trigger is registered with Firestore; the emulator's events
// reach the function as Eventarc delivers them.
func TestFirestoreTrigger(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	f := httpFunction(e.upload(map[string]string{"index.js": "x"}))
	f.EventTrigger = &functionspb.EventTrigger{EventType: "google.cloud.firestore.document.v1.written", EventFilters: []*functionspb.EventFilter{
		{Attribute: "database", Value: "(default)"},
		{Attribute: "document", Value: "users/{userId}", Operator: "match-path-pattern"},
	}}
	got := e.deploy("on-user", f)
	e.fs.mu.Lock()
	var id string
	for k, tr := range e.fs.triggers {
		id = strings.TrimPrefix(k, "my-project/")
		if !strings.HasPrefix(id, "europe-west1-on-user-") || tr.Document != "users/{userId}" || !tr.Pattern || tr.Database != "(default)" {
			t.Errorf("registered %s: %+v", k, tr)
		}
	}
	e.fs.mu.Unlock()
	if id == "" || got.EventTrigger.Trigger == "" {
		t.Fatalf("no trigger: %v", got.EventTrigger)
	}

	// Firestore posts the event to the trigger's target, fixed as Eventarc
	// sends it.
	e.fs.mu.Lock()
	target := e.fs.triggers["my-project/"+id].Target
	retries := e.fs.triggers["my-project/"+id].Retry
	e.fs.mu.Unlock()
	if want := e.srv.URL + "/functions/projects/my-project/triggers/" + id; target != want || retries {
		t.Errorf("trigger target %q (want %q), retry %v (want false)", target, want, retries)
	}
	data := []byte("\x0a\x05alice")
	post := func(id string) int {
		req, _ := http.NewRequest("POST", e.srv.URL+"/functions/projects/my-project/triggers/"+id, strings.NewReader(string(data)))
		req.Header.Set("Content-Type", "application/protobuf")
		req.Header.Set("ce-type", "google.cloud.firestore.document.v1.written")
		req.Header.Set("ce-source", "//firestore.googleapis.com/projects/my-project/databases/(default)")
		req.Header.Set("ce-subject", "documents/users/alice")
		req.Header.Set("ce-document", "users/alice")
		req.Header.Set("ce-location", "us-central1")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if code := post(id); code != 204 {
		t.Fatalf("event: %d", code)
	}
	select {
	case ev := <-e.rt.Events:
		if ev.Body != string(data) || ev.Headers["Ce-Source"] != "//firestore.googleapis.com/projects/my-project/databases/(default)" ||
			ev.Headers["Ce-Document"] != "users/alice" || ev.Headers["Ce-Location"] != "europe-west1" || ev.Headers["Content-Type"] != "application/protobuf" {
			t.Errorf("event: %+v", ev)
		}
	case <-time.After(30 * time.Second): // backstop
		t.Fatal("the Firestore event never reached the function")
	}

	// An update that keeps the filters and the retry policy keeps the trigger.
	got.Labels = map[string]string{"team": "web"}
	op, err := e.client.UpdateFunction(ctx, &functionspb.UpdateFunctionRequest{Function: got})
	if err != nil {
		t.Fatal(err)
	}
	e.wait(op.Name())
	e.fs.mu.Lock()
	if e.fs.sets != 1 || len(e.fs.triggers) != 1 {
		t.Errorf("after a label change: %d registrations, %v", e.fs.sets, e.fs.triggers)
	}
	e.fs.mu.Unlock()

	// A retry policy replaces it with one that retries: Firestore does the
	// retrying, so its trigger has to know.
	got.EventTrigger.RetryPolicy = functionspb.EventTrigger_RETRY_POLICY_RETRY
	op, err = e.client.UpdateFunction(ctx, &functionspb.UpdateFunctionRequest{Function: got})
	if err != nil {
		t.Fatal(err)
	}
	e.wait(op.Name())
	e.fs.mu.Lock()
	if len(e.fs.triggers) != 1 {
		t.Errorf("after a retry policy change: %v", e.fs.triggers)
	}
	for k, tr := range e.fs.triggers {
		if !tr.Retry {
			t.Errorf("trigger %s doesn't retry: %+v", k, tr)
		}
	}
	e.fs.mu.Unlock()

	del, err := e.client.DeleteFunction(ctx, &functionspb.DeleteFunctionRequest{Name: parent + "/functions/on-user"})
	if err != nil {
		t.Fatal(err)
	}
	e.wait(del.Name())
	e.fs.mu.Lock()
	if len(e.fs.triggers) != 0 {
		t.Errorf("triggers left: %v", e.fs.triggers)
	}
	e.fs.mu.Unlock()
	// The emulator keeps posting to a removed trigger until it restarts.
	if code := post(id); code != 204 {
		t.Errorf("event for a removed trigger: %d", code)
	}
	select {
	case ev := <-e.rt.Events:
		t.Errorf("a removed trigger delivered: %+v", ev)
	default:
	}
}

// Rows written before trigger state hold a Pub/Sub trigger's subscription.
func TestDecodeLegacyTrigger(t *testing.T) {
	f := &functionspb.Function{EventTrigger: &functionspb.EventTrigger{EventType: pubsubEvent, PubsubTopic: "projects/p/topics/t"}}
	got := decodeTrigger("projects/p/subscriptions/s", f)
	if got.Subscription != "projects/p/subscriptions/s" || got.Source != "pubsub:projects/p/topics/t" || got.OwnedTopic {
		t.Errorf("%+v", got)
	}
	if round := decodeTrigger(encodeTrigger(got), f); round != got {
		t.Errorf("round trip: %+v", round)
	}
}
