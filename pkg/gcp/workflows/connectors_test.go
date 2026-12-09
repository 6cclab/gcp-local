package workflows

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"cloud.google.com/go/workflows/executions/apiv1/executionspb"

	"github.com/6cclab/stackyard/pkg/gcp/pubsub"
	"github.com/6cclab/stackyard/pkg/gcp/secretmanager"
	"github.com/6cclab/stackyard/pkg/gcp/storage"
)

type seen struct{ method, uri, body, contentType string }

// recorder is a service that answers {} and records the requests it gets.
func recorder(t *testing.T, code int) (*httptest.Server, func() []seen) {
	var mu sync.Mutex
	var got []seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, seen{r.Method, r.URL.RequestURI(), string(b), r.Header.Get("Content-Type")})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if code >= 400 {
			io.WriteString(w, `{"error":{"code":404,"message":"nope"}}`)
			return
		}
		io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []seen { mu.Lock(); defer mu.Unlock(); return got }
}

func TestConnectorRequests(t *testing.T) {
	srv, requests := recorder(t, 200)
	c := &Connectors{Endpoints: map[string]string{"pubsub": srv.URL, "secretmanager": srv.URL, "storage": srv.URL, "firestore": srv.URL, "tasks": srv.URL, "workflows": srv.URL}}
	cases := []struct {
		name string
		args map[string]any
		want seen
	}{
		{"googleapis.pubsub.v1.projects.topics.publish",
			map[string]any{"topic": "projects/p/topics/t", "body": map[string]any{"messages": []any{map[string]any{"data": "aGk="}}}},
			seen{"POST", "/v1/projects/p/topics/t:publish", `{"messages":[{"data":"aGk="}]}`, "application/json"}},
		{"googleapis.secretmanager.v1.projects.secrets.versions.access",
			map[string]any{"name": "projects/p/secrets/s/versions/latest"},
			seen{"GET", "/v1/projects/p/secrets/s/versions/latest:access", "", ""}},
		{"googleapis.secretmanager.v1.projects.secrets.create",
			map[string]any{"parent": "projects/p", "secretId": "s", "body": map[string]any{}},
			seen{"POST", "/v1/projects/p/secrets?secretId=s", `{}`, "application/json"}},
		{"googleapis.storage.v1.objects.insert",
			map[string]any{"bucket": "b", "name": "dir/a.txt", "body": "hello"},
			seen{"POST", "/upload/storage/v1/b/b/o?name=dir%2Fa.txt&uploadType=media", "hello", "text/plain"}},
		{"googleapis.storage.v1.objects.get",
			map[string]any{"bucket": "b", "object": "dir/a.txt", "alt": "media"},
			seen{"GET", "/storage/v1/b/b/o/dir%2Fa.txt?alt=media", "", ""}},
		{"googleapis.firestore.v1.projects.databases.documents.createDocument",
			map[string]any{"parent": "projects/p/databases/(default)/documents", "collectionId": "orders", "documentId": "o1", "body": map[string]any{"fields": map[string]any{}}},
			seen{"POST", "/v1/projects/p/databases/(default)/documents/orders?documentId=o1", `{"fields":{}}`, "application/json"}},
		{"googleapis.cloudtasks.v2.projects.locations.queues.tasks.create",
			map[string]any{"parent": "projects/p/locations/l/queues/q", "body": map[string]any{"task": map[string]any{}}},
			seen{"POST", "/v2/projects/p/locations/l/queues/q/tasks", `{"task":{}}`, "application/json"}},
		{"googleapis.workflowexecutions.v1.projects.locations.workflows.executions.create",
			map[string]any{"parent": "projects/p/locations/l/workflows/w", "body": map[string]any{"argument": "{}"}},
			seen{"POST", "/v1/projects/p/locations/l/workflows/w/executions", `{"argument":"{}"}`, "application/json"}},
		{"googleapis.workflowexecutions.v1.projects.locations.workflows.executions.cancel",
			map[string]any{"name": "projects/p/locations/l/workflows/w/executions/e"},
			seen{"POST", "/v1/projects/p/locations/l/workflows/w/executions/e:cancel", "", ""}},
	}
	for _, tc := range cases {
		t.Run(strings.TrimPrefix(tc.name, "googleapis."), func(t *testing.T) {
			before := len(requests())
			res, err := c.Call(context.Background(), tc.name, tc.args)
			if err != nil {
				t.Fatal(err)
			}
			if m, _ := res.(map[string]any); m["ok"] != true {
				t.Errorf("result %v: the service's JSON answer is the connector's result", res)
			}
			got := requests()
			if len(got) != before+1 {
				t.Fatalf("%d requests, want one more than %d", len(got), before)
			}
			if last := got[len(got)-1]; last != tc.want {
				u1, _ := url.QueryUnescape(last.uri)
				t.Errorf("sent %+v (%s), want %+v", last, u1, tc.want)
			}
		})
	}
}

func TestConnectorErrors(t *testing.T) {
	notFound, _ := recorder(t, 404)
	c := &Connectors{Endpoints: map[string]string{"pubsub": notFound.URL}}
	ctx := context.Background()

	_, err := c.Call(ctx, "googleapis.pubsub.v1.projects.topics.get", map[string]any{"topic": "projects/p/topics/t"})
	we, _ := err.(*wfError)
	if we == nil || !we.hasTag("HttpError") || we.code() != 404 {
		t.Errorf("a 404: %v", err)
	}
	if m := we.val.(map[string]any); m["body"].(map[string]any)["error"] == nil {
		t.Errorf("the error keeps the service's body: %v", m)
	}

	_, err = c.Call(ctx, "googleapis.bigquery.v2.jobs.insert", nil)
	if we, _ := err.(*wfError); we == nil || !we.hasTag("NotImplementedError") || !strings.Contains(we.Error(), "isn't emulated by gcp-local") {
		t.Errorf("an unknown connector: %v", err)
	}
	_, err = c.Call(ctx, "googleapis.secretmanager.v1.projects.secrets.get", map[string]any{"name": "projects/p/secrets/s"})
	if we, _ := err.(*wfError); we == nil || !strings.Contains(we.Error(), "isn't running in gcp-local") {
		t.Errorf("a service that isn't running: %v", err)
	}
	_, err = c.Call(ctx, "googleapis.pubsub.v1.projects.topics.get", map[string]any{})
	if we, _ := err.(*wfError); we == nil || !we.hasTag("TypeError") || !strings.Contains(we.Error(), `needs the argument "topic"`) {
		t.Errorf("a missing argument: %v", err)
	}
}

// A workflow that uses Pub/Sub, Secret Manager and Cloud Storage as gcp-local
// serves them, and runs another workflow with the run connector.
func TestConnectorsAgainstGCPLocalServices(t *testing.T) {
	dir := t.TempDir()
	ps, err := pubsub.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()
	psH, err := ps.Handler()
	if err != nil {
		t.Fatal(err)
	}
	sm, err := secretmanager.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sm.Close()
	smH, err := sm.Handler()
	if err != nil {
		t.Fatal(err)
	}
	st, err := storage.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	psSrv, smSrv, stSrv := httptest.NewServer(psH), httptest.NewServer(smH), httptest.NewServer(st.Handler())
	defer psSrv.Close()
	defer smSrv.Close()
	defer stSrv.Close()

	e := newEnv(t, func(o *Options) {
		o.Endpoints = map[string]string{"pubsub": psSrv.URL, "secretmanager": smSrv.URL, "storage": stSrv.URL}
	})
	e.svc.conn.Endpoints["workflows"] = e.srv.URL

	e.deploy("orders", `
main:
  steps:
    - topic:
        call: googleapis.pubsub.v1.projects.topics.create
        args:
          name: projects/my-project/topics/orders
          body: {}
    - sub:
        call: googleapis.pubsub.v1.projects.subscriptions.create
        args:
          name: projects/my-project/subscriptions/orders-sub
          body: {topic: projects/my-project/topics/orders}
    - publish:
        call: googleapis.pubsub.v1.projects.topics.publish
        args:
          topic: projects/my-project/topics/orders
          body:
            messages:
              - data: ${base64.encode(text.encode("hello"))}
        result: published
    - pull:
        call: googleapis.pubsub.v1.projects.subscriptions.pull
        args:
          subscription: projects/my-project/subscriptions/orders-sub
          body: {maxMessages: 1}
        result: pulled
    - secret:
        call: googleapis.secretmanager.v1.projects.secrets.create
        args:
          parent: projects/my-project
          secretId: api-key
          body: {replication: {automatic: {}}}
    - version:
        call: googleapis.secretmanager.v1.projects.secrets.addVersion
        args:
          parent: projects/my-project/secrets/api-key
          body: {payload: {data: "${base64.encode(text.encode(\"s3cret\"))}"}}
    - access:
        call: googleapis.secretmanager.v1.projects.secrets.versions.access
        args:
          name: projects/my-project/secrets/api-key/versions/latest
        result: key
    - bucket:
        call: googleapis.storage.v1.buckets.insert
        args:
          project: my-project
          body: {name: orders-bucket}
    - upload:
        call: googleapis.storage.v1.objects.insert
        args:
          bucket: orders-bucket
          name: reports/today.txt
          body: report text
    - download:
        call: googleapis.storage.v1.objects.get
        args:
          bucket: orders-bucket
          object: reports/today.txt
          alt: media
        result: report
    - done:
        return:
          published: ${len(published.messageIds)}
          message: ${text.decode(base64.decode(pulled.receivedMessages[0].message.data))}
          secret: ${text.decode(base64.decode(key.payload.data))}
          report: ${report}
`)
	ex := e.start("")
	done := e.waitDone(ex.Name)
	if done.State != executionspb.Execution_SUCCEEDED {
		t.Fatalf("execution: %v", done)
	}
	want := `{"message":"hello","published":1,"report":"report text","secret":"s3cret"}`
	if done.Result != want {
		t.Errorf("result %s, want %s", done.Result, want)
	}

	// The run connector starts another workflow, waits for it on the clock,
	// and hands back the finished execution.
	e.deploy("child", "main:\n  params: [args]\n  steps:\n    - r:\n        return: ${args.n * 2}\n")
	e.deploy("parent", `
- run:
    call: googleapis.workflowexecutions.v1.projects.locations.workflows.executions.run
    args:
      parent: `+parent+`/workflows/child
      body: {argument: "{\"n\": 21}"}
    result: child
- out:
    return: ${child.result}`)
	pex, err := e.ex.CreateExecution(e.ctx, &executionspb.CreateExecutionRequest{Parent: parent + "/workflows/parent"})
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan *executionspb.Execution, 1)
	go func() { finished <- e.waitDone(pex.Name) }()
	// The run connector polls on the clock: advance it whenever it sleeps.
	got := e.clock.driveUntil(t, finished)
	if got.State != executionspb.Execution_SUCCEEDED || got.Result != `"42"` {
		t.Fatalf("parent: %v", got)
	}
}
