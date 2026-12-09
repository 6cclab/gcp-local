package agent

// The tools through the SDK's client over an in-memory transport, against
// fake gcp-local and aws-local console APIs found through run states in
// temporary homes. What the APIs answer is tested where they live
// (pkg/gcp/console, pkg/aws/console); this checks each tool asks the right
// cloud the right thing, and says so when a cloud isn't running. The
// binaries' tests run the server against real stacks.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/stackops"
	"github.com/6cclab/stackyard/pkg/local"
)

type fixture struct {
	t        *testing.T
	gcpHome  string
	awsHome  string
	requests []string // "METHOD path?query" the fakes saw, in order
	cs       *mcp.ClientSession
}

// newFixture serves the tools for two homes with nothing running. offline,
// when set, is gcp-local's on-the-files operation.
func newFixture(t *testing.T, offline func(context.Context, *gcplocal.Config, stackops.Request) (stackops.Result, error)) *fixture {
	f := &fixture{t: t, gcpHome: t.TempDir(), awsHome: t.TempDir()}
	t.Setenv(gcplocal.EnvHome, f.gcpHome)
	t.Setenv(awslocal.EnvHome, f.awsHome)
	t.Setenv("GCP_LOCAL_DEFAULT_PROJECT", "test-project")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	serverEnd, clientEnd := mcp.NewInMemoryTransports()
	srv := New(&GCP{ConfigPath: filepath.Join(f.gcpHome, "config.json"), Offline: offline}, &AWS{ConfigPath: filepath.Join(f.awsHome, "config.json")})
	go srv.Run(ctx, serverEnd)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, clientEnd, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	f.cs = cs
	return f
}

// serve starts a fake that answers health with this process's pid, and
// routes the rest to api by "METHOD path".
func (f *fixture) serve(health string, api map[string]any) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == health {
			json.NewEncoder(w).Encode(local.Health{Status: "ok", PID: os.Getpid()})
			return
		}
		f.requests = append(f.requests, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		v, ok := api[r.Method+" "+r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": 404, "message": "No console API at " + r.URL.Path + "."}})
			return
		}
		if fn, ok := v.(func(*http.Request) (int, any)); ok {
			code, body := fn(r)
			w.WriteHeader(code)
			json.NewEncoder(w).Encode(body)
			return
		}
		json.NewEncoder(w).Encode(v)
	}))
	f.t.Cleanup(srv.Close)
	return srv.URL
}

// runGCP makes a fake gcp-local the running one.
func (f *fixture) runGCP(api map[string]any) string {
	u := f.serve(gcplocal.HealthPath, api)
	if err := gcplocal.WriteRunState(local.RunState{PID: os.Getpid(), Services: []local.RunningService{{Name: "gateway", URL: u}, {Name: "logging", URL: u}, {Name: "storage", URL: u}}}); err != nil {
		f.t.Fatal(err)
	}
	return u
}

// runAWS makes a fake aws-local the running one.
func (f *fixture) runAWS(api map[string]any) string {
	u := f.serve(awslocal.HealthPath, api)
	if err := local.WriteRunState(awslocal.RunStatePath(), local.RunState{PID: os.Getpid(), Services: []local.RunningService{{Name: awslocal.EdgeService, URL: u}}}); err != nil {
		f.t.Fatal(err)
	}
	return u
}

func (f *fixture) call(name string, args map[string]any) (string, bool) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute) // a backstop
	defer cancel()
	res, err := f.cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		f.t.Fatalf("%s: %v", name, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String(), res.IsError
}

func (f *fixture) ok(name string, args map[string]any) string {
	f.t.Helper()
	out, isErr := f.call(name, args)
	if isErr {
		f.t.Fatalf("%s reported an error: %s", name, out)
	}
	return out
}

func (f *fixture) fails(name string, args map[string]any, want string) {
	f.t.Helper()
	out, isErr := f.call(name, args)
	if !isErr || !strings.Contains(out, want) {
		f.t.Errorf("%s(%v): isErr=%v %q, want an error with %q", name, args, isErr, out, want)
	}
}

func TestTools(t *testing.T) {
	f := newFixture(t, nil)
	listed, err := f.cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	want := "env list_scopes read_logs read_outbox reset resources snapshot_list snapshot_restore snapshot_save status"
	if got := strings.Join(names, " "); got != want {
		t.Errorf("tools = %s\nwant    %s", got, want)
	}
}

func TestNothingRunning(t *testing.T) {
	f := newFixture(t, nil)
	var status map[string]map[string]any
	json.Unmarshal([]byte(f.ok("status", nil)), &status)
	if status["gcp"]["running"] != false || status["gcp"]["start"] != "stackyard gcp start" || status["gcp"]["default_project"] != "test-project" {
		t.Errorf("gcp status: %v", status["gcp"])
	}
	if status["aws"]["running"] != false || status["aws"]["start"] != "stackyard aws start" || status["aws"]["default_account"] != "000000000000" || status["aws"]["default_region"] != "us-east-1" {
		t.Errorf("aws status: %v", status["aws"])
	}

	// Scopes come from the state directories, running or not.
	os.MkdirAll(filepath.Join(gcplocal.ProjectsDir(f.gcpHome), "other-project"), 0o755)
	os.MkdirAll(awslocal.AccountDir(f.awsHome, "111122223333"), 0o755)
	scopes := f.ok("list_scopes", nil)
	for _, w := range []string{`"other-project"`, `"test-project"`, `"111122223333"`, `"000000000000"`, `"default_region": "us-east-1"`} {
		if !strings.Contains(scopes, w) {
			t.Errorf("list_scopes has no %s:\n%s", w, scopes)
		}
	}

	f.fails("resources", map[string]any{"cloud": "gcp"}, "gcp-local isn't running. Start it with `stackyard gcp start`.")
	f.fails("resources", map[string]any{"cloud": "aws"}, "aws-local isn't running. Start it with `stackyard aws start`.")
	f.fails("read_logs", map[string]any{"cloud": "aws"}, "aws-local isn't running")
	f.fails("read_outbox", map[string]any{"cloud": "aws"}, "aws-local isn't running")
	f.fails("env", map[string]any{"cloud": "gcp"}, "gcp-local isn't running")

	// Cloud arguments.
	f.fails("resources", nil, `missing properties: ["cloud"]`) // the schema requires it
	f.fails("resources", map[string]any{"cloud": "azure"}, `"azure" isn't a cloud here. Use gcp or aws.`)
	f.fails("resources", map[string]any{"cloud": "aws", "account": "12"}, `"12" isn't a 12-digit account ID.`)
	f.fails("resources", map[string]any{"cloud": "aws", "region": "mars"}, `"mars" isn't a region name`)
	f.fails("resources", map[string]any{"cloud": "gcp", "project": "NOT A PROJECT"}, "")
	f.fails("reset", map[string]any{"cloud": "aws", "project": "p"}, "project is for gcp")
	f.fails("reset", map[string]any{"cloud": "gcp", "account": "000000000000"}, "account is for aws")
	f.fails("read_logs", map[string]any{"cloud": "gcp", "group": "/aws/lambda/x"}, "group is for aws log groups")
	f.fails("read_outbox", map[string]any{"cloud": "gcp"}, "name the alert policy")

	// Without gcp-local's own code (aws-local's server), gcp operations
	// need gcp-local running.
	f.fails("reset", map[string]any{"cloud": "gcp"}, "gcp-local isn't running. From aws-local, resets and snapshots go through a running gcp-local. Start it with `stackyard gcp start`, or run `stackyard gcp reset --project test-project` yourself.")
	f.fails("snapshot_save", map[string]any{"name": "base"}, "or run `stackyard gcp snapshot save base --project test-project` yourself.")
	if out := f.ok("snapshot_list", nil); !strings.Contains(out, `"snapshots": []`) {
		t.Errorf("snapshot_list: %s", out)
	}

	// aws-local resets while stopped, on the files.
	if out := f.ok("reset", map[string]any{"cloud": "aws", "account": "111122223333"}); out != "Deleted the state of account 111122223333." {
		t.Errorf("reset aws: %q", out)
	}
	if _, err := os.Stat(awslocal.AccountDir(f.awsHome, "111122223333")); !os.IsNotExist(err) {
		t.Errorf("the account's state is still there: %v", err)
	}
	if out := f.ok("reset", map[string]any{"cloud": "aws"}); !strings.HasPrefix(out, "Nothing to delete: account 000000000000 has no stored state") {
		t.Errorf("reset of an empty default account: %q", out)
	}
}

func TestGCPOperationsOffline(t *testing.T) {
	var got []stackops.Request
	f := newFixture(t, func(_ context.Context, cfg *gcplocal.Config, req stackops.Request) (stackops.Result, error) {
		got = append(got, req)
		return stackops.Result{Note: "done on the files"}, nil
	})
	if out := f.ok("reset", map[string]any{"cloud": "gcp"}); out != "done on the files" {
		t.Errorf("reset: %q", out)
	}
	if len(got) != 1 || got[0] != (stackops.Request{Kind: stackops.Reset, Project: "test-project"}) {
		t.Errorf("offline requests: %+v", got)
	}
}

func TestGCPRunning(t *testing.T) {
	f := newFixture(t, nil)
	gw := f.runGCP(map[string]any{
		"GET /_gcp-local/api/v1/services":                      []map[string]any{{"name": "storage", "url": "http://x", "status": "ok"}},
		"GET /_gcp-local/api/v1/projects/test-project/summary": map[string]any{"Buckets": map[string]any{"Items": []string{"agent-bucket"}}, "Topics": map[string]any{}},
		"POST /v2/entries:list":                                map[string]any{"entries": []map[string]any{{"textPayload": "the payment failed"}}},
		"GET /_gcp-local/api/v1/monitoring-outbox":             []map[string]any{{"id": 1, "channel": "email"}},
		"POST /_gcp-local/admin/ops":                           map[string]any{"id": 1, "state": "done", "note": "Project test-project has no stored state. Nothing to delete."},
	})
	var status map[string]any
	json.Unmarshal([]byte(f.ok("status", map[string]any{"cloud": "gcp"})), &status)
	if status["running"] != true || status["console"] != gw+"/_gcp-local/" {
		t.Errorf("status: %v", status)
	}
	if out := f.ok("resources", map[string]any{"cloud": "gcp", "section": "buckets"}); !strings.Contains(out, "agent-bucket") || strings.Contains(out, "Topics") {
		t.Errorf("resources with a section: %s", out)
	}
	f.fails("resources", map[string]any{"cloud": "gcp", "section": "nonsense"}, `no section "nonsense". Sections: Buckets, Topics.`)
	if out := f.ok("read_logs", map[string]any{"cloud": "gcp", "filter": "severity>=ERROR"}); !strings.Contains(out, "the payment failed") {
		t.Errorf("read_logs: %s", out)
	}
	if out := f.ok("read_outbox", map[string]any{"cloud": "gcp", "policy": "projects/test-project/alertPolicies/7"}); !strings.Contains(out, `"channel": "email"`) {
		t.Errorf("read_outbox: %s", out)
	}
	if out := f.ok("env", map[string]any{"cloud": "gcp"}); !strings.Contains(out, "export STORAGE_EMULATOR_HOST='"+gw+"'") || !strings.Contains(out, "export CLOUDSDK_CORE_PROJECT='test-project'") {
		t.Errorf("env:\n%s", out)
	}
	// A running gcp-local takes operations on its gateway, from either binary.
	if out := f.ok("reset", map[string]any{"cloud": "gcp"}); !strings.Contains(out, "Nothing to delete") {
		t.Errorf("reset through the gateway: %q", out)
	}
	wantSeen := []string{
		"GET /_gcp-local/api/v1/monitoring-outbox?policy=projects%2Ftest-project%2FalertPolicies%2F7",
		"POST /_gcp-local/admin/ops?",
	}
	for _, w := range wantSeen {
		if !slices.Contains(f.requests, w) {
			t.Errorf("the fake never saw %s; it saw %v", w, f.requests)
		}
	}
}

func TestAWSRunning(t *testing.T) {
	f := newFixture(t, nil)
	scope := "/_aws-local/api/v1/accounts/111122223333/regions/eu-west-1/"
	edge := f.runAWS(map[string]any{
		"GET /_aws-local/api/v1/services": []map[string]any{{"name": "sqs", "url": "http://x", "status": "ok"}},
		"GET " + scope + "summary":        map[string]any{"counts": map[string]int{"sqs": 2}, "errors": map[string]string{"lambda": "Docker isn't running."}},
		"GET " + scope + "logs":           map[string]any{"entries": []map[string]any{{"group": "/aws/lambda/worker", "message": "processed job 1044"}}, "groups": 1},
		"GET " + scope + "messages":       []map[string]any{{"Service": "cognito", "Kind": "sms", "Body": "Your code is 123456"}},
		"GET /_aws-local/api/v1/catalog": map[string]any{"services": []map[string]any{{"name": "sqs", "types": []map[string]any{
			{"key": "queues", "items": "QueueUrls", "methods": map[string]any{"list": map[string]any{"op": "ListQueues"}}},
			{"key": "messages", "parent": "queues", "items": "Messages", "methods": map[string]any{"list": map[string]any{"op": "ReceiveMessage"}}},
		}}, {"name": "s3"}}},
		"POST /_aws-local/api/v1/call/sqs/ListQueues": map[string]any{"QueueUrls": []string{"http://x/111122223333/orders"}},
	})
	in := func(extra map[string]any) map[string]any {
		m := map[string]any{"cloud": "aws", "account": "111122223333", "region": "eu-west-1"}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	var status map[string]any
	json.Unmarshal([]byte(f.ok("status", map[string]any{"cloud": "aws"})), &status)
	if status["running"] != true || status["endpoint"] != edge || status["console"] != edge+"/_aws-local/" {
		t.Errorf("status: %v", status)
	}
	if out := f.ok("resources", in(nil)); !strings.Contains(out, `"count": 2`) || !strings.Contains(out, `"error": "Docker isn't running."`) {
		t.Errorf("resources: %s", out)
	}
	// A service named lists its top-level resources through call; child
	// types (messages of a queue) aren't listed.
	if out := f.ok("resources", in(map[string]any{"section": "SQS"})); !strings.Contains(out, "111122223333/orders") || strings.Contains(out, "messages") {
		t.Errorf("resources of sqs: %s", out)
	}
	f.fails("resources", in(map[string]any{"section": "glue"}), `aws-local has no service "glue". Services: s3, sqs.`)
	if out := f.ok("read_logs", in(map[string]any{"group": "/aws/lambda/worker", "filter": "?job", "limit": 9000})); !strings.Contains(out, "processed job 1044") || !strings.Contains(out, `"groups_read": 1`) {
		t.Errorf("read_logs: %s", out)
	}
	if out := f.ok("read_outbox", in(map[string]any{"service": "cognito", "kind": "sms"})); !strings.Contains(out, "Your code is 123456") {
		t.Errorf("read_outbox: %s", out)
	}
	if out := f.ok("env", map[string]any{"cloud": "aws"}); !strings.Contains(out, "export AWS_ENDPOINT_URL='"+edge+"'") || !strings.Contains(out, "export AWS_REGION='us-east-1'") {
		t.Errorf("env:\n%s", out)
	}
	f.fails("reset", map[string]any{"cloud": "aws"}, fmt.Sprintf("aws-local is running (pid %d). Stop it with `stackyard aws stop`, then reset", os.Getpid()))

	wantSeen := []string{
		"POST /_aws-local/api/v1/call/sqs/ListQueues?account=111122223333&region=eu-west-1",
		"GET " + scope + "logs?filter=%3Fjob&group=%2Faws%2Flambda%2Fworker&limit=500",
		"GET " + scope + "messages?kind=sms&service=cognito",
	}
	for _, w := range wantSeen {
		if !slices.Contains(f.requests, w) {
			t.Errorf("the fake never saw %s; it saw %v", w, f.requests)
		}
	}
}

func TestHTTPHandler(t *testing.T) {
	newFixture(t, nil)
	srv := httptest.NewServer(HTTPHandler(New(&GCP{ConfigPath: filepath.Join(t.TempDir(), "config.json")}, &AWS{ConfigPath: filepath.Join(t.TempDir(), "config.json")})))
	defer srv.Close()
	ctx := context.Background()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if listed, err := cs.ListTools(ctx, nil); err != nil || len(listed.Tools) != 10 {
		t.Fatalf("tools over HTTP: %v %v", listed, err)
	}

	// A web page's request (a browser marks it cross-site) is refused, so a
	// site the user visits can't reset their state.
	req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"reset","arguments":{"cloud":"aws"}}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("a cross-site request got %d, want 403", res.StatusCode)
	}
}
