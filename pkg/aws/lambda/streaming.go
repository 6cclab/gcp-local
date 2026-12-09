package lambda

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"

	"github.com/6cclab/stackyard/pkg/aws/kinesis"
)

// A streaming invocation (InvokeWithResponseStream, or a RESPONSE_STREAM
// function URL) runs in a container that talks to a Runtime API hosted by
// aws-local (see runtimeapi.go), so the function's output reaches the client
// as the function writes it, in chunks of at most streamChunkSize.
const streamChunkSize = 32 << 10

// httpIntegrationPrelude separates the JSON metadata from the body in
// the output of awslambda.HttpResponseStream.from.
var httpIntegrationPrelude = bytes.Repeat([]byte{0}, 8)

// maxPrelude bounds how much output a function URL holds back while it looks
// for the prelude's separator.
const maxPrelude = 64 << 10

func writeEventFrame(w http.ResponseWriter, eventType, contentType string, payload []byte) error {
	headers := [][2]string{{":message-type", "event"}, {":event-type", eventType}, {":content-type", contentType}}
	if _, err := w.Write(kinesis.EventFrame(headers, payload)); err != nil {
		return err
	}
	return http.NewResponseController(w).Flush()
}

// liveSink receives a streaming invocation's output as the function writes it.
type liveSink interface {
	// Begin is called once, before the first Write, when the invocation has
	// output to send.
	Begin(version string)
	Write(p []byte) error
}

type liveSinkKey struct{}

// withLiveSink asks an invocation made with ctx to stream its output to sink.
func withLiveSink(ctx context.Context, sink liveSink) context.Context {
	return context.WithValue(ctx, liveSinkKey{}, sink)
}

func liveSinkFrom(ctx context.Context) liveSink {
	sink, _ := ctx.Value(liveSinkKey{}).(liveSink)
	return sink
}

// liveOutput is the response writer the container pool copies a streaming
// invocation's response to. It passes the function's output to the sink and
// keeps what the sink must not see: a platform failure's message, and the
// error a function reports in trailers after it started writing.
type liveOutput struct {
	sink liveSink
	// hold keeps the error a function reports before it writes anything out
	// of the sink, for callers that answer a failed function themselves.
	hold bool
	// clientContext is the caller's client context, as the
	// X-Amz-Client-Context header carries it (base64 JSON).
	clientContext string
	version       string

	header    http.Header
	status    int
	begun     bool
	errorType string
	errorBody bytes.Buffer // a failure's body, up to 1 MiB
}

func newLiveOutput(sink liveSink, hold bool) *liveOutput {
	return &liveOutput{sink: sink, hold: hold, header: http.Header{}}
}

func (l *liveOutput) Header() http.Header { return l.header }
func (l *liveOutput) Flush()              {}

func (l *liveOutput) WriteHeader(code int) {
	if l.status != 0 {
		return
	}
	l.status = code
	l.errorType = l.header.Get(errorTypeHeader)
	if code == http.StatusOK && !(l.hold && l.errorType != "") {
		l.begun = true
		l.sink.Begin(l.version)
	}
}

func (l *liveOutput) Write(p []byte) (int, error) {
	if l.status == 0 {
		l.WriteHeader(http.StatusOK)
	}
	if (l.errorType != "" || l.status != http.StatusOK) && l.errorBody.Len() < 1<<20 {
		l.errorBody.Write(p)
	}
	if l.begun {
		if err := l.sink.Write(p); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// failure is the message of a response the container never answered
// properly, or "" when it did.
func (l *liveOutput) failure() string {
	switch l.status {
	case http.StatusOK:
		return ""
	case 0:
		return "The function container sent no response."
	}
	return l.errorBody.String()
}

// functionError returns the error the function reported, in a header before
// it wrote anything or in trailers after, and its message.
func (l *liveOutput) functionError() (errorType, message string) {
	body := l.errorBody.Bytes()
	errorType = l.errorType
	if errorType == "" {
		errorType = l.header.Get(http.TrailerPrefix + errorTypeHeader)
		if errorType == "" {
			return "", ""
		}
		body, _ = base64.StdEncoding.DecodeString(l.header.Get(http.TrailerPrefix + errorBodyHeader))
	}
	var details struct {
		ErrorMessage string `json:"errorMessage"`
	}
	json.Unmarshal(body, &details)
	return errorType, details.ErrorMessage
}

// errorCode is the ErrorCode of InvokeComplete: the platform's own code for a
// platform failure, and Unhandled for an error the function raised.
func errorCode(errorType string) string {
	for _, prefix := range []string{"Runtime.", "Sandbox.", "Function."} {
		if len(errorType) > len(prefix) && errorType[:len(prefix)] == prefix {
			return errorType
		}
	}
	return "Unhandled"
}

// eventSink answers InvokeWithResponseStream: PayloadChunk events as the
// function writes, then InvokeComplete.
type eventSink struct {
	w     http.ResponseWriter
	begun bool
}

func (e *eventSink) Begin(version string) {
	if e.begun {
		return
	}
	e.begun = true
	e.w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
	if version != "" {
		e.w.Header().Set("X-Amz-Executed-Version", version)
	}
	e.w.WriteHeader(http.StatusOK)
	http.NewResponseController(e.w).Flush()
}

func (e *eventSink) Write(p []byte) error {
	for len(p) > 0 {
		n := min(len(p), streamChunkSize)
		if err := writeEventFrame(e.w, "PayloadChunk", "application/octet-stream", p[:n]); err != nil {
			return err
		}
		p = p[n:]
	}
	return nil
}

// finish ends the stream with InvokeComplete, which carries the function's
// error and the log tail.
func (e *eventSink) finish(out doc) {
	e.Begin(out.str("ExecutedVersion"))
	complete := doc{}
	if code := out.str("ErrorCode"); code != "" {
		complete["ErrorCode"] = code
		if details := out.str("ErrorDetails"); details != "" {
			complete["ErrorDetails"] = details
		}
	}
	if log := out.str("LogResult"); log != "" {
		complete["LogResult"] = log
	}
	body, _ := json.Marshal(complete)
	writeEventFrame(e.w, "InvokeComplete", "application/json", body)
}

// writeInvokeStream answers InvokeWithResponseStream for an invocation that
// didn't stream (a dry run): its status, and no events.
func writeInvokeStream(w http.ResponseWriter, out doc) {
	w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
	if version := out.str("ExecutedVersion"); version != "" {
		w.Header().Set("X-Amz-Executed-Version", version)
	}
	w.WriteHeader(out.integer("StatusCode"))
}

// splitHTTPIntegration reads the prelude awslambda.HttpResponseStream.from
// writes before the body: a JSON object, then eight NUL bytes. Output without
// that prelude reports false.
func splitHTTPIntegration(output []byte) (status int, header http.Header, body []byte, ok bool) {
	end := bytes.Index(output, httpIntegrationPrelude)
	if end < 0 || output[0] != '{' {
		return 0, nil, output, false
	}
	var meta struct {
		StatusCode int               `json:"statusCode"`
		Headers    map[string]string `json:"headers"`
		Cookies    []string          `json:"cookies"`
	}
	if json.Unmarshal(output[:end], &meta) != nil {
		return 0, nil, output, false
	}
	status = http.StatusOK
	if meta.StatusCode >= 200 && meta.StatusCode <= 599 {
		status = meta.StatusCode
	}
	header = http.Header{}
	for name, value := range meta.Headers {
		header.Add(name, value)
	}
	for _, cookie := range meta.Cookies {
		header.Add("Set-Cookie", cookie)
	}
	return status, header, output[end+len(httpIntegrationPrelude):], true
}

// urlSink answers a RESPONSE_STREAM function URL with chunked HTTP. Output
// that starts with the prelude from HttpResponseStream.from sets the status,
// headers and cookies. Output that doesn't start with `{` is the body, and
// streams at once. Output that starts with `{` is held until the prelude's
// separator arrives; if the function finishes without one, it is a response
// in the buffered payload format 2.0 when it parses as one, and the body
// otherwise.
type urlSink struct {
	w       http.ResponseWriter
	held    []byte
	started bool
}

func (u *urlSink) Begin(string) {}

func (u *urlSink) Write(p []byte) error {
	if u.started {
		return u.send(p)
	}
	u.held = append(u.held, p...)
	switch {
	case u.held[0] != '{':
		return u.start(http.StatusOK, nil, u.held)
	case bytes.Contains(u.held, httpIntegrationPrelude):
		status, header, body, ok := splitHTTPIntegration(u.held)
		if !ok {
			status, header, body = http.StatusOK, nil, u.held
		}
		return u.start(status, header, body)
	case len(u.held) > maxPrelude:
		return u.start(http.StatusOK, nil, u.held)
	}
	return nil
}

// finish ends the response, deciding what output still held back means.
func (u *urlSink) finish() {
	if u.started {
		return
	}
	if len(u.held) == 0 {
		u.start(http.StatusOK, nil, nil)
		return
	}
	status, header, body, err := MapHTTPResponse(u.held)
	if err != nil {
		status, header, body = http.StatusOK, nil, u.held
	}
	u.start(status, header, body)
}

func (u *urlSink) start(status int, header http.Header, body []byte) error {
	u.started = true
	if header == nil {
		header = http.Header{"Content-Type": {"application/octet-stream"}}
	}
	for name, values := range header {
		for _, value := range values {
			u.w.Header().Add(name, value)
		}
	}
	u.w.WriteHeader(status)
	u.held = nil
	return u.send(body)
}

func (u *urlSink) send(p []byte) error {
	flusher := http.NewResponseController(u.w)
	for len(p) > 0 {
		n := min(len(p), streamChunkSize)
		if _, err := u.w.Write(p[:n]); err != nil {
			return err
		}
		flusher.Flush()
		p = p[n:]
	}
	return nil
}
