package github

// The end-to-end test builds github-local, starts it, and runs a workflow
// on GitHub's runner in Docker. It needs Docker, pulls the runner image
// (about 1.8 GB) the first time, and downloads actions/checkout from
// github.com, so it runs only with STACKYARD_DOCKER_TESTS=1. Waiting on
// another process is real time; the deadlines are backstops, not
// assertions.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/6cclab/stackyard/pkg/github/actions"
	"github.com/6cclab/stackyard/pkg/github/githublocal"
	"github.com/6cclab/stackyard/pkg/local"
)

// buildCloud builds the stackyard binary into dir and writes next to it a
// wrapper named after this cloud's old command, so tests run
// `<wrapper> start` for `stackyard github start`. The wrapper execs, so
// signals and the pid are stackyard's own.
func buildCloud(dir string) (string, error) {
	bin := filepath.Join(dir, "stackyard")
	if out, err := exec.Command("go", "build", "-o", bin, "..").CombinedOutput(); err != nil {
		return "", fmt.Errorf("%w\n%s", err, out)
	}
	wrapper := filepath.Join(dir, "github-local")
	script := "#!/bin/sh\nexec '" + bin + "' github \"$@\"\n"
	return wrapper, os.WriteFile(wrapper, []byte(script), 0o755)
}

func TestRunOnGitHubsRunner(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("runs GitHub's runner in Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	dir := t.TempDir()
	bin, err := buildCloud(dir)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	home := filepath.Join(dir, "home")
	env := append(os.Environ(), "GITHUB_LOCAL_HOME="+home, "GITHUB_LOCAL_PORT=0")

	start := exec.Command(bin, "start")
	start.Env = env
	var startOut bytes.Buffer
	start.Stdout, start.Stderr = &startOut, &startOut
	if err := start.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	go func() { start.Wait(); close(stopped) }()
	t.Cleanup(func() {
		start.Process.Signal(os.Interrupt)
		select {
		case <-stopped:
		case <-time.After(60 * time.Second):
			start.Process.Kill()
			t.Errorf("github-local didn't stop; output:\n%s", startOut.String())
		}
	})
	deadline := time.Now().Add(60 * time.Second)
	for {
		rs, _ := local.ReadRunState(filepath.Join(home, "github-local.pid"))
		if rs != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("github-local didn't start; output:\n%s", startOut.String())
		}
		time.Sleep(50 * time.Millisecond)
	}

	repo := filepath.Join(dir, "repo")
	os.MkdirAll(filepath.Join(repo, ".github/workflows"), 0o755)
	os.WriteFile(filepath.Join(repo, ".github/workflows/ci.yml"), []byte(`
name: CI
on: push
env:
  GREETING: hello
jobs:
  build:
    runs-on: ubuntu-latest
    outputs:
      version: ${{ steps.v.outputs.version }}
    steps:
      - run: echo "$GREETING from ${{ github.repository }}"
      - id: v
        run: echo "version=1.2.3" >> "$GITHUB_OUTPUT"
  test:
    needs: build
    runs-on: ubuntu-latest
    steps:
      - run: echo "testing ${{ needs.build.outputs.version }}"
  checkout:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - run: cat notes.txt
      - id: greet
        uses: ./.github/actions/greet
        with:
          who: github-local
      - run: echo "${{ steps.greet.outputs.said }}"
  broken:
    runs-on: ubuntu-latest
    steps:
      - run: exit 3
  versions:
    runs-on: ${{ matrix.os }}
    strategy:
      matrix:
        os: [ubuntu-latest]
        node: [18, 20]
    steps:
      - run: echo "node ${{ matrix.node }}, job ${{ strategy.job-index }} of ${{ strategy.job-total }}"
`), 0o644)
	// Started by hand, to cancel while its first step runs.
	os.WriteFile(filepath.Join(repo, ".github/workflows/slow.yml"), []byte(`
name: Slow
on: workflow_dispatch
jobs:
  slow:
    runs-on: ubuntu-latest
    steps:
      - name: Wait
        run: echo waiting && sleep 300
      - name: Clean up
        if: always()
        run: echo "cleaned up"
`), 0o644)
	os.WriteFile(filepath.Join(repo, "notes.txt"), []byte("checked out from the local repository\n"), 0o644)
	os.MkdirAll(filepath.Join(repo, ".github/actions/greet"), 0o755)
	os.WriteFile(filepath.Join(repo, ".github/actions/greet/action.yml"), []byte(`
name: Greet
inputs:
  who: {required: true}
outputs:
  said: {value: "${{ steps.say.outputs.said }}"}
runs:
  using: composite
  steps:
    - id: say
      shell: bash
      run: echo "said=hello ${{ inputs.who }}" >> "$GITHUB_OUTPUT"
`), 0o644)
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"}, {"remote", "add", "origin", "git@github.com:acme/demo.git"},
		{"add", "-A"}, {"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qm", "x"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	run := exec.Command(bin, "run", repo)
	run.Env = env
	out, err := run.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Errorf("run: %v, want exit status 1 (one job fails)", err)
	}
	for _, want := range []string{
		"[build] hello from acme/demo",
		"[test] testing 1.2.3",
		"[broken] Error: Process completed with exit code 3.",
		"[checkout] checked out from the local repository",
		"[checkout] hello github-local",
		"[checkout] Job succeeded",
		"[build] Job succeeded",
		"[broken] Job failed",
		"[versions (ubuntu-latest, 18)] node 18, job 0 of 2",
		"[versions (ubuntu-latest, 20)] node 20, job 1 of 2",
		"[versions (ubuntu-latest, 20)] Job succeeded",
		"Run 1 failed",
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("run output lacks %q:\n%s", want, out)
		}
	}

	cancelOnTheRunner(t, home, repo)
}

// cancelOnTheRunner cancels a run while its step sleeps: the runner stops
// the step, still runs the if: always() step, and reports the job
// cancelled, well before github-local would stop its container.
func cancelOnTheRunner(t *testing.T, home, repo string) {
	t.Helper()
	rs, _ := local.ReadRunState(filepath.Join(home, "github-local.pid"))
	api := rs.URL(githublocal.ServerService) + githublocal.ConsolePrefix + "api/v1/"
	body, _ := json.Marshal(map[string]any{"dir": repo, "event": "workflow_dispatch", "workflow": "slow.yml"})
	res, err := http.Post(api+"runs", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	var started struct{ Runs []actions.Run }
	json.NewDecoder(res.Body).Decode(&started)
	res.Body.Close()
	if res.StatusCode != http.StatusCreated || len(started.Runs) != 1 {
		t.Fatalf("start: %d %+v", res.StatusCode, started)
	}
	id := started.Runs[0].ID

	events, err := http.Get(fmt.Sprintf("%sruns/%d/events", api, id))
	if err != nil {
		t.Fatal(err)
	}
	defer events.Body.Close()
	lines := bufio.NewScanner(events.Body)
	var seen []actions.Event
	next := func() bool {
		if !lines.Scan() {
			return false
		}
		var e actions.Event
		json.Unmarshal(lines.Bytes(), &e)
		seen = append(seen, e)
		return true
	}
	for next() {
		if e := seen[len(seen)-1]; e.Type == "line" && e.Step == "Wait" && strings.Contains(e.Text, "waiting") {
			break
		}
	}
	res, err = http.Post(fmt.Sprintf("%sruns/%d/cancel", api, id), "application/json", nil)
	if err != nil || res.StatusCode != http.StatusAccepted {
		t.Fatalf("cancel: %v %v", err, res)
	}
	res.Body.Close()
	cancelled := time.Now()
	for next() {
	}
	if took := time.Since(cancelled); took > 2*time.Minute {
		t.Errorf("the job took %s to cancel: the runner didn't handle the cancellation", took)
	}
	var cleanedUp, stopped bool
	for _, e := range seen {
		cleanedUp = cleanedUp || (e.Step == "Clean up" && strings.Contains(e.Text, "cleaned up"))
		stopped = stopped || strings.Contains(e.Text, "runner was stopped")
	}
	if !cleanedUp || stopped {
		t.Errorf("cleaned up %v, runner stopped %v; want the runner to cancel the job and run its if: always() step; events:\n%+v", cleanedUp, stopped, seen)
	}
	res, _ = http.Get(fmt.Sprintf("%sruns/%d", api, id))
	var run actions.Run
	json.NewDecoder(res.Body).Decode(&run)
	res.Body.Close()
	if run.Conclusion != actions.ConclusionCancelled || run.Jobs[0].Conclusion != actions.ConclusionCancelled {
		t.Errorf("run %s, job %s; want both cancelled", run.Conclusion, run.Jobs[0].Conclusion)
	}
	for _, st := range run.Jobs[0].Steps {
		if st.Name == "Wait" && st.Conclusion != actions.ConclusionCancelled {
			t.Errorf("Wait = %s, want cancelled", st.Conclusion)
		}
	}
}
