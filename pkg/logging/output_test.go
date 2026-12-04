package logging

import (
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	ltype "google.golang.org/genproto/googleapis/logging/type"
)

type collect struct {
	mu      sync.Mutex
	entries []*loggingpb.LogEntry
}

func (c *collect) Write(e ...*loggingpb.LogEntry) {
	c.mu.Lock()
	c.entries = append(c.entries, e...)
	c.mu.Unlock()
}

var src = Source{Project: "my-project", Resource: &monitoredres.MonitoredResource{Type: "cloud_run_revision", Labels: map[string]string{"service_name": "web"}},
	Labels: map[string]string{"instanceId": "1"}}

var at = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

func TestOutputWriterSplitsLines(t *testing.T) {
	c := &collect{}
	w := OutputWriter(c, func() time.Time { return at }, src, "stdout")
	w.Write([]byte("listening on 8080\r\nhalf a "))
	w.Write([]byte("line\n\n"))
	w.Write([]byte("no newline at the end"))
	if len(c.entries) != 2 {
		t.Fatalf("before close: %d entries", len(c.entries))
	}
	w.Close()
	var got []string
	for _, e := range c.entries {
		got = append(got, e.GetTextPayload())
	}
	if strings.Join(got, "|") != "listening on 8080|half a line|no newline at the end" {
		t.Errorf("lines: %q", got)
	}
	e := c.entries[0]
	if e.LogName != "projects/my-project/logs/run.googleapis.com%2Fstdout" || e.Resource.Type != "cloud_run_revision" || e.Labels["instanceId"] != "1" || !e.Timestamp.AsTime().Equal(at) {
		t.Errorf("entry: %v", e)
	}
	// A very long line is cut into entries of the longest size kept.
	c.entries = nil
	w.Write([]byte(strings.Repeat("x", maxLine+10)))
	w.Close()
	if len(c.entries) != 2 || len(c.entries[0].GetTextPayload()) != maxLine || len(c.entries[1].GetTextPayload()) != 10 {
		t.Errorf("long line: %d entries", len(c.entries))
	}
}

func TestOutputEntryStructured(t *testing.T) {
	line := `{"severity":"warning","message":"slow query","ms":812,"time":"2026-12-03T11:59:59.5Z",` +
		`"logging.googleapis.com/labels":{"tenant":"acme"},"logging.googleapis.com/trace":"abc123","logging.googleapis.com/spanId":"7",` +
		`"httpRequest":{"requestMethod":"GET","status":200},"logging.googleapis.com/sourceLocation":{"file":"db.go","line":"42"}}`
	e := OutputEntry(src, "run.googleapis.com/stdout", []byte(line), at)
	p := e.GetJsonPayload().AsMap()
	if e.Severity != ltype.LogSeverity_WARNING || p["message"] != "slow query" || p["ms"] != 812.0 || len(p) != 2 ||
		!e.Timestamp.AsTime().Equal(time.Date(2026, 12, 3, 11, 59, 59, 5e8, time.UTC)) ||
		e.Labels["tenant"] != "acme" || e.Labels["instanceId"] != "1" || e.Trace != "projects/my-project/traces/abc123" || e.SpanId != "7" ||
		e.HttpRequest.GetStatus() != 200 || e.SourceLocation.GetLine() != 42 {
		t.Errorf("structured: %v", e)
	}
	for in, want := range map[string]ltype.LogSeverity{`{"severity":"ERROR"}`: ltype.LogSeverity_ERROR, `{"severity":600}`: ltype.LogSeverity_CRITICAL,
		`{"severity":"warn"}`: ltype.LogSeverity_WARNING, `{"severity":"loud"}`: ltype.LogSeverity_DEFAULT} {
		if got := OutputEntry(src, "x", []byte(in), at).Severity; got != want {
			t.Errorf("%s: %v", in, got)
		}
	}
	// Not an object: text.
	for _, text := range []string{`["a"]`, `{"broken"`, `plain`} {
		if got := OutputEntry(src, "x", []byte(text), at); got.GetTextPayload() != text {
			t.Errorf("%s: %v", text, got)
		}
	}
}

func TestRequestEntry(t *testing.T) {
	r := Request{Method: "POST", URL: "http://localhost:9006/my-project/europe-west1/web/orders", Status: 503, Latency: 120 * time.Millisecond,
		TraceHeader: "105445aa7843bc8bf206b12000100000/1;o=1"}
	e := RequestEntry(src, r, at)
	if e.LogName != "projects/my-project/logs/run.googleapis.com%2Frequests" || e.Severity != ltype.LogSeverity_ERROR ||
		e.HttpRequest.Status != 503 || e.HttpRequest.Latency.AsDuration() != 120*time.Millisecond ||
		e.Trace != "projects/my-project/traces/105445aa7843bc8bf206b12000100000" || e.SpanId != "1" || !e.TraceSampled {
		t.Errorf("request: %v", e)
	}
	if e := RequestEntry(src, Request{TraceHeader: "abc/2;o=0"}, at); e.TraceSampled || e.Trace != "projects/my-project/traces/abc" {
		t.Errorf("unsampled trace: %v", e)
	}
	for status, want := range map[int]ltype.LogSeverity{200: ltype.LogSeverity_INFO, 404: ltype.LogSeverity_WARNING, 500: ltype.LogSeverity_ERROR} {
		if got := RequestEntry(src, Request{Status: status}, at).Severity; got != want {
			t.Errorf("%d: %v", status, got)
		}
	}
}
