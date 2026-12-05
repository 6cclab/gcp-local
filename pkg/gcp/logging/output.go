package logging

// Entries for what gcp-local's own services produce: a container's
// output, line by line, and the requests a Cloud Run service answers, as
// Cloud Run writes them.

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	ltype "google.golang.org/genproto/googleapis/logging/type"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Writer takes entries; the Service is one.
type Writer interface {
	Write(...*loggingpb.LogEntry)
}

// Source is what produced some output: the project, the monitored resource
// its entries are about, and labels for each entry.
type Source struct {
	Project  string
	Resource *monitoredres.MonitoredResource
	Labels   map[string]string
}

// maxLine is the longest line kept whole; longer ones are cut, as Cloud
// Logging caps an entry.
const maxLine = 256 << 10

// OutputWriter turns a container's output stream ("stdout" or "stderr")
// into entries in the run.googleapis.com/STREAM log, one per line. Close
// writes a last line that has no newline.
func OutputWriter(w Writer, now func() time.Time, src Source, stream string) io.WriteCloser {
	return LogOutputWriter(w, now, src, "run.googleapis.com/"+stream)
}

// LogOutputWriter writes container output line by line to the named log.
func LogOutputWriter(w Writer, now func() time.Time, src Source, logID string) io.WriteCloser {
	return &lineWriter{w: w, now: now, src: src, log: logID}
}

type lineWriter struct {
	w   Writer
	now func() time.Time
	src Source
	log string

	mu  sync.Mutex
	buf []byte
}

func (l *lineWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf = append(l.buf, p...)
	var entries []*loggingpb.LogEntry
	for {
		i := bytes.IndexByte(l.buf, '\n')
		if i < 0 {
			if len(l.buf) > maxLine {
				entries = append(entries, l.entry(l.buf[:maxLine]))
				l.buf = l.buf[maxLine:]
				continue
			}
			break
		}
		if line := bytes.TrimRight(l.buf[:i], "\r"); len(line) > 0 {
			if len(line) > maxLine {
				line = line[:maxLine]
			}
			entries = append(entries, l.entry(line))
		}
		l.buf = l.buf[i+1:]
	}
	if len(entries) > 0 {
		l.w.Write(entries...)
	}
	return len(p), nil
}

func (l *lineWriter) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(bytes.TrimSpace(l.buf)) > 0 {
		l.w.Write(l.entry(l.buf))
	}
	l.buf = nil
	return nil
}

func (l *lineWriter) entry(line []byte) *loggingpb.LogEntry {
	return OutputEntry(l.src, l.log, line, l.now())
}

// OutputEntry is the entry for a line of output: a JSON object becomes a
// structured entry, with Cloud Logging's special fields (severity, message,
// time, httpRequest, logging.googleapis.com/labels, /trace, /spanId,
// /insertId, /sourceLocation, /operation) moved into the entry; anything
// else is text.
func OutputEntry(src Source, logID string, line []byte, now time.Time) *loggingpb.LogEntry {
	e := &loggingpb.LogEntry{
		LogName:   logName(src.Project, logID),
		Resource:  src.Resource,
		Timestamp: timestamppb.New(now),
		Labels:    map[string]string{},
	}
	for k, v := range src.Labels {
		e.Labels[k] = v
	}
	var fields map[string]any
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || trimmed[0] != '{' || json.Unmarshal(trimmed, &fields) != nil {
		e.Payload = &loggingpb.LogEntry_TextPayload{TextPayload: string(line)}
		return e
	}
	if v, ok := fields["severity"]; ok {
		e.Severity = severityOf(v)
		delete(fields, "severity")
	}
	for _, k := range []string{"time", "timestamp"} {
		if s, ok := fields[k].(string); ok {
			if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
				e.Timestamp = timestamppb.New(t)
				delete(fields, k)
			}
		}
	}
	if secs, ok := fields["timestampSeconds"].(float64); ok {
		nanos, _ := fields["timestampNanos"].(float64)
		e.Timestamp = timestamppb.New(time.Unix(int64(secs), int64(nanos)))
		delete(fields, "timestampSeconds")
		delete(fields, "timestampNanos")
	}
	special := func(key string, into func(json.RawMessage) bool) {
		v, ok := fields[key]
		if !ok {
			return
		}
		raw, _ := json.Marshal(v)
		if into(raw) {
			delete(fields, key)
		}
	}
	special("httpRequest", func(raw json.RawMessage) bool {
		h := &ltype.HttpRequest{}
		if protojson.Unmarshal(raw, h) != nil {
			return false
		}
		e.HttpRequest = h
		return true
	})
	special("logging.googleapis.com/labels", func(raw json.RawMessage) bool {
		var labels map[string]string
		if json.Unmarshal(raw, &labels) != nil {
			return false
		}
		for k, v := range labels {
			e.Labels[k] = v
		}
		return true
	})
	special("logging.googleapis.com/sourceLocation", func(raw json.RawMessage) bool {
		s := &loggingpb.LogEntrySourceLocation{}
		if protojson.Unmarshal(raw, s) != nil {
			return false
		}
		e.SourceLocation = s
		return true
	})
	special("logging.googleapis.com/operation", func(raw json.RawMessage) bool {
		o := &loggingpb.LogEntryOperation{}
		if protojson.Unmarshal(raw, o) != nil {
			return false
		}
		e.Operation = o
		return true
	})
	for key, set := range map[string]func(string){
		"logging.googleapis.com/trace":    func(v string) { e.Trace = v },
		"logging.googleapis.com/spanId":   func(v string) { e.SpanId = v },
		"logging.googleapis.com/insertId": func(v string) { e.InsertId = v },
	} {
		if v, ok := fields[key].(string); ok {
			set(v)
			delete(fields, key)
		}
	}
	if v, ok := fields["logging.googleapis.com/trace_sampled"].(bool); ok {
		e.TraceSampled = v
		delete(fields, "logging.googleapis.com/trace_sampled")
	}
	if e.Trace != "" && !strings.HasPrefix(e.Trace, "projects/") {
		e.Trace = "projects/" + src.Project + "/traces/" + e.Trace
	}
	payload, err := structpb.NewStruct(fields)
	if err != nil {
		e.Payload = &loggingpb.LogEntry_TextPayload{TextPayload: string(line)}
		return e
	}
	e.Payload = &loggingpb.LogEntry_JsonPayload{JsonPayload: payload}
	return e
}

// severityOf reads a severity written as a name (any case) or a number.
func severityOf(v any) ltype.LogSeverity {
	switch x := v.(type) {
	case string:
		if n, ok := ltype.LogSeverity_value[strings.ToUpper(x)]; ok {
			return ltype.LogSeverity(n)
		}
		if strings.EqualFold(x, "warn") {
			return ltype.LogSeverity_WARNING
		}
		if n, err := strconv.Atoi(x); err == nil {
			return ltype.LogSeverity(n)
		}
	case float64:
		return ltype.LogSeverity(int32(x))
	}
	return ltype.LogSeverity_DEFAULT
}

// Request is a request a service answered, for its request log.
type Request struct {
	Method, URL, UserAgent, RemoteIP, Referer, Protocol string
	// TraceHeader is X-Cloud-Trace-Context: TRACE_ID/SPAN_ID;o=1.
	TraceHeader  string
	RequestSize  int64
	Status       int
	ResponseSize int64
	Latency      time.Duration
}

// RequestEntry is the entry Cloud Run writes to run.googleapis.com/requests
// for a request: severity from the status, the request in httpRequest, and
// its trace.
func RequestEntry(src Source, r Request, now time.Time) *loggingpb.LogEntry {
	sev := ltype.LogSeverity_INFO
	switch {
	case r.Status >= 500:
		sev = ltype.LogSeverity_ERROR
	case r.Status >= 400:
		sev = ltype.LogSeverity_WARNING
	}
	e := &loggingpb.LogEntry{
		LogName:   logName(src.Project, "run.googleapis.com/requests"),
		Resource:  src.Resource,
		Timestamp: timestamppb.New(now),
		Severity:  sev,
		Labels:    src.Labels,
		HttpRequest: &ltype.HttpRequest{
			RequestMethod: r.Method, RequestUrl: r.URL, RequestSize: r.RequestSize, Status: int32(r.Status),
			ResponseSize: r.ResponseSize, UserAgent: r.UserAgent, RemoteIp: r.RemoteIP, Referer: r.Referer,
			Latency: durationpb.New(r.Latency), Protocol: r.Protocol,
		},
	}
	if r.TraceHeader != "" {
		trace, rest, _ := strings.Cut(r.TraceHeader, "/")
		span, opts, _ := strings.Cut(rest, ";")
		if trace != "" {
			e.Trace = "projects/" + src.Project + "/traces/" + trace
			e.SpanId = span
			e.TraceSampled = opts == "o=1"
		}
	}
	return e
}
