package actions

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// waitEvent follows a run's events until one matches, and returns them all.
func waitEvent(t *testing.T, svc *Service, id int64, match func(Event) bool) []Event {
	t.Helper()
	var all []Event
	for {
		events, done, err := svc.Events(context.Background(), id, len(all))
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, events...)
		if slices.ContainsFunc(events, match) {
			return all
		}
		if done {
			t.Fatalf("the run finished without the event; events: %+v", all)
		}
	}
}

func jobStarted(job string) func(Event) bool {
	return func(e Event) bool { return e.Type == "job" && e.Job == job && e.Status == StatusInProgress }
}

// Cancelling a run tells a running job's runner to cancel it, and the jobs
// that haven't started never do.
func TestCancelRun(t *testing.T) {
	svc, _, dir := testService(t, map[string]string{
		"ci.yml": "on: push\njobs:\n  a:\n    runs-on: x\n    steps: [{run: wait for cancel}]\n  b:\n    needs: a\n    runs-on: x\n    steps: [{run: echo}]\n",
	}, func(o *Options) { o.PollWait = 10 * time.Millisecond }) // an empty poll answers fast, so a missing cancellation fails in polls
	runs, err := svc.Start(RunRequest{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	id := runs[0].ID
	waitEvent(t, svc, id, jobStarted("a"))
	got, err := svc.Cancel(id)
	if err != nil || !got.Cancelling || got.Status == StatusCompleted {
		t.Fatalf("cancel: %v %+v", err, got)
	}
	waitRun(t, svc, id)
	run := svc.snapshot(svc.Get(id))
	if run.Conclusion != ConclusionCancelled || run.Cancelling {
		t.Errorf("run = %s, cancelling %v; want cancelled", run.Conclusion, run.Cancelling)
	}
	if c := jobConclusions(svc, id); c["a"] != ConclusionCancelled || c["b"] != ConclusionCancelled {
		t.Errorf("jobs = %v, want both cancelled", c)
	}
	if steps := run.Jobs[0].Steps; len(steps) != 1 || steps[0].Conclusion != ConclusionCancelled {
		t.Errorf("a's steps = %+v, want its step cancelled by its runner", steps)
	}
	if _, err := svc.Cancel(id); !errors.Is(err, errFinished) {
		t.Errorf("cancel a finished run: err = %v", err)
	}
	if _, err := svc.Cancel(99); !errors.Is(err, errNoRun) {
		t.Errorf("cancel no run: err = %v", err)
	}
}

// A runner that doesn't finish cancelling in time has its container
// stopped.
func TestCancelStopsARunnerThatDoesntAnswer(t *testing.T) {
	svc, _, dir := testService(t, map[string]string{
		"ci.yml": "on: push\njobs:\n  a:\n    runs-on: x\n    steps: [{run: hang}]\n",
	}, func(o *Options) { o.CancelGrace = time.Millisecond })
	runs, err := svc.Start(RunRequest{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	id := runs[0].ID
	waitEvent(t, svc, id, jobStarted("a"))
	if _, err := svc.Cancel(id); err != nil {
		t.Fatal(err)
	}
	events := waitRun(t, svc, id)
	if c := jobConclusions(svc, id); c["a"] != ConclusionCancelled {
		t.Errorf("a = %s, want cancelled", c["a"])
	}
	if !slices.ContainsFunc(events, func(e Event) bool { return strings.Contains(e.Text, "its runner was stopped") }) {
		t.Errorf("no line says the runner was stopped: %+v", events)
	}
	if slices.ContainsFunc(events, func(e Event) bool { return strings.HasPrefix(e.Text, "runner: ") }) {
		t.Errorf("a cancelled job shows the runner's output as if it had crashed: %+v", events)
	}
}
