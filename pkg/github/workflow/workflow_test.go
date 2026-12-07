package workflow

import (
	"slices"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	wf, err := Parse(".github/workflows/ci.yml", []byte(`
name: CI
on:
  push:
    branches: [main]
  workflow_dispatch:
    inputs:
      level:
        description: How loud
        default: info
        type: choice
        options: [info, debug]
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - run: echo build
  test:
    name: Unit tests
    needs: build
    if: ${{ github.ref == 'refs/heads/main' }}
    runs-on: [self-hosted, linux]
    steps:
      - run: echo one
      - run: echo two
`))
	if err != nil {
		t.Fatal(err)
	}
	if wf.Name != "CI" {
		t.Errorf("name = %q", wf.Name)
	}
	if f := wf.On["push"]; f == nil || !slices.Equal(f.Branches, []string{"main"}) {
		t.Errorf("push filter = %+v", f)
	}
	if in := wf.On["workflow_dispatch"].Inputs["level"]; in.Default != "info" || !slices.Equal(in.Options, []string{"info", "debug"}) {
		t.Errorf("input = %+v", in)
	}
	if len(wf.Jobs) != 2 || wf.Jobs[0].ID != "build" || wf.Jobs[1].ID != "test" {
		t.Fatalf("jobs out of file order: %v", wf.Jobs)
	}
	test := wf.Job("test")
	if test.Name != "Unit tests" || !slices.Equal(test.Needs, []string{"build"}) || len(test.Steps) != 2 {
		t.Errorf("test job = %+v", test)
	}
	if test.If != "github.ref == 'refs/heads/main'" {
		t.Errorf("if = %q, want it without ${{ }}", test.If)
	}
	if !slices.Equal(test.RunsOn, []string{"self-hosted", "linux"}) {
		t.Errorf("runs-on = %v", test.RunsOn)
	}
	if wf.Job("build").Name != "build" {
		t.Errorf("a job without name: is named by its ID")
	}
}

func TestParseOnForms(t *testing.T) {
	for _, on := range []string{"on: push", "on: [push, pull_request]", "on:\n  push:"} {
		wf, err := Parse("w.yml", []byte(on+"\njobs:\n  a:\n    runs-on: x\n    steps: [{run: echo}]\n"))
		if err != nil {
			t.Fatalf("%q: %v", on, err)
		}
		if _, ok := wf.On["push"]; !ok {
			t.Errorf("%q: no push event in %v", on, wf.On)
		}
	}
}

func TestParseErrors(t *testing.T) {
	for name, tc := range map[string]struct{ yaml, want string }{
		"no on":         {"jobs:\n  a:\n    runs-on: x\n    steps: [{run: echo}]\n", "no on: events"},
		"no jobs":       {"on: push\n", "no jobs"},
		"no steps":      {"on: push\njobs:\n  a:\n    runs-on: x\n", "jobs.a: no steps"},
		"no runs-on":    {"on: push\njobs:\n  a:\n    steps: [{run: echo}]\n", "jobs.a: no runs-on"},
		"unknown needs": {"on: push\njobs:\n  a:\n    needs: b\n    runs-on: x\n    steps: [{run: echo}]\n", "jobs.a needs b, which isn't a job here"},
	} {
		_, err := Parse("w.yml", []byte(tc.yaml))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

func TestTriggered(t *testing.T) {
	wf, err := Parse("w.yml", []byte(`
on:
  push:
    branches: ['main', 'release/**', '!release/old']
    tags: ['v*']
    paths-ignore: ['docs/**']
  workflow_dispatch:
jobs:
  a:
    runs-on: x
    steps: [{run: echo}]
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		ev   Event
		want bool
	}{
		{Event{Name: "push", Ref: "refs/heads/main"}, true},
		{Event{Name: "push", Ref: "refs/heads/feature"}, false},
		{Event{Name: "push", Ref: "refs/heads/release/1/2"}, true},
		{Event{Name: "push", Ref: "refs/heads/release/old"}, false},
		{Event{Name: "push", Ref: "refs/tags/v1.2"}, true},
		{Event{Name: "push", Ref: "refs/tags/x1"}, false},
		{Event{Name: "push", Ref: "refs/heads/main", Paths: []string{"docs/a.md"}}, false},
		{Event{Name: "push", Ref: "refs/heads/main", Paths: []string{"docs/a.md", "main.go"}}, true},
		{Event{Name: "workflow_dispatch", Ref: "refs/heads/anything"}, true},
		{Event{Name: "pull_request", Ref: "refs/heads/main"}, false},
	} {
		if got := wf.Triggered(tc.ev); got != tc.want {
			t.Errorf("%+v: triggered = %v, want %v", tc.ev, got, tc.want)
		}
	}
}

func TestTriggeredOnlyTags(t *testing.T) {
	wf, err := Parse("w.yml", []byte("on:\n  push:\n    tags: ['v*']\njobs:\n  a:\n    runs-on: x\n    steps: [{run: echo}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if wf.Triggered(Event{Name: "push", Ref: "refs/heads/main"}) {
		t.Error("a workflow that lists only tags ran for a branch push")
	}
}

func TestGlob(t *testing.T) {
	for _, tc := range []struct {
		pattern, s string
		want       bool
	}{
		{"main", "main", true},
		{"feature/*", "feature/a", true},
		{"feature/*", "feature/a/b", false},
		{"feature/**", "feature/a/b", true},
		{"v?", "v1", true},
		{"v?", "v10", false},
		{"v[12]", "v2", true},
		{"v[12]", "v3", false},
		{"v1.0", "v1x0", false}, // . is literal
		{"**.js", "src/app.js", true},
	} {
		if got := Glob(tc.pattern, tc.s); got != tc.want {
			t.Errorf("Glob(%q, %q) = %v, want %v", tc.pattern, tc.s, got, tc.want)
		}
	}
}
