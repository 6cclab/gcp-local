package workflows

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSleepUntil(t *testing.T) {
	// runSource starts its clock at 2026-01-02T03:04:05Z.
	cases := []struct {
		name, time string
		slept      []time.Duration
		err        string
	}{
		{name: "sleeps until a future time", time: "2026-01-02T03:04:15Z", slept: []time.Duration{10 * time.Second}},
		{name: "a past time returns at once", time: "2026-01-01T00:00:00Z"},
		{name: "a bad timestamp is a ValueError", time: "tomorrow", err: "ValueError"},
		{name: "more than a year ahead is a ValueError", time: "2028-01-01T00:00:00Z", err: "more than a year"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err, clock := runSource(t, fmt.Sprintf(`
- w:
    call: sys.sleep_until
    args: {time: %q}`, tc.time), nil, nil)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("error = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if fmt.Sprint(clock.log) != fmt.Sprint(tc.slept) && len(tc.slept) > 0 {
				t.Errorf("slept %v, want %v", clock.log, tc.slept)
			}
			if len(tc.slept) == 0 && len(clock.log) != 0 {
				t.Errorf("slept %v, want no sleep", clock.log)
			}
		})
	}
}

func TestHashAndRetryHelpers(t *testing.T) {
	cases := []struct{ name, src, want, err string }{
		{name: "sha256 of abc", want: `"ungWv48Bz+pBQUDeXa4iI7ADYaOWF3qctBD/YfIAFa0="`, src: `
- h:
    call: hash.compute_checksum
    args:
      data: ${text.encode("abc")}
      algorithm: SHA256
    result: d
- r:
    return: ${base64.encode(d)}`},
		{name: "md5 length", want: `16`, src: `
- h:
    assign:
      - d: ${hash.compute_checksum(text.encode("abc"), "MD5")}
- r:
    return: ${len(d)}`},
		{name: "hmac sha256 differs per key", want: `true`, src: `
- r:
    return: ${hash.compute_hmac(text.encode("a"), text.encode("k1"), "SHA256") != hash.compute_hmac(text.encode("a"), text.encode("k2"), "SHA256")}`},
		{name: "a string isn't bytes", err: "must be bytes", src: `
- r:
    return: ${hash.compute_checksum("abc", "MD5")}`},
		{name: "an unknown algorithm is a ValueError", err: "isn't supported", src: `
- r:
    return: ${hash.compute_checksum(text.encode("abc"), "CRC32")}`},
		{name: "retry.always retries until max_retries", want: `3`, src: `
main:
  steps:
    - init:
        assign: [{n: 0}]
    - t:
        try:
          steps:
            - bump: {assign: [{n: "${n + 1}"}]}
            - fail: {raise: nope}
        retry:
          predicate: ${retry.always}
          max_retries: 2
          backoff: ${retry.default_backoff}
        except:
          as: e
          steps:
            - done:
                return: ${n}`},
		{name: "retry.never doesn't retry", want: `1`, src: `
main:
  steps:
    - init:
        assign: [{n: 0}]
    - t:
        try:
          steps:
            - bump: {assign: [{n: "${n + 1}"}]}
            - fail: {raise: nope}
        retry:
          predicate: ${retry.never}
          max_retries: 5
        except:
          as: e
          steps:
            - done:
                return: ${n}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err, _ := runSource(t, tc.src, nil, nil)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("error = %v, want %q", err, tc.err)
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

// fakeCallbacks is an Env whose callbacks hand back a fixed request.
func fakeCallbacks(reply any, err error) *Env {
	return &Env{
		CreateCallback: func(method string) (string, error) { return "http://cb.test/" + method, nil },
		AwaitCallback: func(_ context.Context, url string, timeout time.Duration) (any, error) {
			return map[string]any{"url": url, "timeout": timeout.Seconds(), "reply": reply}, err
		},
	}
}

func TestEventsFunctions(t *testing.T) {
	t.Run("create defaults to POST and await defaults to 12 hours", func(t *testing.T) {
		res, err, _ := runSource(t, `
- c:
    call: events.create_callback_endpoint
    result: cb
- w:
    call: events.await_callback
    args:
      callback: ${cb}
    result: got
- r:
    return: ${got}`, nil, fakeCallbacks("x", nil))
		if err != nil || jsonString(res) != `{"reply":"x","timeout":43200.0,"url":"http://cb.test/POST"}` {
			t.Fatalf("result %s, error %v", jsonString(res), err)
		}
	})
	t.Run("the method and timeout are passed on", func(t *testing.T) {
		res, err, _ := runSource(t, `
- c:
    call: events.create_callback_endpoint
    args: {http_callback_method: put}
    result: cb
- w:
    call: events.await_callback
    args:
      callback: ${cb}
      timeout: 2.5
    result: got
- r:
    return: ${[got.url, got.timeout]}`, nil, fakeCallbacks(nil, nil))
		if err != nil || jsonString(res) != `["http://cb.test/PUT",2.5]` {
			t.Fatalf("result %s, error %v", jsonString(res), err)
		}
	})
	t.Run("a TimeoutError can be caught", func(t *testing.T) {
		timeout := newErr("TimeoutError", "no request")
		res, err, _ := runSource(t, `
- t:
    try:
      steps:
        - c: {call: events.create_callback_endpoint, result: cb}
        - w: {call: events.await_callback, args: {callback: "${cb}", timeout: 1}}
    except:
      as: e
      return: ${e.tags}`, nil, fakeCallbacks(nil, timeout))
		if err != nil || jsonString(res) != `["TimeoutError"]` {
			t.Fatalf("result %s, error %v", jsonString(res), err)
		}
	})
	for name, tc := range map[string]struct{ src, err string }{
		"an unknown method": {`
- c: {call: events.create_callback_endpoint, args: {http_callback_method: TRACE}}`, "isn't an HTTP method"},
		"await without a url": {`
- w: {call: events.await_callback, args: {callback: {}}}`, "needs a url"},
		"a negative timeout": {`
- w: {call: events.await_callback, args: {callback: {url: x}, timeout: -1}}`, "can't be negative"},
	} {
		t.Run(name+" is rejected", func(t *testing.T) {
			_, err, _ := runSource(t, tc.src, nil, fakeCallbacks(nil, nil))
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("error = %v, want %q", err, tc.err)
			}
		})
	}
	t.Run("without a service behind them they say so", func(t *testing.T) {
		_, err, _ := runSource(t, `
- c: {call: events.create_callback_endpoint}`, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "NotImplementedError") {
			t.Fatalf("error = %v", err)
		}
	})
}

func TestParallelNestedError(t *testing.T) {
	t.Run("every failed iteration is listed in order", func(t *testing.T) {
		res, err, _ := runSource(t, `
- p:
    try:
      parallel:
        exception_policy: continueAll
        for:
          value: n
          in: [1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12]
          steps:
            - check:
                raise: ${"failed " + string(n)}
    except:
      as: e
      return:
        tags: ${e.tags}
        errors: ${e.errors}`, nil, nil)
		if err != nil || jsonString(res) != `{"errors":["failed 1","failed 2","failed 3","failed 4","failed 5","failed 6","failed 7","failed 8","failed 9","failed 10","failed 11","failed 12"],"tags":["ParallelNestedError"]}` {
			t.Fatalf("result %s, error %v", jsonString(res), err)
		}
	})
	t.Run("a branch's HttpError is found in errors", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }))
		defer srv.Close()
		res, err, _ := runSource(t, `
- p:
    try:
      parallel:
        branches:
          - a:
              steps:
                - get: {call: http.get, args: {url: `+srv.URL+`}}
    except:
      as: e
      return: ${e.errors[0].code}`, nil, nil)
		if err != nil || jsonString(res) != "404" {
			t.Fatalf("result %s, error %v", jsonString(res), err)
		}
	})
}

func TestHistory(t *testing.T) {
	prog, err := Parse(`
main:
  steps:
    - set: {assign: [{x: 1}]}
    - sub: {call: helper, result: y}
    - out: {call: sys.log, args: {text: hi}}
    - boom: {raise: bad}
helper:
  steps:
    - ret: {return: 2}`)
	if err != nil {
		t.Fatal(err)
	}
	m := NewMachine(prog, &Env{})
	if _, err := m.Run(context.Background(), nil); err == nil {
		t.Fatal("want the raise to fail the run")
	}
	var got []string
	for _, e := range m.History() {
		got = append(got, fmt.Sprintf("%d %s/%s %s %s", e.ID, e.Routine, e.Step, e.Type, e.State))
	}
	want := []string{
		"1 main/set STEP_ASSIGN STATE_SUCCEEDED",
		"2 main/sub STEP_SUBWORKFLOW_CALL STATE_SUCCEEDED",
		"3 helper/ret STEP_RETURN STATE_SUCCEEDED",
		"4 main/out STEP_STD_LIB_CALL STATE_SUCCEEDED",
		"5 main/boom STEP_RAISE STATE_FAILED",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("history\n got %q\nwant %q", got, want)
	}
	if e := m.History()[4]; !strings.Contains(e.Exception, "bad") {
		t.Errorf("exception = %q, want the raised value", e.Exception)
	}
}

func TestHTTPArguments(t *testing.T) {
	var seen *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r
		if r.URL.Path == "/slow" {
			<-r.Context().Done()
			return
		}
		io.WriteString(w, "ok")
	}))
	defer srv.Close()
	_, err, _ := runSource(t, `
- g:
    call: http.get
    args:
      url: `+srv.URL+`/p?keep=1
      query: {a: x, n: 2, many: [p, q]}
      headers: {X-Test: hello}`, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	q := seen.URL.Query()
	if q.Get("keep") != "1" || q.Get("a") != "x" || q.Get("n") != "2" || strings.Join(q["many"], ",") != "p,q" {
		t.Errorf("query = %v", q)
	}
	if seen.Header.Get("X-Test") != "hello" {
		t.Errorf("headers = %v", seen.Header)
	}
	res, err, _ := runSource(t, `
- t:
    try:
      call: http.get
      args: {url: `+srv.URL+`/slow, timeout: 0.05}
    except:
      as: e
      return: ${e.tags}`, nil, nil)
	if err != nil || jsonString(res) != `["TimeoutError"]` {
		t.Fatalf("result %s, error %v: a request past its timeout is a TimeoutError", jsonString(res), err)
	}
}
