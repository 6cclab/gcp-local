package actions

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/github/expr"
)

// fakeRunner stands in for GitHub's runner: it reads the JIT config from
// the container's arguments and makes the runner's calls, in the runner's
// order, against the service. Each job's result comes from its steps:
// a step whose script is "exit N" with N > 0 fails the job.
type fakeRunner struct {
	t *testing.T
	// exitEarly names jobs whose runner exits without reporting, as a
	// crashed runner would.
	exitEarly map[string]bool
	// hold blocks a step whose script is "hold" until it's closed.
	hold chan struct{}

	mu       sync.Mutex
	messages map[string]map[string]any // job name -> the job message it got
}

func (f *fakeRunner) Run(ctx context.Context, c containers.Container, log io.Writer) (int, error) {
	outer, _ := base64.StdEncoding.DecodeString(c.Args[1])
	var files map[string]string
	json.Unmarshal(outer, &files)
	var runner struct {
		ServerURLV2 string `json:"serverUrlV2"`
	}
	var creds struct {
		Data map[string]string `json:"Data"`
	}
	decode := func(name string, v any) {
		data, _ := base64.StdEncoding.DecodeString(files[name])
		json.Unmarshal(data, v)
	}
	decode(".runner", &runner)
	decode(".credentials", &creds)
	token := creds.Data["token"]

	call := func(method, url, bearer string, body any, out any) int {
		var r io.Reader
		if body != nil {
			data, _ := json.Marshal(body)
			r = bytes.NewReader(data)
		}
		req, _ := http.NewRequestWithContext(ctx, method, url, r)
		req.Header.Set("Authorization", "Bearer "+bearer)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			if ctx.Err() == nil { // a stopped container's calls fail, as they should
				f.t.Errorf("%s %s: %v", method, url, err)
			}
			return 0
		}
		defer res.Body.Close()
		if out != nil && res.Header.Get("Content-Type") == "application/json" {
			json.NewDecoder(res.Body).Decode(out)
		}
		return res.StatusCode
	}

	var session struct{ SessionID string }
	if code := call("POST", runner.ServerURLV2+"session", token, map[string]any{}, &session); code != 200 || session.SessionID == "" {
		f.t.Errorf("session: %d %+v", code, session)
		return 1, nil
	}
	var msg struct {
		MessageType string
		Body        string
	}
	for msg.MessageType == "" {
		code := call("GET", runner.ServerURLV2+"message?sessionId="+session.SessionID+"&status=Online", token, nil, &msg)
		if ctx.Err() != nil { // stopped before it got its job: a job cancelled before it started
			return 143, nil
		}
		if code != 200 && code != 202 {
			f.t.Errorf("message: %d", code)
			return 1, nil
		}
	}
	var ref struct {
		RunnerRequestID string `json:"runner_request_id"`
		RunServiceURL   string `json:"run_service_url"`
	}
	json.Unmarshal([]byte(msg.Body), &ref)
	var job map[string]any
	code := call("POST", ref.RunServiceURL+"acquirejob", token, map[string]any{"jobMessageId": ref.RunnerRequestID}, &job)
	if code == http.StatusNotFound || ctx.Err() != nil { // cancelled before the runner got to it: the runner skips it
		return 0, nil
	}
	if code != 200 {
		f.t.Errorf("acquirejob: %d", code)
		return 1, nil
	}
	name := job["jobDisplayName"].(string)
	f.mu.Lock()
	f.messages[name] = job
	f.messages[job["jobName"].(string)] = job // a matrix's jobs share it: the last one wins
	f.mu.Unlock()
	if f.exitEarly[name] {
		log.Write([]byte("something broke inside the runner\n"))
		return 2, nil
	}

	endpoint := job["resources"].(map[string]any)["endpoints"].([]any)[0].(map[string]any)
	jobToken := endpoint["authorization"].(map[string]any)["parameters"].(map[string]any)["AccessToken"].(string)
	plan, jobID := job["plan"].(map[string]any)["planId"], job["jobId"]
	results := job["variables"].(map[string]any)["system.github.results_endpoint"].(map[string]any)["value"].(string)
	call("POST", endpoint["url"].(string)+"renewjob", jobToken, map[string]any{"planId": plan, "jobId": jobID}, nil)

	// Live lines over the feed, as the worker sends them.
	header := http.Header{"Authorization": {"Bearer " + jobToken}}
	conn, _, err := websocket.DefaultDialer.Dial(endpoint["data"].(map[string]any)["FeedStreamUrl"].(string), header)
	if err != nil {
		f.t.Errorf("feed: %v", err)
		return 1, nil
	}
	conclusion, stepResults := "succeeded", []any{}
	for i, s := range job["steps"].([]any) {
		step := s.(map[string]any)
		script := evalToken(f.t, step["inputs"].(map[string]any)["map"].([]any)[0].(map[string]any)["Value"], job["contextData"].(map[string]any))
		switch script {
		case "hold":
			select {
			case <-f.hold:
			case <-ctx.Done():
				return 143, nil
			}
		case "hang":
			// A runner that doesn't answer a cancellation: only stopping
			// its container ends it.
			<-ctx.Done()
			return 143, nil
		case "wait for cancel":
			// The listener keeps polling while the job runs, and cancels
			// it when told to.
			for polls := 0; ; polls++ {
				if polls == 200 {
					f.t.Errorf("%s: no cancellation in %d broker polls", name, polls)
					return 1, nil
				}
				var m struct {
					MessageType string
					Body        string
				}
				call("GET", runner.ServerURLV2+"message?sessionId="+session.SessionID+"&status=Busy", token, nil, &m)
				if ctx.Err() != nil {
					return 143, nil
				}
				if m.MessageType == "JobCancellation" {
					var cancel struct{ JobID, Timeout string }
					json.Unmarshal([]byte(m.Body), &cancel)
					if cancel.JobID != jobID || cancel.Timeout != "00:05:00" {
						f.t.Errorf("cancellation = %s, want job %v with 00:05:00", m.Body, jobID)
					}
					break
				}
			}
			cancelled := map[string]any{"external_id": step["id"], "number": i + 1, "name": displayOf(step), "status": 6, "conclusion": 4}
			call("POST", results+"twirp/github.actions.results.api.v1.WorkflowStepUpdateService/WorkflowStepsUpdate", jobToken,
				map[string]any{"steps": []any{cancelled}}, nil)
			call("POST", endpoint["url"].(string)+"completejob", jobToken, map[string]any{"planId": plan, "jobId": jobID, "conclusion": "canceled"}, nil)
			conn.Close()
			return 0, nil
		}
		failed := false
		if text, ok := script.(string); ok && strings.HasPrefix(text, "exit ") && text != "exit 0" {
			failed = true
		}
		update := map[string]any{"external_id": step["id"], "number": i + 1, "name": displayOf(step), "status": 6, "conclusion": 2}
		result := "succeeded"
		if failed {
			update["conclusion"], result, conclusion = 3, "failed", "failed"
		}
		call("POST", results+"twirp/github.actions.results.api.v1.WorkflowStepUpdateService/WorkflowStepsUpdate", jobToken,
			map[string]any{"steps": []any{update}}, nil)
		conn.WriteJSON(map[string]any{"count": 1, "value": []string{fmt.Sprintf("%s ran %v", name, script)}, "stepId": step["id"]})
		stepResults = append(stepResults, map[string]any{"external_id": step["id"], "number": i + 1, "name": displayOf(step), "status": "completed", "conclusion": result})
	}
	conn.Close()
	// Make sure the feed's lines are in before the job completes: the real
	// worker drains its queues first too.
	call("POST", results+"twirp/results.services.receiver.Receiver/CreateJobLogsMetadata", jobToken, map[string]any{}, nil)
	call("POST", endpoint["url"].(string)+"completejob", jobToken, map[string]any{
		"planId": plan, "jobId": jobID, "conclusion": conclusion, "stepResults": stepResults,
		"outputs": map[string]any{"v": map[string]any{"value": name + "-out"}},
	}, nil)
	return 0, nil
}

// evalToken evaluates a template token as the runner would, with the
// job's matrix and strategy contexts: enough for run: ${{ matrix.x }}.
func evalToken(t *testing.T, token any, contextData map[string]any) any {
	m, ok := token.(map[string]any)
	if !ok || m["type"] != float64(3) {
		return token
	}
	contexts := map[string]any{}
	for _, name := range []string{"matrix", "strategy"} {
		contexts[name] = fromContextValue(contextData[name])
	}
	v, err := expr.Eval(m["expr"].(string), expr.Env{Contexts: contexts})
	if err != nil {
		t.Errorf("evaluate %v: %v", m["expr"], err)
	}
	return expr.String(v)
}

// fromContextValue decodes the runner's PipelineContextData.
func fromContextValue(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	switch m["t"] {
	case float64(2):
		out := map[string]any{}
		d, _ := m["d"].([]any)
		for _, kv := range d {
			kv := kv.(map[string]any)
			out[kv["k"].(string)] = fromContextValue(kv["v"])
		}
		return out
	case float64(1):
		a, _ := m["a"].([]any)
		out := make([]any, len(a))
		for i, e := range a {
			out[i] = fromContextValue(e)
		}
		return out
	}
	return v
}

func (f *fakeRunner) message(job string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.messages[job]
}

// testService starts a service whose runners are fakeRunners, and a repo
// with these workflow files.
func testService(t *testing.T, workflows map[string]string, opts ...func(*Options)) (*Service, *fakeRunner, string) {
	t.Helper()
	runner := &fakeRunner{t: t, messages: map[string]map[string]any{}}
	var svc *Service
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { svc.RunnerHandler().ServeHTTP(w, r) }))
	t.Cleanup(srv.Close)
	o := Options{Runtime: runner, BaseURL: srv.URL, Image: func([]string) string { return "runner" }}
	for _, f := range opts {
		f(&o)
	}
	svc = New(o)
	t.Cleanup(svc.Close)

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".github/workflows"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, src := range workflows {
		if err := os.WriteFile(filepath.Join(dir, ".github/workflows", name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"-c", "user.email=t@t", "-c", "user.name=t", "commit", "--allow-empty", "-qm", "x"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	return svc, runner, dir
}

// waitRun follows a run's events until it finishes, and returns them.
func waitRun(t *testing.T, svc *Service, id int64) []Event {
	t.Helper()
	var all []Event
	for {
		events, done, err := svc.Events(context.Background(), id, len(all))
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, events...)
		if done {
			return all
		}
	}
}

func jobConclusions(svc *Service, id int64) map[string]string {
	out := map[string]string{}
	for _, j := range svc.snapshot(svc.Get(id)).Jobs {
		out[j.ID] = j.Conclusion
	}
	return out
}

func TestRunNeedsAndOutputs(t *testing.T) {
	svc, runner, dir := testService(t, map[string]string{"ci.yml": `
on: push
jobs:
  build:
    runs-on: ubuntu-latest
    steps: [{run: make}]
  test:
    needs: build
    runs-on: ubuntu-latest
    steps: [{run: make test}]
`})
	runs, err := svc.Start(RunRequest{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	events := waitRun(t, svc, runs[0].ID)
	if r := svc.Get(runs[0].ID); r.Conclusion != ConclusionSuccess || r.Repository != "local/"+filepath.Base(dir) || r.Ref != "refs/heads/main" {
		t.Errorf("run = %s %s %s", r.Conclusion, r.Repository, r.Ref)
	}
	if got := jobConclusions(svc, runs[0].ID); got["build"] != ConclusionSuccess || got["test"] != ConclusionSuccess {
		t.Errorf("jobs = %v", got)
	}
	// test ran after build, and saw build's result and output.
	needs, _ := json.Marshal(runner.message("test")["contextData"].(map[string]any)["needs"])
	if !strings.Contains(string(needs), `{"k":"v","v":"build-out"}`) || !strings.Contains(string(needs), `{"k":"result","v":"success"}`) {
		t.Errorf("test's needs context = %s", needs)
	}
	var lines []string
	for _, e := range events {
		if e.Type == "line" {
			lines = append(lines, e.Job+": "+e.Text)
		}
	}
	if want := []string{"build: build ran make", "test: test ran make test"}; strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Errorf("lines = %q, want %q", lines, want)
	}
	if steps := svc.snapshot(svc.Get(runs[0].ID)).Jobs[0].Steps; len(steps) != 1 || steps[0].Name != "Run make" || steps[0].Conclusion != ConclusionSuccess {
		t.Errorf("build's steps = %+v", steps)
	}
}

func TestRunFailure(t *testing.T) {
	svc, _, dir := testService(t, map[string]string{"ci.yml": `
on: push
jobs:
  broken:
    runs-on: x
    steps: [{run: exit 1}]
  after:
    needs: broken
    runs-on: x
    steps: [{run: echo}]
  cleanup:
    needs: broken
    if: failure()
    runs-on: x
    steps: [{run: echo}]
`})
	runs, err := svc.Start(RunRequest{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	waitRun(t, svc, runs[0].ID)
	want := map[string]string{"broken": ConclusionFailure, "after": ConclusionSkipped, "cleanup": ConclusionSuccess}
	if got := jobConclusions(svc, runs[0].ID); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("jobs = %v, want %v", got, want)
	}
	if c := svc.Get(runs[0].ID).Conclusion; c != ConclusionFailure {
		t.Errorf("run = %s", c)
	}
}

func TestRunnerExitsEarly(t *testing.T) {
	svc, runner, dir := testService(t, map[string]string{"ci.yml": "on: push\njobs:\n  a:\n    runs-on: x\n    steps: [{run: echo}]\n"})
	runner.exitEarly = map[string]bool{"a": true}
	runs, err := svc.Start(RunRequest{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	events := waitRun(t, svc, runs[0].ID)
	var text []string
	for _, e := range events {
		if e.Type == "line" {
			text = append(text, e.Text)
		}
	}
	joined := strings.Join(text, "\n")
	if !strings.Contains(joined, "The runner exited (status 2) before the job finished.") || !strings.Contains(joined, "runner: something broke inside the runner") {
		t.Errorf("lines = %q: want the exit status and the runner's own output", text)
	}
	if c := svc.Get(runs[0].ID).Conclusion; c != ConclusionFailure {
		t.Errorf("run = %s", c)
	}
}

func TestStartErrors(t *testing.T) {
	svc, _, dir := testService(t, map[string]string{
		"ci.yml":     "on:\n  push:\n    branches: [main]\njobs:\n  a:\n    runs-on: x\n    steps: [{run: echo}]\n",
		"deploy.yml": "on:\n  workflow_dispatch:\n    inputs:\n      env: {required: true}\njobs:\n  a:\n    runs-on: x\n    steps: [{run: echo}]\n",
	})
	for name, tc := range map[string]struct {
		req  RunRequest
		want string
	}{
		"no match":      {RunRequest{Dir: dir, Ref: "feature"}, "no workflow in .github/workflows runs on push for refs/heads/feature"},
		"missing input": {RunRequest{Dir: dir, Event: "workflow_dispatch"}, "needs the input env"},
		"unknown input": {RunRequest{Dir: dir, Event: "workflow_dispatch", Inputs: map[string]string{"env": "x", "other": "y"}}, "has no input other"},
		"relative dir":  {RunRequest{Dir: "repo"}, "isn't an absolute path"},
	} {
		if _, err := svc.Start(tc.req); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

func TestRunnerCallsNeedTheirToken(t *testing.T) {
	svc, _, _ := testService(t, nil)
	srv := httptest.NewServer(svc.RunnerHandler())
	defer srv.Close()
	for _, path := range []string{brokerPath + "session", runServicePath + "acquirejob", runServicePath + "completejob"} {
		req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer made-up")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusForbidden {
			t.Errorf("%s with an unknown token: %d, want 403", path, res.StatusCode)
		}
	}
}
