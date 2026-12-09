package console_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	awsconsole "github.com/6cclab/stackyard/pkg/aws/console"
	"github.com/6cclab/stackyard/pkg/aws/iac"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"github.com/6cclab/stackyard/pkg/console"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
	"github.com/6cclab/stackyard/pkg/local"
)

// open starts the whole stack on a stepped clock and a fake container
// runtime, with the console on top, as stackyard aws start wires it.
func open(t *testing.T) (*awsconsole.Console, http.Handler, *stack.Stack) {
	t.Helper()
	clock := awstest.NewClock()
	cfg := &awslocal.Config{Listen: "127.0.0.1", StateDir: t.TempDir(), DefaultRegion: awslocal.DefaultRegion}
	st, err := stack.Open(cfg, stack.Options{Now: clock.Now, Runtime: containerstest.New()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	c := &awsconsole.Console{
		Tables: st.Tables, Services: stack.Services(), URL: func() string { return "http://127.0.0.1:4566" },
		StateDir: cfg.StateDir, Home: t.TempDir(), DefaultRegion: cfg.DefaultRegion,
		UI: fstest.MapFS{"index.html": {Data: []byte("<div id=root>")}},
	}
	return c, c.Handler(), st
}

const api = "/_aws-local/api/v1/"

func do(t *testing.T, h http.Handler, method, path, body string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	b, _ := io.ReadAll(rec.Body)
	return rec.Code, string(b)
}

func call(t *testing.T, h http.Handler, query, service, op, body string) (int, map[string]any) {
	t.Helper()
	code, out := do(t, h, "POST", api+"call/"+service+"/"+op+query, body)
	var v map[string]any
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("%s %s: %d %q", service, op, code, out)
	}
	return code, v
}

// catalog.json lists operations by hand-written type; every one has to be
// something aws-local serves, or the console would show a type it can't read.
func TestCatalogListsAreServed(t *testing.T) {
	_, _, st := open(t)
	var cat struct {
		Services []struct {
			Name  string `json:"name"`
			Types []struct {
				Key     string `json:"key"`
				Parent  string `json:"parent"`
				Items   string `json:"items"`
				ID      string `json:"id"`
				Methods map[string]struct {
					Op string `json:"op"`
				} `json:"methods"`
			} `json:"types"`
		} `json:"services"`
		Schemas map[string]map[string]json.RawMessage `json:"schemas"`
	}
	data, err := os.ReadFile("catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &cat); err != nil {
		t.Fatal(err)
	}
	// Every service the console should list is in the catalog.
	var names []string
	for _, svc := range cat.Services {
		names = append(names, svc.Name)
	}
	for _, want := range []string{"s3", "sqs", "sns", "secretsmanager", "ssm", "kms", "dynamodb", "iam", "cloudwatch", "logs", "events", "firehose", "kinesis", "lambda", "ecr"} {
		if !slices.Contains(names, want) {
			t.Errorf("the catalog has no %s", want)
		}
	}
	for _, svc := range cat.Services {
		table := st.Tables[svc.Name]
		if table == nil {
			t.Errorf("%s is in the catalog but the stack has no table for it", svc.Name)
			continue
		}
		if len(svc.Types) == 0 {
			t.Errorf("%s has no types", svc.Name)
		}
		for _, ty := range svc.Types {
			if _, ok := ty.Methods["list"]; !ok || ty.Items == "" || ty.ID == "" {
				t.Errorf("%s %s needs a list, its items and an id", svc.Name, ty.Key)
			}
			for kind, m := range ty.Methods {
				if _, ok := table.Op(m.Op); !ok {
					t.Errorf("%s %s: %s %s isn't served", svc.Name, ty.Key, kind, m.Op)
				}
			}
		}
	}
}

func TestCall(t *testing.T) {
	_, h, _ := open(t)

	code, out := call(t, h, "", "sqs", "CreateQueue", `{"QueueName":"jobs"}`)
	if code != 200 || !strings.HasSuffix(out["QueueUrl"].(string), "/000000000000/jobs") {
		t.Fatalf("create: %d %v", code, out)
	}
	if _, out := call(t, h, "", "sqs", "ListQueues", `{}`); len(out["QueueUrls"].([]any)) != 1 {
		t.Errorf("list: %v", out)
	}

	// The scope is the account and region: another account has its own queues.
	if _, out := call(t, h, "?account=111122223333&region=eu-west-1", "sqs", "ListQueues", `{}`); out["QueueUrls"] != nil && len(out["QueueUrls"].([]any)) != 0 {
		t.Errorf("another account sees %v", out)
	}
	if code, _ := call(t, h, "?account=111122223333", "sqs", "CreateQueue", `{"QueueName":"other"}`); code != 200 {
		t.Errorf("create in another account: %d", code)
	}
	if _, out := call(t, h, "", "sqs", "ListQueues", `{}`); len(out["QueueUrls"].([]any)) != 1 {
		t.Errorf("the default account sees %v", out)
	}

	// An AWS error comes back with its status, its message and its code.
	code, out = call(t, h, "", "sqs", "GetQueueAttributes", `{"QueueUrl":"http://127.0.0.1:4566/000000000000/nope"}`)
	e := out["error"].(map[string]any)
	if code != http.StatusBadRequest && code != http.StatusNotFound || e["message"] == "" || e["status"] == "" {
		t.Errorf("a missing queue: %d %v", code, out)
	}
	// An input the operation can't read is the caller's mistake.
	if code, out := call(t, h, "", "sqs", "CreateQueue", `{"QueueName":5}`); code != http.StatusBadRequest {
		t.Errorf("a bad input: %d %v", code, out)
	}
	if code, _ := call(t, h, "", "sqs", "Nope", `{}`); code != http.StatusBadRequest {
		t.Errorf("an unknown operation: %d", code)
	}
	if code, _ := call(t, h, "", "nosuch", "ListThings", `{}`); code != http.StatusNotFound {
		t.Errorf("an unknown service: %d", code)
	}
	if code, _ := call(t, h, "?account=12", "sqs", "ListQueues", `{}`); code != http.StatusBadRequest {
		t.Errorf("a bad account: %d", code)
	}
	if code, _ := call(t, h, "?region=moon", "sqs", "ListQueues", `{}`); code != http.StatusBadRequest {
		t.Errorf("a bad region: %d", code)
	}
	if code, _ := do(t, h, "GET", api+"call/sqs/ListQueues", ""); code != http.StatusMethodNotAllowed {
		t.Errorf("calls are POSTs: %d", code)
	}
}

// S3's table takes bodies as base64, as the console sends them.
func TestCallS3Object(t *testing.T) {
	_, h, _ := open(t)
	call(t, h, "", "s3", "CreateBucket", `{"Bucket":"docs"}`)
	if code, out := call(t, h, "", "s3", "PutObject", `{"Bucket":"docs","Key":"a/b.txt","Body":"aGVsbG8=","ContentType":"text/plain"}`); code != 200 || out["ETag"] == nil {
		t.Fatalf("put: %d %v", code, out)
	}
	code, out := call(t, h, "", "s3", "GetObject", `{"Bucket":"docs","Key":"a/b.txt"}`)
	if code != 200 || out["Body"] != "aGVsbG8=" || out["ContentType"] != "text/plain" {
		t.Errorf("get: %d %v", code, out)
	}
	if _, out := call(t, h, "", "s3", "ListObjectsV2", `{"Bucket":"docs"}`); len(out["Contents"].([]any)) != 1 {
		t.Errorf("list: %v", out)
	}
	if code, _ := call(t, h, "", "s3", "GetObject", `{"Bucket":"docs","Key":"missing"}`); code != http.StatusNotFound {
		t.Errorf("a missing key: %d", code)
	}
}

func TestSummaryAndAccounts(t *testing.T) {
	c, h, _ := open(t)
	call(t, h, "", "sqs", "CreateQueue", `{"QueueName":"a"}`)
	call(t, h, "", "sqs", "CreateQueue", `{"QueueName":"b"}`)
	call(t, h, "", "sns", "CreateTopic", `{"Name":"t"}`)
	call(t, h, "?account=111122223333", "sqs", "CreateQueue", `{"QueueName":"c"}`)

	_, body := do(t, h, "GET", api+"accounts/000000000000/regions/us-east-1/summary", "")
	var sum awsconsole.Summary
	if err := json.Unmarshal([]byte(body), &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Counts["sqs"] != 2 || sum.Counts["sns"] != 1 || sum.Counts["s3"] != 0 {
		t.Errorf("counts: %+v", sum)
	}
	_, body = do(t, h, "GET", api+"accounts/111122223333/regions/us-east-1/summary", "")
	json.Unmarshal([]byte(body), &sum)
	if sum.Counts["sqs"] != 1 {
		t.Errorf("another account: %+v", sum)
	}
	if code, _ := do(t, h, "GET", api+"accounts/abc/regions/us-east-1/summary", ""); code != http.StatusNotFound {
		t.Errorf("a bad account: %d", code)
	}

	// The accounts are the ones with state, and the default is always there.
	code, body := do(t, h, "GET", api+"accounts", "")
	var acc struct {
		Accounts       []string `json:"accounts"`
		DefaultAccount string   `json:"defaultAccount"`
		DefaultRegion  string   `json:"defaultRegion"`
	}
	json.Unmarshal([]byte(body), &acc)
	if code != 200 || !slices.Contains(acc.Accounts, "111122223333") || !slices.Contains(acc.Accounts, "000000000000") || acc.DefaultRegion != c.DefaultRegion {
		t.Errorf("accounts: %d %s", code, body)
	}
}

func TestLogs(t *testing.T) {
	_, h, _ := open(t)
	call(t, h, "", "logs", "CreateLogGroup", `{"logGroupName":"/app/api"}`)
	call(t, h, "", "logs", "CreateLogGroup", `{"logGroupName":"/app/worker"}`)
	for _, g := range []string{"/app/api", "/app/worker"} {
		call(t, h, "", "logs", "CreateLogStream", `{"logGroupName":"`+g+`","logStreamName":"s"}`)
	}
	put := func(group string, events string) {
		t.Helper()
		if code, out := call(t, h, "", "logs", "PutLogEvents", `{"logGroupName":"`+group+`","logStreamName":"s","logEvents":`+events+`}`); code != 200 {
			t.Fatalf("put: %d %v", code, out)
		}
	}
	base := awstest.NewClock().Now().UnixMilli()
	put("/app/api", `[{"timestamp":`+itoa(base+1000)+`,"message":"started"},{"timestamp":`+itoa(base+3000)+`,"message":"ERROR db down"}]`)
	put("/app/worker", `[{"timestamp":`+itoa(base+2000)+`,"message":"ERROR job failed"},{"timestamp":`+itoa(base+4000)+`,"message":"idle"}]`)

	scope := api + "accounts/000000000000/regions/us-east-1/logs"
	var res struct {
		Entries []awsconsole.LogEntry `json:"entries"`
		Groups  int                   `json:"groups"`
	}
	_, body := do(t, h, "GET", scope, "")
	json.Unmarshal([]byte(body), &res)
	if res.Groups != 2 || len(res.Entries) != 4 || res.Entries[0].Message != "idle" || res.Entries[3].Message != "started" {
		t.Errorf("every group, newest first: %+v", res)
	}
	_, body = do(t, h, "GET", scope+"?filter="+"%3FERROR+%3FFATAL", "")
	json.Unmarshal([]byte(body), &res)
	if len(res.Entries) != 2 || res.Entries[0].Message != "ERROR db down" || res.Entries[0].Group != "/app/api" || res.Entries[1].Group != "/app/worker" {
		t.Errorf("a filter pattern across groups: %+v", res)
	}
	_, body = do(t, h, "GET", scope+"?group=/app/worker&since="+itoa(base+3000), "")
	json.Unmarshal([]byte(body), &res)
	if len(res.Entries) != 1 || res.Entries[0].Message != "idle" {
		t.Errorf("one group since a time: %+v", res)
	}
	_, body = do(t, h, "GET", scope+"?limit=1", "")
	json.Unmarshal([]byte(body), &res)
	if len(res.Entries) != 1 || res.Entries[0].Message != "idle" {
		t.Errorf("a limit keeps the newest: %+v", res)
	}
	if code, body := do(t, h, "GET", scope+"?filter=%7B+bad", ""); code != http.StatusBadRequest || !strings.Contains(body, "filter pattern") {
		t.Errorf("a pattern that doesn't parse: %d %s", code, body)
	}
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// Terraform's state is read from aws-local.tfstate in the recorded directories.
func TestTerraformAndClouds(t *testing.T) {
	c, h, _ := open(t)
	dir := filepath.Join(t.TempDir(), "cfg")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, iac.StateFile), []byte(`{"version":4,"resources":[{"mode":"managed","type":"aws_sqs_queue","name":"jobs","instances":[{"attributes":{"id":"http://x/000000000000/jobs","name":"jobs"}}]}]}`), 0o644)
	if err := console.RecordTerraformDir(c.Home, dir); err != nil {
		t.Fatal(err)
	}
	_, body := do(t, h, "GET", api+"terraform", "")
	if !strings.Contains(body, `"address":"aws_sqs_queue.jobs"`) || !strings.Contains(body, `"errors":[]`) {
		t.Errorf("terraform: %s", body)
	}

	// The picker's API names this console as AWS and running. It lists a
	// stopped cloud only when it's turned on, so all three are.
	t.Setenv(local.EnvStackyardHome, t.TempDir())
	if err := local.WriteStackyardConfig(local.StackyardConfig{Clouds: local.Clouds}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", api+"clouds", nil)
	req.Host = "localhost:4566"
	h.ServeHTTP(rec, req)
	var clouds []console.Cloud
	if err := json.Unmarshal(rec.Body.Bytes(), &clouds); err != nil || len(clouds) != 3 {
		t.Fatalf("clouds: %v %s", err, rec.Body)
	}
	if aws := clouds[1]; aws.Name != "aws" || !aws.Current || !aws.Running || aws.URL != "http://localhost:4566/_aws-local/" || clouds[0].Current || clouds[2].Name != "github" || clouds[2].Current {
		t.Errorf("clouds: %+v", clouds)
	}
}

// Services, the app's page and files, and unknown paths.
func TestServeUI(t *testing.T) {
	_, h, _ := open(t)
	_, body := do(t, h, "GET", api+"services", "")
	if !strings.Contains(body, `"name":"sqs"`) || !strings.Contains(body, `"status":"ok"`) {
		t.Errorf("services: %s", body)
	}
	for _, path := range []string{"/_aws-local/", "/_aws-local/accounts/000000000000/regions/us-east-1/sqs/queues", "/_console/"} {
		if code, body := do(t, h, "GET", path, ""); code != 200 || body != "<div id=root>" {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
	if code, _ := do(t, h, "GET", api+"nope", ""); code != http.StatusNotFound {
		t.Errorf("unknown endpoint: %d", code)
	}
}
