package actions

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// Finished runs are saved, with their log lines, and a new service over the
// same directory has them and numbers new runs after them.
func TestRunsAreKeptAcrossRestarts(t *testing.T) {
	runsDir := t.TempDir()
	ci := "on: push\njobs:\n  a:\n    runs-on: x\n    steps: [{run: echo}]\n"
	svc, _, dir := testService(t, map[string]string{"ci.yml": ci}, func(o *Options) { o.RunsDir = runsDir })
	runs, err := svc.Start(RunRequest{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	before := waitRun(t, svc, runs[0].ID)
	svc.Close()

	again, _, _ := testService(t, map[string]string{"ci.yml": ci}, func(o *Options) { o.RunsDir = runsDir })
	r := again.Get(runs[0].ID)
	if r == nil {
		t.Fatal("the run is gone after a restart")
	}
	got := again.snapshot(r)
	if got.Conclusion != ConclusionSuccess || got.Request.Dir != dir || len(got.Jobs) != 1 || got.Jobs[0].Conclusion != ConclusionSuccess {
		t.Errorf("run = %+v", got)
	}
	if after := waitRun(t, again, r.ID); len(after) != len(before) {
		t.Errorf("events after a restart: %d, want %d", len(after), len(before))
	}
	if repos := again.Repositories(); len(repos) != 1 || repos[0].Dir != dir {
		t.Errorf("repositories = %+v", repos)
	}
	next, err := again.Start(RunRequest{Dir: dir})
	if err != nil || next[0].ID != r.ID+1 {
		t.Fatalf("next run: %v %+v", err, next)
	}
	waitRun(t, again, next[0].ID)
}

// A run saved before it finished (github-local died) comes back cancelled,
// saying why.
func TestAnUnfinishedRunIsCancelledAtStart(t *testing.T) {
	runsDir := t.TempDir()
	started := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	run := &Run{ID: 7, Name: "CI", Status: StatusInProgress, CreatedAt: started, Jobs: []*Job{
		{ID: "a", Status: StatusCompleted, Conclusion: ConclusionSuccess},
		{ID: "b", Status: StatusInProgress, StartedAt: &started},
	}}
	data, _ := json.Marshal(savedRun{Run: run, Events: []Event{{Type: "line", Job: "b", Text: "half way"}}})
	os.WriteFile(filepath.Join(runsDir, "7.json"), data, 0o644)
	os.WriteFile(filepath.Join(runsDir, "notes.json"), []byte("not a run"), 0o644)

	svc, _, _ := testService(t, nil, func(o *Options) { o.RunsDir = runsDir })
	got := svc.snapshot(svc.Get(7))
	if got.Status != StatusCompleted || got.Conclusion != ConclusionCancelled || got.Jobs[1].Conclusion != ConclusionCancelled || got.Jobs[0].Conclusion != ConclusionSuccess {
		t.Fatalf("run = %+v", got)
	}
	events := waitRun(t, svc, 7)
	if !slices.ContainsFunc(events, func(e Event) bool { return e.Job == "b" && e.Text == "github-local stopped before this job finished." }) {
		t.Errorf("events = %+v", events)
	}
	var saved savedRun
	data, _ = os.ReadFile(filepath.Join(runsDir, "7.json"))
	if json.Unmarshal(data, &saved) != nil || saved.Run.Conclusion != ConclusionCancelled {
		t.Errorf("the cancelled run wasn't saved again: %s", data)
	}
}

// Only the newest KeepRuns finished runs are kept, in memory and on disk.
func TestOldRunsArePruned(t *testing.T) {
	runsDir := t.TempDir()
	svc, _, dir := testService(t, map[string]string{"ci.yml": "on: push\njobs:\n  a:\n    runs-on: x\n    steps: [{run: echo}]\n"},
		func(o *Options) { o.RunsDir, o.KeepRuns = runsDir, 2 })
	for range 3 {
		runs, err := svc.Start(RunRequest{Dir: dir})
		if err != nil {
			t.Fatal(err)
		}
		waitRun(t, svc, runs[0].ID)
	}
	if svc.Get(1) != nil || svc.Get(2) == nil || svc.Get(3) == nil {
		t.Errorf("kept runs: 1 %v, 2 %v, 3 %v; want 2 and 3", svc.Get(1) != nil, svc.Get(2) != nil, svc.Get(3) != nil)
	}
	files, _ := filepath.Glob(filepath.Join(runsDir, "*.json"))
	if len(files) != 2 {
		t.Errorf("files = %v, want 2.json and 3.json", files)
	}
}
