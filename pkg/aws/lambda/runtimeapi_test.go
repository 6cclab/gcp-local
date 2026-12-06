package lambda

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// runtimeFixture is a Runtime API with a stepped clock and a timeout the test
// fires itself.
type runtimeFixture struct {
	api     *runtimeAPI
	srv     *httptest.Server
	timeout chan time.Time
	started chan string
	done    chan string
}

var runtimeEpoch = time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

func newRuntimeFixture(t *testing.T) *runtimeFixture {
	t.Helper()
	f := &runtimeFixture{timeout: make(chan time.Time, 1), started: make(chan string, 4), done: make(chan string, 4)}
	f.api = newRuntimeAPI("arn:aws:lambda:us-east-1:123456789012:function:f", 3*time.Second, func() time.Time { return runtimeEpoch }, runtimeHooks{
		Start: func(id string) { f.started <- id },
		Done:  func(_ string, _ time.Duration, errorType string) { f.done <- errorType },
	})
	f.api.after = func(time.Duration) <-chan time.Time { return f.timeout }
	f.srv = httptest.NewServer(f.api.Handler())
	t.Cleanup(func() {
		f.api.Close()
		f.srv.Close()
	})
	return f
}

// invoke sends a payload as aws-local's pool does, and returns the caller's response.
func (f *runtimeFixture) invoke(t *testing.T, payload string, header http.Header) <-chan *http.Response {
	t.Helper()
	out := make(chan *http.Response, 1)
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+invocationPath, strings.NewReader(payload))
	for k, v := range header {
		req.Header[k] = v
	}
	go func() {
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			close(out)
			return
		}
		out <- res
	}()
	return out
}

func (f *runtimeFixture) next(t *testing.T) (id string, header http.Header, payload string) {
	t.Helper()
	res, err := http.Get(f.srv.URL + runtimeBase + "/invocation/next")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res.Header.Get("Lambda-Runtime-Aws-Request-Id"), res.Header, string(body)
}

func (f *runtimeFixture) post(t *testing.T, path string, header http.Header, body io.Reader) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+runtimeBase+path, body)
	for k, v := range header {
		req.Header[k] = v
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(data)
}

func TestRuntimeAPINextAndResponse(t *testing.T) {
	f := newRuntimeFixture(t)
	response := f.invoke(t, `{"n":1}`, http.Header{"X-Amz-Client-Context": {"eyJ4IjoxfQ=="}, "X-Amzn-Trace-Id": {"Root=1-abc"}})
	id, header, payload := f.next(t)
	if payload != `{"n":1}` || id == "" {
		t.Fatalf("next = %q %q", id, payload)
	}
	for name, want := range map[string]string{
		"Lambda-Runtime-Deadline-Ms":          strconv.FormatInt(runtimeEpoch.Add(3*time.Second).UnixMilli(), 10),
		"Lambda-Runtime-Invoked-Function-Arn": "arn:aws:lambda:us-east-1:123456789012:function:f",
		"Lambda-Runtime-Trace-Id":             "Root=1-abc",
		"Lambda-Runtime-Client-Context":       "eyJ4IjoxfQ==",
	} {
		if got := header.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if header.Get("Lambda-Runtime-Cognito-Identity") != "" {
		t.Errorf("Cognito identity sent without one")
	}
	if status, body := f.post(t, "/invocation/"+id+"/response", nil, strings.NewReader(`"done"`)); status != 202 || !strings.Contains(body, "OK") {
		t.Fatalf("response = %d %s", status, body)
	}
	res := <-response
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 || string(body) != `"done"` || res.Header.Get(errorTypeHeader) != "" {
		t.Fatalf("caller got %d %q %v", res.StatusCode, body, res.Header)
	}
	if errorType := <-f.done; errorType != "" {
		t.Fatalf("Done error type = %q", errorType)
	}
	// An invocation can be answered once.
	if status, _ := f.post(t, "/invocation/"+id+"/response", nil, strings.NewReader(`"again"`)); status != 400 {
		t.Fatalf("second response = %d", status)
	}
	if status, _ := f.post(t, "/invocation/unknown/error", nil, strings.NewReader(`{}`)); status != 400 {
		t.Fatalf("unknown request ID = %d", status)
	}
}

func TestRuntimeAPIError(t *testing.T) {
	f := newRuntimeFixture(t)
	response := f.invoke(t, `{}`, nil)
	id, _, _ := f.next(t)
	status, _ := f.post(t, "/invocation/"+id+"/error", http.Header{errorTypeHeader: {"Error"}}, strings.NewReader(`{"errorMessage":"boom","errorType":"Error"}`))
	res := <-response
	body, _ := io.ReadAll(res.Body)
	if status != 202 || res.StatusCode != 200 || res.Header.Get(errorTypeHeader) != "Error" || !strings.Contains(string(body), "boom") {
		t.Fatalf("error: runtime %d, caller %d %v %s", status, res.StatusCode, res.Header, body)
	}
	if res.Header.Get(restartHeader) != "" {
		t.Fatal("a function's own error asked for a restart")
	}
}

func TestRuntimeAPIInitError(t *testing.T) {
	f := newRuntimeFixture(t)
	response := f.invoke(t, `{}`, nil)
	// The caller waits for a runtime that never asks for work.
	if status, _ := f.post(t, "/init/error", http.Header{errorTypeHeader: {"Runtime.ImportModuleError"}}, strings.NewReader(`{"errorMessage":"no module","errorType":"Runtime.ImportModuleError"}`)); status != 202 {
		t.Fatalf("init error = %d", status)
	}
	res := <-response
	body, _ := io.ReadAll(res.Body)
	if res.Header.Get(errorTypeHeader) != "Runtime.ImportModuleError" || res.Header.Get(restartHeader) == "" || !strings.Contains(string(body), "no module") {
		t.Fatalf("caller got %v %s", res.Header, body)
	}
	// Later invocations get the same answer without waiting.
	res = <-f.invoke(t, `{}`, nil)
	if res.Header.Get(errorTypeHeader) != "Runtime.ImportModuleError" {
		t.Fatalf("second caller got %v", res.Header)
	}
}

func TestRuntimeAPIStreamingResponse(t *testing.T) {
	f := newRuntimeFixture(t)
	response := f.invoke(t, `{}`, nil)
	id, _, _ := f.next(t)
	// Stream one chunk, then hold the rest back until the caller has the first.
	pipeReader, pipeWriter := io.Pipe()
	trailer := http.Header{errorTypeHeader: nil, errorBodyHeader: nil}
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+runtimeBase+"/invocation/"+id+"/response", pipeReader)
	req.Header.Set("Lambda-Runtime-Function-Response-Mode", "streaming")
	req.ContentLength = -1
	req.Trailer = trailer
	posted := make(chan int, 1)
	go func() {
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			posted <- 0
			return
		}
		res.Body.Close()
		posted <- res.StatusCode
	}()
	pipeWriter.Write([]byte("first"))
	res := <-response
	got := make([]byte, 5)
	if _, err := io.ReadFull(res.Body, got); err != nil || string(got) != "first" {
		t.Fatalf("first chunk = %q, %v", got, err)
	}
	if res.Header.Get("Lambda-Runtime-Function-Response-Mode") != "streaming" {
		t.Fatalf("headers = %v", res.Header)
	}
	// The runtime fails after it has started streaming: the error is in trailers.
	errorBody, _ := json.Marshal(map[string]string{"errorMessage": "late failure", "errorType": "Error"})
	trailer.Set(errorTypeHeader, "Error")
	trailer.Set(errorBodyHeader, base64.StdEncoding.EncodeToString(errorBody))
	pipeWriter.Close()
	rest, _ := io.ReadAll(res.Body)
	if len(rest) != 0 || res.Trailer.Get(errorTypeHeader) != "Error" || res.Trailer.Get(errorBodyHeader) != base64.StdEncoding.EncodeToString(errorBody) {
		t.Fatalf("rest = %q, trailers = %v", rest, res.Trailer)
	}
	if status := <-posted; status != 202 {
		t.Fatalf("runtime got %d", status)
	}
	if errorType := <-f.done; errorType != "Error" {
		t.Fatalf("Done error type = %q", errorType)
	}
}

func TestRuntimeAPIDeadline(t *testing.T) {
	f := newRuntimeFixture(t)
	response := f.invoke(t, `{}`, nil)
	id, _, _ := f.next(t)
	<-f.started
	f.timeout <- runtimeEpoch
	res := <-response
	body, _ := io.ReadAll(res.Body)
	want := "2026-12-05T10:00:00.000Z " + id + " Task timed out after 3.00 seconds"
	if res.Header.Get(errorTypeHeader) != "Sandbox.Timedout" || res.Header.Get(restartHeader) == "" || !strings.Contains(string(body), want) {
		t.Fatalf("timeout: %v %s, want %q", res.Header, body, want)
	}
	// The runtime's late answer is refused.
	if status, _ := f.post(t, "/invocation/"+id+"/response", nil, strings.NewReader(`"late"`)); status != 400 {
		t.Fatalf("late response = %d", status)
	}
	if errorType := <-f.done; errorType != "Sandbox.Timedout" {
		t.Fatalf("Done error type = %q", errorType)
	}
}

func TestRuntimeAPITimeoutAfterOutput(t *testing.T) {
	f := newRuntimeFixture(t)
	response := f.invoke(t, `{}`, nil)
	id, _, _ := f.next(t)
	pipeReader, pipeWriter := io.Pipe()
	defer pipeWriter.Close()
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+runtimeBase+"/invocation/"+id+"/response", pipeReader)
	req.Header.Set("Lambda-Runtime-Function-Response-Mode", "streaming")
	req.ContentLength = -1
	go http.DefaultClient.Do(req)
	pipeWriter.Write([]byte("partial"))
	res := <-response
	got := make([]byte, 7)
	io.ReadFull(res.Body, got)
	<-f.started
	f.timeout <- runtimeEpoch
	io.Copy(io.Discard, res.Body)
	if string(got) != "partial" || res.Trailer.Get(errorTypeHeader) != "Sandbox.Timedout" {
		t.Fatalf("got %q, trailers %v", got, res.Trailer)
	}
}

func TestRuntimeAPIResponseLimits(t *testing.T) {
	for _, tc := range []struct {
		name      string
		streaming bool
		size      int
	}{
		{"buffered", false, maxBufferedResponse + 1},
		{"streaming", true, maxStreamedResponse + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRuntimeFixture(t)
			response := f.invoke(t, `{}`, nil)
			id, _, _ := f.next(t)
			header := http.Header{}
			if tc.streaming {
				header.Set("Lambda-Runtime-Function-Response-Mode", "streaming")
			}
			// The caller reads while the runtime writes, as the pool does.
			drained := make(chan *http.Response, 1)
			go func() {
				res := <-response
				io.Copy(io.Discard, res.Body)
				drained <- res
			}()
			status, _ := f.post(t, "/invocation/"+id+"/response", header, bytes.NewReader(make([]byte, tc.size)))
			res := <-drained
			errorType := res.Header.Get(errorTypeHeader)
			if tc.streaming {
				errorType = res.Trailer.Get(errorTypeHeader)
			}
			if status != 413 || errorType != "Function.ResponseSizeTooLarge" {
				t.Fatalf("runtime got %d, caller error %q", status, errorType)
			}
		})
	}
}

func TestRuntimeAPIExit(t *testing.T) {
	f := newRuntimeFixture(t)
	response := f.invoke(t, `{}`, nil)
	f.next(t)
	f.api.Exited()
	res := <-response
	body, _ := io.ReadAll(res.Body)
	if res.Header.Get(errorTypeHeader) != "Runtime.ExitError" || res.Header.Get(restartHeader) == "" || !strings.Contains(string(body), "Runtime exited without providing a reason") {
		t.Fatalf("exit: %v %s", res.Header, body)
	}
}
