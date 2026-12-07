package actions

import (
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func jobIDs(svc *Service, id int64) []string {
	var out []string
	for _, j := range svc.snapshot(svc.Get(id)).Jobs {
		out = append(out, j.ID)
	}
	return out
}

// A matrix job runs once per combination, each on the runner its runs-on
// names, with its matrix and strategy; the job that needs it waits for all
// of them and gets their outputs.
func TestMatrixRuns(t *testing.T) {
	var mu sync.Mutex
	var images []string
	svc, runner, dir := testService(t, map[string]string{"ci.yml": `
on: push
jobs:
  test:
    runs-on: ${{ matrix.os }}
    strategy:
      matrix:
        os: [linux, macos]
        node: [18, 20]
    steps: [{run: "echo ${{ matrix.node }}"}]
  named:
    name: Node ${{ matrix.node }}
    runs-on: x
    strategy: {matrix: {node: [22]}}
    steps: [{run: echo}]
  plain:
    name: Lint
    runs-on: x
    strategy: {matrix: {node: [22]}}
    steps: [{run: echo}]
  report:
    needs: test
    runs-on: x
    steps: [{run: echo}]
`}, func(o *Options) {
		o.Image = func(labels []string) string {
			mu.Lock()
			defer mu.Unlock()
			images = append(images, strings.Join(labels, ","))
			return "runner"
		}
	})
	runs, err := svc.Start(RunRequest{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	id := runs[0].ID
	waitRun(t, svc, id)

	want := []string{"test (linux, 18)", "test (linux, 20)", "test (macos, 18)", "test (macos, 20)", "named (22)", "plain (22)", "report"}
	if got := jobIDs(svc, id); !slices.Equal(got, want) {
		t.Errorf("jobs = %q, want %q", got, want)
	}
	run := svc.snapshot(svc.Get(id))
	if run.Conclusion != ConclusionSuccess {
		t.Errorf("run = %s", run.Conclusion)
	}
	names := map[string]string{}
	for _, j := range run.Jobs {
		names[j.ID] = j.Name
		if j.Key == "" || j.Conclusion != ConclusionSuccess {
			t.Errorf("%s: key %q, %s", j.ID, j.Key, j.Conclusion)
		}
	}
	if names["named (22)"] != "Node 22" || names["plain (22)"] != "Lint (22)" || names["test (macos, 20)"] != "test (macos, 20)" {
		t.Errorf("names = %v", names)
	}
	mu.Lock()
	slices.Sort(images)
	if got := strings.Join(images, " "); got != "linux linux macos macos x x x" {
		t.Errorf("runs-on per job = %s", got)
	}
	mu.Unlock()

	msg := runner.message("test (macos, 18)")
	if msg == nil {
		t.Fatal("no job message for test (macos, 18)")
	}
	ctx := msg["contextData"].(map[string]any)
	if m := fromContextValue(ctx["matrix"]).(map[string]any); m["os"] != "macos" || m["node"] != 18.0 {
		t.Errorf("matrix context = %v", m)
	}
	if st := fromContextValue(ctx["strategy"]).(map[string]any); st["job-index"] != 2.0 || st["job-total"] != 4.0 || st["max-parallel"] != 4.0 || st["fail-fast"] != true {
		t.Errorf("strategy context = %v", st)
	}
	if msg["jobName"] != "test" || msg["jobDisplayName"] != "test (macos, 18)" {
		t.Errorf("jobName %v, jobDisplayName %v", msg["jobName"], msg["jobDisplayName"])
	}
	needs := fromContextValue(runner.message("report")["contextData"].(map[string]any)["needs"]).(map[string]any)
	if test := needs["test"].(map[string]any); test["result"] != "success" || test["outputs"].(map[string]any)["v"] == nil {
		t.Errorf("report's needs.test = %v", test)
	}

	// A matrix job's values are saved with it.
	data, _ := json.Marshal(run)
	var back Run
	if err := json.Unmarshal(data, &back); err != nil || strings.Join(back.Jobs[0].Matrix.Keys(), ",") != "os,node" {
		t.Errorf("matrix after JSON: %v %+v", err, back.Jobs[0].Matrix)
	}
}

// With fail-fast (the default), a failed job cancels the rest of its
// matrix: the ones not started never start, a running one is cancelled.
func TestMatrixFailFast(t *testing.T) {
	svc, runner, dir := testService(t, map[string]string{
		"queued.yml": `
on: push
jobs:
  test:
    runs-on: x
    strategy:
      max-parallel: 1
      matrix: {script: ["exit 3", "echo b", "echo c"]}
    steps: [{run: "${{ matrix.script }}"}]
  after:
    needs: test
    runs-on: x
    steps: [{run: echo}]
`,
		"running.yml": `
on: push
jobs:
  test:
    runs-on: x
    strategy:
      matrix: {script: ["wait for cancel", "exit 3"]}
    steps: [{run: "${{ matrix.script }}"}]
`,
		"keep.yml": `
on: push
jobs:
  test:
    runs-on: x
    strategy:
      fail-fast: false
      matrix: {script: ["exit 4", "echo kept"]}
    steps: [{run: "${{ matrix.script }}"}]
`,
	}, func(o *Options) { o.PollWait = 10 * time.Millisecond }) // an empty poll answers fast, so a missing cancellation fails in polls
	runs, err := svc.Start(RunRequest{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	byPath := map[string]int64{}
	for _, r := range runs {
		byPath[r.Path] = r.ID
	}

	queued := byPath[".github/workflows/queued.yml"]
	events := waitRun(t, svc, queued)
	c := jobConclusions(svc, queued)
	if c["test (exit 3)"] != ConclusionFailure || c["test (echo b)"] != ConclusionCancelled || c["test (echo c)"] != ConclusionCancelled || c["after"] != ConclusionSkipped {
		t.Errorf("queued.yml jobs = %v", c)
	}
	if runner.message("test (echo b)") != nil || runner.message("test (echo c)") != nil {
		t.Error("a job fail-fast cancelled before it started got a runner anyway")
	}
	if !slices.ContainsFunc(events, func(e Event) bool {
		return e.Job == "test (echo b)" && e.Text == "Cancelled: test (exit 3) failed, and the matrix has fail-fast on."
	}) {
		t.Errorf("no line says why test (echo b) was cancelled: %+v", events)
	}
	if r := svc.snapshot(svc.Get(queued)); r.Conclusion != ConclusionFailure {
		t.Errorf("queued.yml = %s", r.Conclusion)
	}

	running := byPath[".github/workflows/running.yml"]
	waitRun(t, svc, running)
	if c := jobConclusions(svc, running); c["test (wait for cancel)"] != ConclusionCancelled || c["test (exit 3)"] != ConclusionFailure {
		t.Errorf("running.yml jobs = %v", c)
	}

	keep := byPath[".github/workflows/keep.yml"]
	waitRun(t, svc, keep)
	if c := jobConclusions(svc, keep); c["test (exit 4)"] != ConclusionFailure || c["test (echo kept)"] != ConclusionSuccess {
		t.Errorf("keep.yml jobs = %v (fail-fast: false)", c)
	}
}

// A job with continue-on-error that fails doesn't cancel its matrix, fail
// the run, or skip the jobs that need it.
func TestMatrixContinueOnError(t *testing.T) {
	svc, _, dir := testService(t, map[string]string{"ci.yml": `
on: push
jobs:
  test:
    runs-on: x
    continue-on-error: ${{ matrix.experimental }}
    strategy:
      matrix:
        script: ["echo a"]
        experimental: [false]
        include:
          - script: exit 3
            experimental: true
    steps: [{run: "${{ matrix.script }}"}]
  after:
    needs: test
    runs-on: x
    steps: [{run: echo}]
`})
	runs, err := svc.Start(RunRequest{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	waitRun(t, svc, runs[0].ID)
	c := jobConclusions(svc, runs[0].ID)
	if c["test (echo a, false)"] != ConclusionSuccess || c["test (exit 3, true)"] != ConclusionFailure || c["after"] != ConclusionSuccess {
		t.Errorf("jobs = %v", c)
	}
	if r := svc.snapshot(svc.Get(runs[0].ID)); r.Conclusion != ConclusionSuccess {
		t.Errorf("run = %s, want success: the failed job has continue-on-error", r.Conclusion)
	}
}

// max-parallel caps how many of a matrix's jobs have a runner at once.
func TestMatrixMaxParallel(t *testing.T) {
	svc, runner, dir := testService(t, map[string]string{"ci.yml": `
on: push
jobs:
  test:
    runs-on: x
    strategy:
      max-parallel: 2
      matrix: {n: [1, 2, 3, 4]}
    steps: [{run: hold}]
`})
	runner.hold = make(chan struct{})
	runs, err := svc.Start(RunRequest{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	id := runs[0].ID
	waitEvent(t, svc, id, jobStarted("test (1)"))
	waitEvent(t, svc, id, jobStarted("test (2)"))
	withRunner := 0
	for _, j := range svc.snapshot(svc.Get(id)).Jobs {
		if j.Runner != "" {
			withRunner++
		}
	}
	if withRunner != 2 {
		t.Errorf("%d jobs have a runner while two hold, want 2", withRunner)
	}
	close(runner.hold)
	waitRun(t, svc, id)
	if c := jobConclusions(svc, id); len(c) != 4 || c["test (4)"] != ConclusionSuccess {
		t.Errorf("jobs = %v", c)
	}
}

// A matrix can use the outputs of the jobs its job needs: it's made when
// they've finished.
func TestMatrixFromNeeds(t *testing.T) {
	svc, _, dir := testService(t, map[string]string{"ci.yml": `
on: push
jobs:
  plan:
    runs-on: x
    steps: [{run: echo}]
  build:
    needs: plan
    runs-on: x
    strategy:
      matrix:
        target: ["${{ needs.plan.outputs.v }}", other]
    steps: [{run: echo}]
`})
	runs, err := svc.Start(RunRequest{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	events := waitRun(t, svc, runs[0].ID)
	if got := jobIDs(svc, runs[0].ID); !slices.Equal(got, []string{"plan", "build (plan-out)", "build (other)"}) {
		t.Errorf("jobs = %q", got)
	}
	if !slices.ContainsFunc(events, func(e Event) bool { return e.Job == "build" && e.Text == "The matrix makes 2 jobs." }) {
		t.Errorf("no event says what the matrix made: %+v", events)
	}
}

// A matrix that can't be made fails its job, saying why.
func TestMatrixError(t *testing.T) {
	svc, _, dir := testService(t, map[string]string{"ci.yml": `
on: push
jobs:
  test:
    runs-on: x
    strategy: {matrix: {os: []}}
    steps: [{run: echo}]
`})
	runs, err := svc.Start(RunRequest{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	events := waitRun(t, svc, runs[0].ID)
	if c := jobConclusions(svc, runs[0].ID); c["test"] != ConclusionFailure {
		t.Errorf("jobs = %v", c)
	}
	if !slices.ContainsFunc(events, func(e Event) bool { return e.Text == "jobs.test.strategy: matrix.os has no values" }) {
		t.Errorf("events = %+v", events)
	}
}
