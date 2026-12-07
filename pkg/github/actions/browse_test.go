package actions

import (
	"strings"
	"testing"
)

// The Run a workflow dialog reads a repository's workflows: each one's
// events, its workflow_dispatch inputs in file order, and why github-local
// can't run it, if it can't.
func TestListWorkflows(t *testing.T) {
	_, _, dir := testService(t, map[string]string{
		"ci.yml": "name: CI\non: [push, pull_request]\njobs:\n  a:\n    runs-on: x\n    steps: [{run: echo}]\n",
		"deploy.yml": "name: Deploy\non:\n  workflow_dispatch:\n    inputs:\n      environment: {type: choice, required: true, options: [staging, production]}\n" +
			"      dry_run: {type: boolean, default: true}\n      version: {description: A tag}\njobs:\n  a:\n    runs-on: x\n    steps: [{run: echo}]\n",
		"compat.yml": "on: workflow_dispatch\njobs:\n  node:\n    runs-on: x\n    strategy: {matrix: {v: [1, 2]}}\n    steps: [{run: echo}]\n",
	})
	got, err := ListWorkflows(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Branch != "main" || !strings.HasPrefix(got.Repository, "local/") || len(got.Workflows) != 3 {
		t.Fatalf("got %+v", got)
	}
	by := map[string]WorkflowSummary{}
	for _, w := range got.Workflows {
		by[w.Path] = w
	}
	if ev := by[".github/workflows/ci.yml"].Events; strings.Join(ev, ",") != "pull_request,push" {
		t.Errorf("ci events = %v", ev)
	}
	var names []string
	for _, i := range by[".github/workflows/deploy.yml"].Inputs {
		names = append(names, i.Name)
	}
	if strings.Join(names, ",") != "environment,dry_run,version" {
		t.Errorf("deploy inputs = %v, want file order", names)
	}
	if in := by[".github/workflows/deploy.yml"].Inputs[0]; in.Type != "choice" || !in.Required || len(in.Options) != 2 {
		t.Errorf("environment = %+v", in)
	}
	if u := by[".github/workflows/compat.yml"].Unsupported; u != "github-local can't run strategy and matrix yet (jobs.node)" {
		t.Errorf("compat unsupported = %q", u)
	}
	if u := by[".github/workflows/ci.yml"].Unsupported; u != "" {
		t.Errorf("ci unsupported = %q", u)
	}

	if _, err := ListWorkflows(t.TempDir()); err == nil || !strings.HasSuffix(err.Error(), "isn't a git repository") {
		t.Errorf("not a repository: err = %v", err)
	}
}

// Repositories lists each working tree once, the one run most recently
// first, with its run count; each run keeps the request that re-runs it.
func TestRepositoriesAndRerun(t *testing.T) {
	ci := "on: push\njobs:\n  a:\n    runs-on: x\n    steps: [{run: echo}]\n"
	svc, _, shop := testService(t, map[string]string{"ci.yml": ci})
	_, _, api := testService(t, map[string]string{"ci.yml": ci})
	start := func(dir string) *Run {
		t.Helper()
		runs, err := svc.Start(RunRequest{Dir: dir})
		if err != nil {
			t.Fatal(err)
		}
		waitRun(t, svc, runs[0].ID)
		return runs[0]
	}
	if repos := svc.Repositories(); repos == nil || len(repos) != 0 {
		t.Fatalf("no runs yet: repositories = %#v, want an empty list", repos)
	}
	first := start(shop)
	start(shop)
	start(api)
	repos := svc.Repositories()
	if len(repos) != 2 || repos[0].Dir != api || repos[0].Runs != 1 || repos[1].Dir != shop || repos[1].Runs != 2 {
		t.Fatalf("repositories = %+v", repos)
	}

	req := svc.snapshot(svc.Get(first.ID)).Request
	if req.Dir != shop || req.Ref != "refs/heads/main" || req.SHA == "" || req.Workflow != ".github/workflows/ci.yml" {
		t.Fatalf("request = %+v", req)
	}
	again, err := svc.Start(req)
	if err != nil || len(again) != 1 || again[0].SHA != first.SHA {
		t.Fatalf("re-run: %v %+v", err, again)
	}
	waitRun(t, svc, again[0].ID)
}
