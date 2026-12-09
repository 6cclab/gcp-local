package workflow

import (
	"encoding/json"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/6cclab/stackyard/pkg/github/expr"
)

func strategy(t *testing.T, src string, env expr.Env) (*Strategy, error) {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
		t.Fatal(err)
	}
	return EvalStrategy(&doc, env)
}

func legs(s *Strategy) string {
	var out []string
	for _, l := range s.Legs {
		data, _ := json.Marshal(l)
		out = append(out, string(data))
	}
	return strings.Join(out, "\n")
}

// GitHub's own example (docs: "Running variations of jobs in a workflow",
// Expanding or adding matrix configurations).
func TestExpandIncludeAsGitHubDocuments(t *testing.T) {
	s, err := strategy(t, `
matrix:
  fruit: [apple, pear]
  animal: [cat, dog]
  include:
    - color: green
    - color: pink
      animal: cat
    - fruit: apple
      shape: circle
    - fruit: banana
    - fruit: banana
      animal: cat
`, expr.Env{})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"fruit":"apple","animal":"cat","color":"pink","shape":"circle"}
{"fruit":"apple","animal":"dog","color":"green","shape":"circle"}
{"fruit":"pear","animal":"cat","color":"pink"}
{"fruit":"pear","animal":"dog","color":"green"}
{"fruit":"banana"}
{"fruit":"banana","animal":"cat"}`
	if got := legs(s); got != want {
		t.Errorf("legs:\n%s\nwant:\n%s", got, want)
	}
	if !s.FailFast || s.MaxParallel != 0 {
		t.Errorf("defaults: fail-fast %v, max-parallel %d", s.FailFast, s.MaxParallel)
	}
}

// An exclude entry removes every combination it matches in part, before
// include adds any back.
func TestExpandExclude(t *testing.T) {
	s, err := strategy(t, `
fail-fast: false
max-parallel: 2
matrix:
  os: [ubuntu-latest, windows-latest]
  version: [12, 14, 16]
  environment: [staging, production]
  exclude:
    - os: windows-latest
      version: 16
  include:
    - os: windows-latest
      version: 16
      environment: staging
`, expr.Env{})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Legs) != 11 || s.FailFast || s.MaxParallel != 2 {
		t.Fatalf("%d legs, fail-fast %v, max-parallel %d; want 11 (12 − 2 + 1), false, 2:\n%s", len(s.Legs), s.FailFast, s.MaxParallel, legs(s))
	}
	if last, _ := json.Marshal(s.Legs[10]); string(last) != `{"os":"windows-latest","version":16,"environment":"staging"}` {
		t.Errorf("the included leg = %s", last)
	}
	if got := LegValues(s.Legs[0]); got != "ubuntu-latest, 12, staging" {
		t.Errorf("first leg's values = %q", got)
	}
}

// A matrix can come from an expression, like another job's output.
func TestExpandFromJSON(t *testing.T) {
	env := expr.Env{Contexts: map[string]any{"needs": map[string]any{
		"plan": map[string]any{"outputs": map[string]any{"matrix": `{"include":[{"project":"api","dir":"svc/api"},{"project":"web","dir":"web"}]}`, "nodes": `[18, 20]`}},
	}}}
	s, err := strategy(t, "matrix: ${{ fromJSON(needs.plan.outputs.matrix) }}", env)
	if err != nil {
		t.Fatal(err)
	}
	if got := legs(s); got != `{"project":"api","dir":"svc/api"}`+"\n"+`{"project":"web","dir":"web"}` {
		t.Errorf("legs = %s", got)
	}
	s, err = strategy(t, "matrix:\n  node: ${{ fromJSON(needs.plan.outputs.nodes) }}\n  os: [linux]", env)
	if err != nil || legs(s) != `{"node":18,"os":"linux"}`+"\n"+`{"node":20,"os":"linux"}` {
		t.Errorf("a vector from JSON: %v\n%s", err, legs(s))
	}
}

func TestExpandErrors(t *testing.T) {
	big := "matrix:\n  a: [1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17]\n  b: [1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17]\n"
	for src, want := range map[string]string{
		"matrix:\n  os: []":    "matrix.os has no values",
		"matrix:\n  os: linux": "matrix.os is linux, not a list",
		"matrix: {}":           "the matrix has no values",
		"matrix:\n  os: [a]\n  exclude: [{os: a}]": "leaves no jobs",
		"matrix:\n  include: [x]":                  "not a mapping",
		"max-parallel: none\nmatrix: {os: [a]}":    "max-parallel",
		"matrix: ${{ fromJSON('[1]') }}":           "not a mapping",
		big:                                        "more than 256 jobs",
	} {
		_, err := strategy(t, src, expr.Env{})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", src, err, want)
		}
	}
}

func TestStrategyWithoutMatrix(t *testing.T) {
	s, err := strategy(t, "fail-fast: false", expr.Env{})
	if err != nil || s.Legs != nil || s.FailFast {
		t.Errorf("%+v %v", s, err)
	}
}
