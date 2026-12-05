package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// sleeps records what a workflow slept and returns at once: the clock moves
// only by what the workflow asks.
type sleeps struct {
	mu  sync.Mutex
	now time.Time
	log []time.Duration
}

func (s *sleeps) Now() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now
}

func (s *sleeps) Sleep(_ context.Context, d time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log = append(s.log, d)
	s.now = s.now.Add(d)
	return nil
}

func runSource(t *testing.T, src string, arg any, env *Env) (any, error, *sleeps) {
	t.Helper()
	prog, err := Parse(src)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	clock := &sleeps{now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	if env == nil {
		env = &Env{}
	}
	env.Now, env.Sleep = clock.Now, clock.Sleep
	res, err := NewMachine(prog, env).Run(context.Background(), arg)
	return res, err, clock
}

func TestInterpreter(t *testing.T) {
	cases := []struct {
		name string
		src  string
		arg  any
		want string // the result as JSON
		err  string // a substring of the error's message, when the run fails
	}{
		{name: "assign and arithmetic", want: `7`, src: `
main:
  steps:
    - a:
        assign:
          - x: 2
          - y: ${x * 3 + 1}
    - r:
        return: ${y}`},
		{name: "division is a double, // an int, % the remainder", want: `[2.5,2,1,-3]`, src: `
- r:
    return:
      - ${5 / 2}
      - ${5 // 2}
      - ${5 % 2}
      - ${-3}`},
		{name: "string plus int is a TypeError", err: "TypeError", src: `
- a:
    assign:
      - s: ${"a" + 1}`},
		{name: "int and double stay apart", want: `[3.0,"3",3,true]`, src: `
- r:
    return:
      - ${double(3)}
      - ${string(3)}
      - ${int(3.9)}
      - ${1 == 1.0}`},
		{name: "switch and next make a loop", want: `5`, src: `
- init:
    assign: [{n: 0}]
- loop:
    switch:
      - condition: ${n < 5}
        steps:
          - inc:
              assign: [{n: "${n + 1}"}]
        next: loop
- done:
    return: ${n}`},
		{name: "for in with break and continue", want: `[1,3]`, src: `
- init:
    assign: [{out: []}]
- each:
    for:
      value: v
      in: [1, 2, 3, 4, 5]
      steps:
        - skip_even:
            switch:
              - condition: ${v % 2 == 0}
                next: continue
        - stop:
            switch:
              - condition: ${v > 3}
                next: break
        - add:
            assign: [{out: "${list.concat(out, v)}"}]
- done:
    return: ${out}`},
		{name: "for range is inclusive and has an index", want: `[0,1,2]`, src: `
- init:
    assign: [{out: []}]
- each:
    for:
      value: v
      index: i
      range: [10, 12]
      steps:
        - add:
            assign: [{out: "${list.concat(out, i)}"}]
- done:
    return: ${out}`},
		{name: "for over a map takes its keys", want: `"ab"`, src: `
- init:
    assign: [{s: ""}, {m: {b: 2, a: 1}}]
- each:
    for:
      value: k
      in: ${m}
      steps:
        - add:
            assign: [{s: "${s + k}"}]
- done:
    return: ${s}`},
		{name: "try catches a missing key", want: `["KeyError",true]`, src: `
- t:
    try:
      steps:
        - bad:
            assign: [{m: {}}, {v: "${m.nope}"}]
    except:
      as: e
      steps:
        - r:
            return:
              - ${e.tags[0]}
              - ${"KeyError" in e.tags}`},
		{name: "raise a string, catch it", want: `"boom"`, src: `
- t:
    try:
      raise: boom
    except:
      as: e
      return: ${e}`},
		{name: "raise a map keeps its fields", want: `{"code":7,"tags":["MyError"]}`, src: `
- t:
    try:
      raise:
        code: 7
        tags: [MyError]
    except:
      as: e
      return: ${e}`},
		{name: "an uncaught raise fails the run", err: "boom", src: `
- r:
    raise: boom`},
		{name: "subworkflow with params and a default", want: `[11,12]`, src: `
main:
  steps:
    - a:
        call: add
        args: {a: 1, b: 10}
        result: x
    - b:
        call: add
        args: {a: 2}
        result: y
    - r:
        return:
          - ${x}
          - ${y}
add:
  params: [a, b: 10]
  steps:
    - s:
        return: ${a + b}`},
		{name: "a missing subworkflow argument is a TypeError", err: "needs the argument \"b\"", src: `
main:
  steps:
    - a:
        call: add
        args: {a: 1}
add:
  params: [a, b]
  steps:
    - s:
        return: ${a + b}`},
		{name: "main takes the argument", arg: map[string]any{"name": "Ann"}, want: `"Hello Ann"`, src: `
main:
  params: [args]
  steps:
    - r:
        return: ${"Hello " + args.name}`},
		{name: "default() covers a missing key and null", want: `["x","y",1]`, src: `
- a:
    assign: [{m: {n: null, k: 1}}]
- r:
    return:
      - ${default(map.get(m, "missing"), "x")}
      - ${default(m.n, "y")}
      - ${default(m.k, 2)}`},
		{name: "in works on lists and maps", want: `[true,false,true,false]`, src: `
- a:
    assign: [{l: [1, 2]}, {m: {k: 1}}]
- r:
    return:
      - ${2 in l}
      - ${3 in l}
      - ${"k" in m}
      - ${"z" in m}`},
		{name: "and/or short-circuit", want: `[false,true]`, src: `
- a:
    assign: [{m: {}}]
- r:
    return:
      - ${false and m.nope}
      - ${true or m.nope}`},
		{name: "text, map and list helpers", want: `{"a":["a","b"],"b":"A-B","c":true,"d":"bc","e":2,"f":{"x":1,"y":2},"g":[1,2,3],"h":["k","l"]}`, src: `
- r:
    return:
      a: '${text.split("a,b", ",")}'
      b: '${text.to_upper(text.replace_all("a b", " ", "-"))}'
      c: '${text.match_regex("abc123", "[0-9]+")}'
      d: '${text.substring("abcd", 1, 3)}'
      e: '${len(text.find_all("xaxa", "a"))}'
      f: '${map.merge({"x": 1}, {"y": 2})}'
      g: '${list.concat([1, 2], 3)}'
      h: '${keys({"l": 1, "k": 2})}'`},
		{name: "json and base64", want: `["{\"a\":[1,2.5]}",{"a":[1,2.5]},"aGk=","hi"]`, src: `
- r:
    return:
      - '${json.encode_to_string({"a": [1, 2.5]})}'
      - '${json.decode(json.encode({"a": [1, 2.5]}))}'
      - '${base64.encode(text.encode("hi"))}'
      - '${text.decode(base64.decode("aGk="))}'`},
		{name: "time", want: `[1735689600.0,"2025-01-01T09:00:00.000000+09:00"]`, src: `
- r:
    return:
      - ${time.parse("2025-01-01T00:00:00Z")}
      - ${time.format(1735689600, "Asia/Tokyo")}`},
		{name: "sys.now follows the clock and sys.sleep moves it", want: `5.0`, src: `
- a:
    assign: [{t0: "${sys.now()}"}]
- s:
    call: sys.sleep
    args: {seconds: 5}
- r:
    return: ${sys.now() - t0}`},
		{name: "sys.get_env", want: `["p1","wf","fallback"]`, src: `
- r:
    return:
      - ${sys.get_env("GOOGLE_CLOUD_PROJECT_ID")}
      - ${sys.get_env("GOOGLE_CLOUD_WORKFLOW_ID")}
      - ${sys.get_env("NOPE", "fallback")}`},
		{name: "next: end stops main", want: `null`, src: `
- a:
    next: end
- r:
    return: 1`},
		{name: "an unknown connector says it isn't emulated", err: "isn't emulated", src: `
- c:
    call: googleapis.bigquery.v2.jobs.insert
    args: {projectId: p}`},
		{name: "a map member can be assigned in place", want: `{"a":{"b":[1,9]}}`, src: `
- a:
    assign:
      - m: {a: {b: [1, 2]}}
      - m.a.b[1]: 9
- r:
    return: ${m}`},
		{name: "assigning keeps copies apart", want: `[[1],[1,2]]`, src: `
- a:
    assign:
      - x: [1]
      - y: ${x}
- b:
    assign:
      - y: ${list.concat(y, 2)}
- r:
    return:
      - ${x}
      - ${y}`},
		{name: "list index out of range is an IndexError", err: "IndexError", src: `
- r:
    return: ${[1][3]}`},
		{name: "a variable that isn't defined is an error", err: "nope", src: `
- r:
    return: ${nope}`},
		{name: "a switch condition must be a bool", err: "true or false", src: `
- s:
    switch:
      - condition: 1
        next: end`},
		{name: "recursion stops at 20 levels", err: "RecursionError", src: `
main:
  steps:
    - r:
        call: again
again:
  steps:
    - r:
        call: again`},
		{name: "an endless loop stops at the step limit", err: "ResourceLimitError", src: `
- loop:
    next: loop`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := &Env{Vars: map[string]string{"GOOGLE_CLOUD_PROJECT_ID": "p1", "GOOGLE_CLOUD_WORKFLOW_ID": "wf"}}
			res, err, _ := runSource(t, tc.src, tc.arg, env)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("error = %v, want one with %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := jsonString(res); got != tc.want {
				t.Errorf("result = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestParseErrors(t *testing.T) {
	cases := []struct{ name, src, want string }{
		{"empty", "", "empty"},
		{"not yaml", "main: [", "valid YAML"},
		{"no main", "other:\n  steps:\n    - a: {return: 1}", "no main"},
		{"step does two things", "- a:\n    assign: [{x: 1}]\n    return: 1", "assign and return"},
		{"step does nothing", "- a: {}", "the step does nothing"},
		{"result without call", "- a:\n    return: 1\n    result: x", "result only goes with call"},
		{"unknown field", "- a:\n    nope: 1", `unknown field "nope"`},
		{"duplicate step", "- a: {return: 1}\n- a: {return: 2}", "used twice"},
		{"next to nowhere", "- a:\n    next: b", `no step has that name`},
		{"unknown function", "- a:\n    call: nope.nope", `"nope.nope" doesn't exist`},
		{"unknown function in an expression", "- a:\n    return: ${nope(1)}", `"nope" doesn't exist in an expression`},
		{"expression inside text", "- a:\n    return: \"Hello ${name}\"", "inside text"},
		{"bad expression", "- a:\n    return: ${1 +}", "is wrong"},
		{"unclosed string", "- a:\n    return: ${\"abc}", "isn't closed"},
		{"try alone", "- a:\n    try:\n      raise: x", "needs except or retry"},
		{"for needs in or range", "- a:\n    for:\n      value: v\n      steps:\n        - b: {return: 1}", "exactly one of in and range"},
		{"main with two params", "main:\n  params: [a, b]\n  steps:\n    - a: {return: 1}", "at most one parameter"},
		{"bad assign target", "- a:\n    assign: [{\"1x\": 1}]", "can't be assigned to"},
		{"parallel needs branches or for", "- a:\n    parallel:\n      shared: [x]", "exactly one of branches and for"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(tc.src)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want one with %q", err, tc.want)
			}
			if _, ok := err.(*SourceError); !ok {
				t.Errorf("error is a %T, want *SourceError", err)
			}
		})
	}
}

func TestParseJSONSource(t *testing.T) {
	src := `{"main": {"params": ["args"], "steps": [{"r": {"return": "${args.n * 2}"}}]}}`
	res, err, _ := runSource(t, src, map[string]any{"n": int64(4)}, nil)
	if err != nil || jsonString(res) != "8" {
		t.Fatalf("result %v, error %v", res, err)
	}
}

func TestHTTP(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/echo":
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"method": r.Method, "ct": r.Header.Get("Content-Type"),
				"q": r.URL.Query().Get("a"), "h": r.Header.Get("X-Test"), "body": string(body)})
		case "/flaky":
			if calls.Add(1) <= 2 {
				http.Error(w, "try later", http.StatusServiceUnavailable)
				return
			}
			w.Write([]byte("ok"))
		case "/boom":
			calls.Add(1)
			http.Error(w, "broken", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cases := []struct {
		name  string
		src   string
		want  string
		err   string
		slept []time.Duration
		calls int32
	}{
		{name: "post sends JSON and reads JSON", want: `{"body":"{\"n\":1}","ct":"application/json","h":"yes","method":"POST","q":"b"}`, src: `
- r:
    call: http.post
    args:
      url: ` + srv.URL + `/echo
      headers: {X-Test: "yes"}
      query: {a: b}
      body: {n: 1}
    result: res
- out:
    return: ${res.body}`},
		{name: "request takes the method", want: `"PATCH"`, src: `
- r:
    call: http.request
    args:
      method: patch
      url: ` + srv.URL + `/echo
    result: res
- out:
    return: ${res.body.method}`},
		{name: "an error status is an HttpError", want: `[404,["HttpError"],"HTTP server responded with error code 404"]`, src: `
- t:
    try:
      call: http.get
      args: {url: ` + srv.URL + `/nope}
    except:
      as: e
      return:
        - ${e.code}
        - ${e.tags}
        - ${e.message}`},
		{name: "default_retry retries a 503 with backoff", want: `"ok"`, slept: []time.Duration{time.Second, 1250 * time.Millisecond}, calls: 3, src: `
- t:
    try:
      call: http.get
      args: {url: ` + srv.URL + `/flaky}
      result: res
    retry: ${http.default_retry}
- out:
    return: ${res.body}`},
		{name: "a retry policy gives up after max_retries", err: "error code 503", slept: []time.Duration{time.Second}, calls: 2, src: `
- t:
    try:
      call: http.get
      args: {url: ` + srv.URL + `/flaky}
    retry:
      predicate: ${http.default_retry_predicate}
      max_retries: 1
      backoff: {initial_delay: 1, max_delay: 60, multiplier: 2}`},
		{name: "a 500 isn't retried by default_retry", err: "error code 500", calls: 1, src: `
- t:
    try:
      call: http.get
      args: {url: ` + srv.URL + `/boom}
    retry: ${http.default_retry}`},
		{name: "a subworkflow can be the predicate", err: "error code 500", slept: []time.Duration{500 * time.Millisecond, 500 * time.Millisecond}, calls: 3, src: `
main:
  steps:
    - t:
        try:
          call: http.get
          args: {url: ` + srv.URL + `/boom}
        retry:
          predicate: ${on_500}
          max_retries: 2
          backoff: {initial_delay: 0.5, max_delay: 0.5, multiplier: 1}
on_500:
  params: [e]
  steps:
    - r:
        return: ${e.code == 500}`},
		{name: "a refused connection is a ConnectionError", want: `["ConnectionError"]`, src: `
- t:
    try:
      call: http.get
      args: {url: http://127.0.0.1:1/}
    except:
      as: e
      return: ${e.tags}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls.Store(0)
			res, err, clock := runSource(t, tc.src, nil, nil)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("error = %v, want one with %q", err, tc.err)
				}
			} else if err != nil {
				t.Fatal(err)
			} else if got := jsonString(res); got != tc.want {
				t.Errorf("result = %s, want %s", got, tc.want)
			}
			if fmt.Sprint(clock.log) != fmt.Sprint(tc.slept) && !(len(clock.log) == 0 && len(tc.slept) == 0) {
				t.Errorf("slept %v, want %v", clock.log, tc.slept)
			}
			if tc.calls != 0 && calls.Load() != tc.calls {
				t.Errorf("server saw %d calls, want %d", calls.Load(), tc.calls)
			}
		})
	}
}

func TestParallel(t *testing.T) {
	t.Run("branches add to a shared variable", func(t *testing.T) {
		res, err, _ := runSource(t, `
- init:
    assign: [{total: 0}, {local: 1}]
- p:
    parallel:
      shared: [total]
      branches:
        - one:
            steps:
              - a: {assign: [{total: "${total + 1}"}, {local: 100}]}
        - two:
            steps:
              - a: {assign: [{total: "${total + 10}"}]}
- r:
    return:
      - ${total}
      - ${local}`, nil, nil)
		if err != nil || jsonString(res) != "[11,1]" {
			t.Fatalf("result %s, error %v: shared variables are the only ones branches write back", jsonString(res), err)
		}
	})
	t.Run("a for runs its iterations", func(t *testing.T) {
		res, err, _ := runSource(t, `
- init:
    assign: [{sum: 0}]
- p:
    parallel:
      shared: [sum]
      concurrency_limit: 2
      for:
        value: n
        in: [1, 2, 3, 4, 5, 6, 7, 8]
        steps:
          - a: {assign: [{sum: "${sum + n}"}]}
- r:
    return: ${sum}`, nil, nil)
		if err != nil || jsonString(res) != "36" {
			t.Fatalf("result %s, error %v", jsonString(res), err)
		}
	})
	t.Run("a failing branch fails the step", func(t *testing.T) {
		_, err, _ := runSource(t, `
- p:
    parallel:
      branches:
        - one:
            steps:
              - a: {raise: first branch failed}
        - two:
            steps:
              - a: {assign: [{x: 1}]}`, nil, nil)
		we, ok := err.(*wfError)
		if !ok || !we.hasTag("ParallelNestedError") || !strings.Contains(jsonString(we.val), "first branch failed") {
			t.Fatalf("error = %v, want a ParallelNestedError holding the branch's error", err)
		}
	})
}

func TestCurrentSteps(t *testing.T) {
	prog, err := Parse(`
main:
  steps:
    - first:
        assign: [{x: 1}]
    - hold:
        call: wait
wait:
  steps:
    - sleeping:
        call: sys.sleep
        args: {seconds: 1}`)
	if err != nil {
		t.Fatal(err)
	}
	asleep, release := make(chan struct{}), make(chan struct{})
	m := NewMachine(prog, &Env{Sleep: func(ctx context.Context, d time.Duration) error {
		close(asleep)
		<-release
		return nil
	}})
	done := make(chan error)
	go func() { _, err := m.Run(context.Background(), nil); done <- err }()
	<-asleep
	if got := fmt.Sprint(m.CurrentSteps()); got != "[{wait sleeping}]" {
		t.Errorf("current steps while asleep: %s", got)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := m.CurrentSteps(); len(got) != 0 {
		t.Errorf("current steps after the run: %v", got)
	}
}

func TestCancel(t *testing.T) {
	prog, _ := Parse(`
- s:
    call: sys.sleep
    args: {seconds: 3600}`)
	ctx, cancel := context.WithCancel(context.Background())
	asleep := make(chan struct{})
	m := NewMachine(prog, &Env{Sleep: func(ctx context.Context, d time.Duration) error {
		close(asleep)
		<-ctx.Done()
		return ctx.Err()
	}})
	done := make(chan error)
	go func() { _, err := m.Run(ctx, nil); done <- err }()
	<-asleep
	cancel()
	if err := <-done; err != context.Canceled {
		t.Fatalf("error = %v, want context.Canceled (not catchable by except)", err)
	}
}

func TestRetryBackoff(t *testing.T) {
	p := &retryPolicy{initial: 1, maxDelay: 5, multiplier: 2}
	var got []time.Duration
	for attempt := int64(0); attempt < 5; attempt++ {
		got = append(got, p.delay(attempt))
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("delays %v, want %v: they double up to max_delay", got, want)
	}
}
