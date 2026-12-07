package expr

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func env() Env {
	matrix, _ := ParseJSON(`{"os": "ubuntu-latest", "node": 20, "experimental": false, "tags": ["a", "b"]}`)
	return Env{Contexts: map[string]any{
		"matrix": matrix,
		"github": map[string]any{"ref": "refs/heads/main", "event_name": "push"},
		"needs": map[string]any{
			"build": map[string]any{"result": "success", "outputs": map[string]any{"versions": `["18","20"]`, "list": `{"os":["a","b"]}`}},
			"lint":  map[string]any{"result": "failure", "outputs": map[string]any{}},
		},
		"inputs": map[string]any{"count": "3"},
	}}
}

func TestEval(t *testing.T) {
	for _, c := range []struct {
		expr string
		want any
	}{
		{"matrix.os", "ubuntu-latest"},
		{"MATRIX.OS", "ubuntu-latest"},
		{"matrix['node']", 20.0},
		{"matrix.tags[1]", "b"},
		{"matrix.missing", nil},
		{"matrix.tags[5]", nil},
		{"needs.build.outputs.versions", `["18","20"]`},
		{"fromJSON(needs.build.outputs.versions)[0]", "18"},
		{"fromJSON(needs.build.outputs.list).os[1]", "b"},
		{"github.ref == 'REFS/HEADS/MAIN'", true},
		{"github.ref != 'refs/heads/main'", false},
		{"matrix.node == '20'", true},
		{"matrix.node > 18 && matrix.node <= 20", true},
		{"inputs.count < 10", true},
		{"'abc' < 'ABD'", true},
		{"null == 0", true},
		{"true == 1", true},
		{"'' == 0", true},
		{"'x' == 0", false},
		{"matrix == matrix", true}, // the same object: GitHub compares objects by reference
		{"fromJSON('{}') == fromJSON('{}')", false},
		{"!matrix.experimental", true},
		{"matrix.experimental || 'fallback'", "fallback"},
		{"matrix.os && 'yes'", "yes"},
		{"matrix.missing && fromJSON('not json')", nil},
		{"(1 == 1) && !(2 < 1)", true},
		{"-1 < 0", true},
		{"0x10 == 16", true},
		{"1.5e1", 15.0},
		{"'it''s'", "it's"},
		{"contains(matrix.tags, 'A')", true},
		{"contains('Hello world', 'WORLD')", true},
		{"startsWith(github.ref, 'refs/heads/')", true},
		{"endsWith(github.ref, '/MAIN')", true},
		{"format('{0} on {1} {{x}}', matrix.os, matrix.node)", "ubuntu-latest on 20 {x}"},
		{"join(matrix.tags, ', ')", "a, b"},
		{"join(matrix.tags)", "a,b"},
		{"toJSON(matrix.tags)", "[\n  \"a\",\n  \"b\"\n]"},
		{"needs.*.result", []any{"success", "failure"}},
		{"contains(needs.*.result, 'failure')", true},
	} {
		got, err := Eval(c.expr, env())
		if err != nil {
			t.Errorf("%s: %v", c.expr, err)
			continue
		}
		g, _ := json.Marshal(got)
		w, _ := json.Marshal(c.want)
		if string(g) != string(w) {
			t.Errorf("%s = %s, want %s", c.expr, g, w)
		}
	}
}

func TestEvalErrors(t *testing.T) {
	for expr, want := range map[string]string{
		"nope.x":           "Unrecognized named-value: 'nope'",
		"frobnicate(1)":    "Unrecognized function: 'frobnicate'",
		"success()":        "isn't allowed here",
		"hashFiles('x')":   "hashFiles",
		"fromJSON('{bad')": "fromJSON",
		"matrix.os ==":     "ends too early",
		"'open":            "unclosed string",
		"format('{1}', 1)": "no argument",
		"matrix.os )":      "unexpected",
	} {
		_, err := Eval(expr, env())
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", expr, err, want)
		}
	}
}

func TestStatusFunctions(t *testing.T) {
	e := env()
	e.Status = func(name string) bool { return name == "failure" || name == "always" }
	for expr, want := range map[string]bool{"failure()": true, "success()": false, "always() && github.event_name == 'push'": true} {
		got, err := Eval(expr, e)
		if err != nil || got != want {
			t.Errorf("%s = %v, %v; want %v", expr, got, err, want)
		}
	}
}

func TestString(t *testing.T) {
	for _, c := range []struct {
		v    any
		want string
	}{{nil, ""}, {true, "true"}, {20.0, "20"}, {1.5, "1.5"}, {"x", "x"}, {[]any{}, "Array"}, {NewObject(), "Object"}} {
		if got := String(c.v); got != c.want {
			t.Errorf("String(%v) = %q, want %q", c.v, got, c.want)
		}
	}
	if !math.IsNaN(number("x")) || Truthy(math.NaN()) || Truthy("") || !Truthy("0") {
		t.Error("NaN and truthiness")
	}
}

func TestObjectKeepsOrder(t *testing.T) {
	v, err := ParseJSON(`{"zeta": 1, "alpha": {"b": 2, "a": 3}}`)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(v)
	if string(data) != `{"zeta":1,"alpha":{"b":2,"a":3}}` {
		t.Errorf("round trip = %s", data)
	}
	var o Object
	if err := json.Unmarshal(data, &o); err != nil || strings.Join(o.Keys(), ",") != "zeta,alpha" {
		t.Errorf("unmarshal: %v %v", err, o.Keys())
	}
	o.Set("ZETA", 9)
	o.Delete("Alpha")
	if got, _ := o.Get("zeta"); got != 9 || o.Len() != 1 {
		t.Errorf("set and delete: %v %v", o.Keys(), got)
	}
}
