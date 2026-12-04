package workflows

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/workflows/executions/apiv1/executionspb"
	"google.golang.org/api/option"
	wfexec "google.golang.org/api/workflowexecutions/v1"
)

// callbackFlow creates a POST callback, then waits for a request on it.
const callbackFlow = `
main:
  steps:
    - make:
        call: events.create_callback_endpoint
        result: cb
    - wait:
        try:
          call: events.await_callback
          args:
            callback: ${cb}
            timeout: 600
          result: req
        except:
          as: e
          return:
            timedOut: ${"TimeoutError" in e.tags}
    - done:
        return:
          method: ${req.http_request.method}
          body: ${req.http_request.body}
          query: ${req.http_request.query}
          header: ${req.http_request.headers["x-test"]}
          type: ${req.type}
`

func (e *env) api() *wfexec.Service {
	e.t.Helper()
	svc, err := wfexec.NewService(e.ctx, option.WithEndpoint(e.srv.URL), option.WithoutAuthentication())
	if err != nil {
		e.t.Fatal(err)
	}
	return svc
}

// waitCallback waits until the execution has a callback with n waiters (or
// n payloads waiting when kept is set) and returns its name. The deadline is
// a backstop.
func (e *env) waitCallback(exec string, waiters int64, kept int) *wfexec.Callback {
	e.t.Helper()
	api := e.api()
	deadline := time.Now().Add(30 * time.Second)
	for {
		res, err := api.Projects.Locations.Workflows.Executions.Callbacks.List(exec).Do()
		if err != nil {
			e.t.Fatal(err)
		}
		for _, cb := range res.Callbacks {
			if cb.Waiters == waiters && len(cb.AvailablePayloads) == kept {
				return cb
			}
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("no callback with %d waiters and %d payloads after 30s: %v", waiters, kept, res.Callbacks)
		}
		time.Sleep(time.Millisecond)
	}
}

func (e *env) post(url, method, contentType, body string, headers ...string) *http.Response {
	e.t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { res.Body.Close() })
	return res
}

func TestCallbackResumesTheExecution(t *testing.T) {
	e := newEnv(t)
	e.deploy("orders", callbackFlow)
	ex := e.start("")
	cb := e.waitCallback(ex.Name, 1, 0)
	if cb.Method != "POST" || !strings.HasPrefix(cb.Name, ex.Name+"/callbacks/") {
		t.Fatalf("callback = %+v", cb)
	}
	got, err := e.ex.GetExecution(e.ctx, &executionspb.GetExecutionRequest{Name: ex.Name})
	if err != nil || got.State != executionspb.Execution_ACTIVE || got.Status.GetCurrentSteps()[0].Step != "wait" {
		t.Fatalf("while waiting: %v %v", got, err)
	}

	url := e.srv.URL + "/v1/" + cb.Name
	if res := e.post(url, "GET", "", ""); res.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET on a POST callback: %d, want 405", res.StatusCode)
	}
	if res := e.post(url+"x", "POST", "", ""); res.StatusCode != http.StatusNotFound {
		t.Errorf("unknown callback: %d, want 404", res.StatusCode)
	}
	if res := e.post(url+"?a=1&b=2", "POST", "application/json", `{"approved": true}`, "X-Test", "yes"); res.StatusCode != http.StatusOK {
		t.Fatalf("POST: %d", res.StatusCode)
	}
	done := e.waitDone(ex.Name)
	want := `{"body":{"approved":true},"header":"yes","method":"POST","query":{"a":"1","b":"2"},"type":"HTTP"}`
	if done.State != executionspb.Execution_SUCCEEDED || done.Result != want {
		t.Errorf("done: %v\nwant result %s", done, want)
	}
	if res := e.post(url, "POST", "", ""); res.StatusCode != http.StatusNotFound {
		t.Errorf("callback of an ended execution: %d, want 404", res.StatusCode)
	}
}

func TestCallbackTimesOutOnTheClock(t *testing.T) {
	e := newEnv(t)
	e.deploy("orders", callbackFlow)
	ex := e.start("")
	e.waitCallback(ex.Name, 1, 0)
	e.clock.waitSleepers(t, 1)
	e.clock.Advance(599 * time.Second)
	if got, _ := e.ex.GetExecution(e.ctx, &executionspb.GetExecutionRequest{Name: ex.Name}); got.State != executionspb.Execution_ACTIVE {
		t.Fatalf("after 599 seconds: %v", got.State)
	}
	e.clock.Advance(time.Second)
	done := e.waitDone(ex.Name)
	if done.State != executionspb.Execution_SUCCEEDED || done.Result != `{"timedOut":true}` {
		t.Errorf("done: %v", done)
	}
}

func TestACallbackRequestIsKeptUntilAwaited(t *testing.T) {
	e := newEnv(t)
	e.deploy("orders", `
main:
  steps:
    - make:
        call: events.create_callback_endpoint
        args: {http_callback_method: PUT}
        result: cb
    - nap:
        call: sys.sleep
        args: {seconds: 10}
    - wait:
        call: events.await_callback
        args:
          callback: ${cb}
        result: req
    - done:
        return: ${req.http_request.body}
`)
	ex := e.start("")
	e.clock.waitSleepers(t, 1)
	cb := e.waitCallback(ex.Name, 0, 0)
	if cb.Method != "PUT" {
		t.Fatalf("method %q", cb.Method)
	}
	if res := e.post(e.srv.URL+"/v1/"+cb.Name, "PUT", "text/plain", "hello"); res.StatusCode != http.StatusOK {
		t.Fatalf("PUT: %d", res.StatusCode)
	}
	kept := e.waitCallback(ex.Name, 0, 1)
	if !strings.Contains(kept.AvailablePayloads[0], `"hello"`) {
		t.Errorf("available payloads %v", kept.AvailablePayloads)
	}
	e.clock.Advance(10 * time.Second)
	done := e.waitDone(ex.Name)
	if done.Result != `"hello"` {
		t.Errorf("done: %v", done)
	}
}

func TestCancellingStopsTheWait(t *testing.T) {
	e := newEnv(t)
	e.deploy("orders", callbackFlow)
	ex := e.start("")
	cb := e.waitCallback(ex.Name, 1, 0)
	if _, err := e.ex.CancelExecution(e.ctx, &executionspb.CancelExecutionRequest{Name: ex.Name}); err != nil {
		t.Fatal(err)
	}
	e.clock.waitNoSleepers(t)
	if res := e.post(e.srv.URL+"/v1/"+cb.Name, "POST", "", ""); res.StatusCode != http.StatusNotFound {
		t.Errorf("callback of a cancelled execution: %d, want 404", res.StatusCode)
	}
}

func TestStepEntries(t *testing.T) {
	e := newEnv(t)
	e.deploy("orders", `
main:
  steps:
    - set:
        assign: [{x: 1}]
    - nap:
        call: sys.sleep
        args: {seconds: 5}
    - out:
        return: ${x}
`)
	ex := e.start("")
	e.clock.waitSleepers(t, 1)
	api := e.api().Projects.Locations.Workflows.Executions.StepEntries
	live, err := api.List(ex.Name).Do()
	if err != nil || live.TotalSize != 2 || live.StepEntries[1].State != "STATE_IN_PROGRESS" || live.StepEntries[1].Step != "nap" {
		t.Fatalf("while sleeping: %+v %v", live, err)
	}
	e.clock.Advance(5 * time.Second)
	e.waitDone(ex.Name)
	check := func(when string) {
		t.Helper()
		res, err := api.List(ex.Name).Do()
		if err != nil || len(res.StepEntries) != 3 {
			t.Fatalf("%s: %+v %v", when, res, err)
		}
		for i, want := range []struct{ step, typ string }{{"set", "STEP_ASSIGN"}, {"nap", "STEP_STD_LIB_CALL"}, {"out", "STEP_RETURN"}} {
			got := res.StepEntries[i]
			if got.Step != want.step || got.StepType != want.typ || got.State != "STATE_SUCCEEDED" || got.Routine != "main" ||
				got.Name != ex.Name+"/stepEntries/"+strconv.FormatInt(got.EntryId, 10) || got.CreateTime == "" {
				t.Errorf("%s: entry %d = %+v", when, i, got)
			}
		}
		one, err := api.Get(res.StepEntries[2].Name).Do()
		if err != nil || one.Step != "out" {
			t.Errorf("%s: get one: %+v %v", when, one, err)
		}
		page, err := api.List(ex.Name).PageSize(2).Do()
		if err != nil || len(page.StepEntries) != 2 || page.NextPageToken == "" || page.TotalSize != 3 {
			t.Errorf("%s: first page: %+v %v", when, page, err)
		}
		rest, err := api.List(ex.Name).PageSize(2).PageToken(page.NextPageToken).Do()
		if err != nil || len(rest.StepEntries) != 1 || rest.StepEntries[0].Step != "out" {
			t.Errorf("%s: second page: %+v %v", when, rest, err)
		}
		desc, err := api.List(ex.Name).OrderBy("entryId desc").Do()
		if err != nil || desc.StepEntries[0].Step != "out" {
			t.Errorf("%s: descending: %+v %v", when, desc, err)
		}
	}
	check("after the run")
	e.close()
	e.open()
	api = e.api().Projects.Locations.Workflows.Executions.StepEntries
	check("after a restart")
}

func TestFailedStepEntryHoldsTheException(t *testing.T) {
	e := newEnv(t)
	e.deploy("orders", "- boom:\n    raise: bad news\n")
	ex := e.start("")
	e.waitDone(ex.Name)
	res, err := e.api().Projects.Locations.Workflows.Executions.StepEntries.List(ex.Name).Do()
	if err != nil || len(res.StepEntries) != 1 || res.StepEntries[0].State != "STATE_FAILED" ||
		res.StepEntries[0].StepType != "STEP_RAISE" || !strings.Contains(res.StepEntries[0].Exception.Payload, "bad news") {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := e.api().Projects.Locations.Workflows.Executions.StepEntries.List(ex.Name + "x").Do(); err == nil {
		t.Error("an unknown execution should be a 404")
	}
}
