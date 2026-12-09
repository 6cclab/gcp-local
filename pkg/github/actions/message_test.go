package actions

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/6cclab/stackyard/pkg/github/workflow"
)

func testWorkflow(t *testing.T, src string) *workflow.Workflow {
	t.Helper()
	wf, err := workflow.Parse(".github/workflows/ci.yml", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	return wf
}

func testSpec(wf *workflow.Workflow, job string) JobSpec {
	j := wf.Job(job)
	ids := make([]string, len(j.Steps))
	for i := range ids {
		ids[i] = "step-" + string(rune('a'+i))
	}
	return JobSpec{
		Run: RunInfo{
			Repository: "acme/demo", Event: "push", Ref: "refs/heads/main", SHA: "abc", Actor: "ana",
			RunID: 7, RunNumber: 7, RunAttempt: 1, Workflow: wf,
		},
		Job: j, PlanID: "plan", JobID: "job", Timeline: "tl", RequestID: 3, StepIDs: ids,
		BaseURL: "http://host.docker.internal:9901", AccessToken: "a.b.", GitHubToken: "ghs_x",
		LockedUntil: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC),
	}
}

// roundTrip encodes a message as the runner receives it.
func roundTrip(t *testing.T, v any) map[string]any {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestMessage(t *testing.T) {
	wf := testWorkflow(t, `
on: push
env: {A: "1"}
defaults:
  run: {shell: bash}
jobs:
  build:
    runs-on: ubuntu-latest
    env: {B: "2"}
    defaults:
      run: {working-directory: job-dir}
    outputs:
      v: ${{ steps.v.outputs.v }}
    steps:
      - run: echo one
      - run: echo two
        working-directory: sub
        shell: sh
      - id: v
        name: Set ${{ github.sha }}
        if: github.event_name == 'push'
        env: {C: "3"}
        run: echo v=1 >> $GITHUB_OUTPUT
`)
	s := testSpec(wf, "build")
	s.Needs = map[string]Need{"setup": {Result: "success", Outputs: map[string]string{"x": "y"}}}
	raw, err := Message(s)
	if err != nil {
		t.Fatal(err)
	}
	m := roundTrip(t, raw)
	if m["messageType"] != RunnerJobRequest {
		t.Errorf("messageType = %v: any other type sends the runner to the legacy APIs", m["messageType"])
	}
	endpoint := m["resources"].(map[string]any)["endpoints"].([]any)[0].(map[string]any)
	if endpoint["name"] != "SystemVssConnection" || endpoint["url"] != "http://host.docker.internal:9901/_runner/runservice/" {
		t.Errorf("endpoint = %v", endpoint)
	}
	if feed := endpoint["data"].(map[string]any)["FeedStreamUrl"]; feed != "ws://host.docker.internal:9901/_runner/feed" {
		t.Errorf("FeedStreamUrl = %v", feed)
	}
	vars := m["variables"].(map[string]any)
	if v := vars["system.github.results_endpoint"].(map[string]any)["value"]; v != "http://host.docker.internal:9901/_runner/results/" {
		t.Errorf("results endpoint = %v (it needs its trailing slash)", v)
	}
	if env := m["environmentVariables"].([]any); len(env) != 2 {
		t.Errorf("environmentVariables = %v, want the workflow's then the job's", env)
	}
	defaults, _ := json.Marshal(m["defaults"])
	if want := `[{"map":[{"Key":"run","Value":{"map":[{"Key":"shell","Value":"bash"},{"Key":"working-directory","Value":"job-dir"}],"type":2}}],"type":2}]`; string(defaults) != want {
		t.Errorf("defaults = %s, want the workflow's and job's merged into one: %s", defaults, want)
	}
	if m["jobOutputs"] == nil {
		t.Error("no jobOutputs")
	}

	steps := m["steps"].([]any)
	first, second, third := steps[0].(map[string]any), steps[1].(map[string]any), steps[2].(map[string]any)
	for _, tc := range []struct {
		step                         map[string]any
		id, name, display, condition string
	}{
		{first, "step-a", "__run", "Run echo one", "success()"},
		{second, "step-b", "__run_2", "Run echo two", "success()"},
		{third, "step-c", "v", "format('Set {0}', github.sha)", "success() && (github.event_name == 'push')"},
	} {
		if tc.step["id"] != tc.id || tc.step["name"] != tc.name || tc.step["contextName"] != tc.name ||
			displayOf(tc.step) != tc.display || tc.step["condition"] != tc.condition {
			t.Errorf("step = %v, want id %s name %s display %q condition %q", tc.step, tc.id, tc.name, tc.display, tc.condition)
		}
	}
	inputs, _ := json.Marshal(second["inputs"])
	if want := `{"map":[{"Key":"script","Value":"echo two"},{"Key":"shell","Value":"sh"},{"Key":"workingDirectory","Value":"sub"}],"type":2}`; string(inputs) != want {
		t.Errorf("inputs = %s, want %s", inputs, want)
	}
	if _, plain := first["displayName"]; plain {
		t.Errorf("a step has a plain displayName, which would also name its post step: %v", first)
	}
	if third["environment"] == nil {
		t.Errorf("third step lost its name expression or env: %v", third)
	}

	ctx := m["contextData"].(map[string]any)
	github, _ := json.Marshal(ctx["github"])
	for _, want := range []string{`{"k":"repository","v":"acme/demo"}`, `{"k":"ref_name","v":"main"}`, `{"k":"ref_type","v":"branch"}`, `{"k":"run_id","v":"7"}`} {
		if !strings.Contains(string(github), want) {
			t.Errorf("github context lacks %s: %s", want, github)
		}
	}
	needs, _ := json.Marshal(ctx["needs"])
	if want := `{"d":[{"k":"setup","v":{"d":[{"k":"outputs","v":{"d":[{"k":"x","v":"y"}],"t":2}},{"k":"result","v":"success"}],"t":2}}],"t":2}`; string(needs) != want {
		t.Errorf("needs = %s, want %s", needs, want)
	}
}

func TestSupported(t *testing.T) {
	wf := testWorkflow(t, `
on: push
jobs:
  matrix:
    runs-on: x
    strategy: {matrix: {go: [1, 2]}}
    steps: [{run: echo}]
  services:
    runs-on: x
    services: {db: {image: postgres}}
    steps: [{run: echo}]
  docker:
    runs-on: x
    steps: [{uses: "docker://alpine:3"}]
  action:
    runs-on: x
    steps: [{uses: actions/checkout@v4}, {uses: ./.github/actions/x}]
  ok:
    runs-on: x
    steps: [{run: echo}]
`)
	for job, want := range map[string]string{
		"services": "services",
		"docker":   "Docker container actions (uses: docker://alpine:3)",
	} {
		if err := Supported(wf.Job(job)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want it to name %q", job, err, want)
		}
	}
	for _, job := range []string{"ok", "action", "matrix"} {
		if err := Supported(wf.Job(job)); err != nil {
			t.Errorf("%s: %v", job, err)
		}
	}
}

func TestCondition(t *testing.T) {
	for in, want := range map[string]string{
		"":                           "success()",
		"${{ always() }}":            "always()",
		"failure() && x":             "failure() && x",
		"github.ref == 'main'":       "success() && (github.ref == 'main')",
		"${{ github.actor == 'a' }}": "success() && (github.actor == 'a')",
	} {
		if got := Condition(in); got != want {
			t.Errorf("Condition(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestJobRuns(t *testing.T) {
	ok := map[string]Need{"a": {Result: ConclusionSuccess}}
	failed := map[string]Need{"a": {Result: ConclusionSuccess}, "b": {Result: ConclusionFailure}}
	skipped := map[string]Need{"a": {Result: ConclusionSkipped}}
	for _, tc := range []struct {
		cond  string
		needs map[string]Need
		want  bool
	}{
		{"", nil, true},
		{"", ok, true},
		{"", failed, false},
		{"", skipped, false},
		{"failure()", failed, true},
		{"failure()", ok, false},
		{"always()", failed, true},
		{"${{ !cancelled() }}", failed, true},
		{"cancelled()", ok, false},
	} {
		got, err := jobRuns(tc.cond, tc.needs, nil, false)
		if err != nil || got != tc.want {
			t.Errorf("jobRuns(%q, %v) = %v, %v; want %v", tc.cond, tc.needs, got, err, tc.want)
		}
	}
	// Any expression, with the contexts a job's if: has; without a status
	// function it also needs its needs to have succeeded.
	contexts := map[string]any{"github": map[string]any{"ref": "refs/heads/main"}, "needs": needsContext(failed), "inputs": map[string]any{"deploy": "true"}}
	for _, tc := range []struct {
		cond      string
		needs     map[string]Need
		cancelled bool
		want      bool
	}{
		{"github.ref == 'refs/heads/main' && inputs.deploy == 'true'", ok, false, true},
		{"github.ref == 'refs/heads/main'", failed, false, false},
		{"failure() && needs.b.result == 'failure'", failed, false, true},
		{"cancelled()", ok, true, true},
		{"", ok, true, false},
	} {
		got, err := jobRuns(tc.cond, tc.needs, contexts, tc.cancelled)
		if err != nil || got != tc.want {
			t.Errorf("jobRuns(%q) = %v, %v; want %v", tc.cond, got, err, tc.want)
		}
	}
	if _, err := jobRuns("secrets.TOKEN != ''", ok, contexts, false); err == nil || !strings.Contains(err.Error(), "Unrecognized named-value: 'secrets'") {
		t.Errorf("an if: with a context github-local doesn't have: err = %v", err)
	}
}

func TestJITConfig(t *testing.T) {
	outer, err := base64.StdEncoding.DecodeString(JITConfig("http://h:1", "r1", 4, "tok"))
	if err != nil {
		t.Fatal(err)
	}
	var files map[string]string
	if err := json.Unmarshal(outer, &files); err != nil {
		t.Fatal(err)
	}
	read := func(name string) map[string]any {
		data, err := base64.StdEncoding.DecodeString(files[name])
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var v map[string]any
		if err := json.Unmarshal(data, &v); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return v
	}
	runner := read(".runner")
	if runner["serverUrlV2"] != "http://h:1/_runner/broker/" || runner["useV2Flow"] != true || runner["ephemeral"] != true {
		t.Errorf(".runner = %v", runner)
	}
	if _, set := runner["serverUrl"]; set {
		t.Error(".runner sets serverUrl: the runner would then try the legacy pipelines handshake")
	}
	creds := read(".credentials")
	if creds["Scheme"] != "OAuthAccessToken" || creds["Data"].(map[string]any)["token"] != "tok" {
		t.Errorf(".credentials = %v", creds)
	}
}

func TestJWT(t *testing.T) {
	parts := strings.Split(JWT(map[string]any{"orch_id": "x"}), ".")
	if len(parts) != 3 {
		t.Fatalf("%d parts: the runner parses the job token as a three-part JWT", len(parts))
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || !strings.Contains(string(body), `"orch_id":"x"`) {
		t.Errorf("claims = %s, %v", body, err)
	}
}

func TestRepositoryFromRemote(t *testing.T) {
	for in, want := range map[string]string{
		"git@github.com:acme/app.git":      "acme/app",
		"https://github.com/acme/app":      "acme/app",
		"https://github.com/acme/app.git/": "acme/app",
		"ssh://git@host:22/acme/app.git":   "acme/app",
		"nonsense":                         "",
	} {
		if got := RepositoryFromRemote(in); got != want {
			t.Errorf("RepositoryFromRemote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestActionReference(t *testing.T) {
	for uses, want := range map[string]string{
		"actions/checkout@v4":          `{"name":"actions/checkout","ref":"v4","repositoryType":"GitHub","type":"repository"}`,
		"github/codeql-action/init@v3": `{"name":"github/codeql-action","path":"init","ref":"v3","repositoryType":"GitHub","type":"repository"}`,
		"./.github/actions/build":      `{"path":"./.github/actions/build","repositoryType":"self","type":"repository"}`,
	} {
		ref, err := ActionReference(uses)
		got, _ := json.Marshal(ref)
		if err != nil || string(got) != want {
			t.Errorf("ActionReference(%q) = %s, %v; want %s", uses, got, err, want)
		}
	}
	for _, bad := range []string{"actions/checkout", "checkout@v4", "/x@v1"} {
		if _, err := ActionReference(bad); err == nil {
			t.Errorf("ActionReference(%q) took it", bad)
		}
	}
}

func TestStepNames(t *testing.T) {
	wf := testWorkflow(t, `
on: push
jobs:
  a:
    runs-on: x
    steps:
      - uses: actions/checkout@v4
      - uses: actions/checkout@v4
        with: {path: other}
      - run: make
      - id: build
        uses: actions/setup-go@v5
`)
	raw, err := Message(testSpec(wf, "a"))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range roundTrip(t, raw)["steps"].([]any) {
		step := s.(map[string]any)
		got = append(got, step["name"].(string)+" | "+displayOf(step))
	}
	want := []string{
		"__actions_checkout | Run actions/checkout@v4",
		"__actions_checkout_2 | Run actions/checkout@v4",
		"__run | Run make",
		"build | Run actions/setup-go@v5",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("steps:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	with, _ := json.Marshal(roundTrip(t, raw)["steps"].([]any)[1].(map[string]any)["inputs"])
	if string(with) != `{"map":[{"Key":"path","Value":"other"}],"type":2}` {
		t.Errorf("with: became %s", with)
	}
}

// displayOf reads a step's name as the runner would: a literal token is
// the name; an expression token is shown as its expression.
func displayOf(step map[string]any) string {
	switch v := step["displayNameToken"].(type) {
	case string:
		return v
	case map[string]any:
		e, _ := v["expr"].(string)
		return e
	}
	return ""
}
