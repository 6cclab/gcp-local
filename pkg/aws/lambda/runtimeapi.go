package lambda

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/containers"
)

// The Lambda Runtime API (version 2018-06-01), hosted per container. The
// base images' /lambda-entrypoint.sh runs the runtime directly when
// AWS_LAMBDA_RUNTIME_API is set, and wraps it in the Runtime Interface
// Emulator (RIE) when it isn't. The RIE returns a streaming response only
// when the function finishes, so a streaming invocation runs in a container
// that talks to this server instead, and the server hands each chunk to the
// caller as the function writes it.
//
// One listener serves two faces. The runtime in the container uses the
// Runtime API paths. aws-local's container pool sends each invocation to
// invokePath, the same path the RIE serves, and gets the response back as
// the function writes it, with a function's late error in HTTP trailers.
const (
	runtimeBase = "/2018-06-01/runtime"

	// maxBufferedResponse is Lambda's 6 MB limit on a response the function
	// returns in one piece, and maxStreamedResponse the limit on a streamed one.
	maxBufferedResponse = 6291556
	maxStreamedResponse = 20 << 20

	errorTypeHeader = "Lambda-Runtime-Function-Error-Type"
	errorBodyHeader = "Lambda-Runtime-Function-Error-Body"
	// restartHeader tells the service the container can't take another
	// invocation (it timed out, exited or failed to start) and must be replaced.
	restartHeader = "X-Aws-Local-Restart"
)

// runtimeHooks observe an invocation; both may be nil.
type runtimeHooks struct {
	// Start runs when the runtime takes the invocation.
	Start func(id string)
	// Done runs once the invocation has ended, before its caller sees the end.
	// errorType is empty on success.
	Done func(id string, took time.Duration, errorType string)
}

// runtimeAPI is the Runtime API of one container.
type runtimeAPI struct {
	function string        // the invoked function ARN
	timeout  time.Duration // the function's timeout
	now      func() time.Time
	after    func(time.Duration) <-chan time.Time
	trace    func() string
	hooks    runtimeHooks

	queue chan *invocation // invocations waiting for the runtime's next call

	mu        sync.Mutex
	active    map[string]*invocation
	failure   *runtimeFailure // set once the container can no longer serve
	broken    chan struct{}   // closed with failure
	closed    chan struct{}
	closeOnce sync.Once
}

// runtimeFailure is why a container can't serve: the runtime reported an
// initialization error, exited, or missed a deadline.
type runtimeFailure struct {
	errorType string
	body      []byte
}

type invocation struct {
	id      string
	payload []byte
	header  http.Header // the caller's request headers
	w       http.ResponseWriter
	ctx     context.Context

	mu         sync.Mutex
	headerSent bool
	finished   bool
	streaming  bool
	deadline   time.Time
	done       chan struct{}
	errorType  string
}

func newRuntimeAPI(function string, timeout time.Duration, now func() time.Time, hooks runtimeHooks) *runtimeAPI {
	return &runtimeAPI{
		function: function, timeout: timeout, now: now, hooks: hooks, after: time.After,
		trace: func() string {
			return "Root=1-" + strconv.FormatInt(now().Unix(), 16) + "-" + strings.ReplaceAll(protocol.RequestID(), "-", "")[:24] + ";Sampled=0"
		},
		queue: make(chan *invocation), active: map[string]*invocation{},
		broken: make(chan struct{}), closed: make(chan struct{}),
	}
}

// Handler serves the Runtime API and the invocation path.
func (a *runtimeAPI) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+runtimeBase+"/invocation/next", a.next)
	mux.HandleFunc("POST "+runtimeBase+"/invocation/{id}/response", a.response)
	mux.HandleFunc("POST "+runtimeBase+"/invocation/{id}/error", a.invocationError)
	mux.HandleFunc("POST "+runtimeBase+"/init/error", a.initError)
	mux.HandleFunc("POST "+invocationPath, a.invoke)
	return mux
}

// Close stops serving: waiting calls return and later invocations fail.
func (a *runtimeAPI) Close() { a.closeOnce.Do(func() { close(a.closed) }) }

// Exited records that the container's process has ended. Its callers get
// AWS's Runtime.ExitError.
func (a *runtimeAPI) Exited() {
	a.fail("Runtime.ExitError", "Runtime exited without providing a reason")
}

func (a *runtimeAPI) fail(errorType, message string) {
	body, _ := json.Marshal(doc{"errorMessage": message, "errorType": errorType})
	a.failWith(errorType, body)
}

func (a *runtimeAPI) failWith(errorType string, body []byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failure == nil {
		a.failure = &runtimeFailure{errorType, body}
		close(a.broken)
	}
}

func (a *runtimeAPI) failed() *runtimeFailure {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.failure
}

// invoke is the caller's side: it hands the payload to the runtime and
// writes the response as the runtime sends it.
func (a *runtimeAPI) invoke(w http.ResponseWriter, r *http.Request) {
	payload, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 72<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	inv := &invocation{id: protocol.RequestID(), payload: payload, header: r.Header, w: w, ctx: r.Context(), done: make(chan struct{})}
	if f := a.failed(); f != nil {
		inv.terminate(f.errorType, f.body, true)
		return
	}
	select {
	case a.queue <- inv:
	case <-r.Context().Done():
		return
	case <-a.broken:
		f := a.failed()
		inv.terminate(f.errorType, f.body, true)
		return
	case <-a.closed:
		http.Error(w, "The runtime was stopped.", http.StatusServiceUnavailable)
		return
	}
	started := a.now()
	if a.hooks.Start != nil {
		a.hooks.Start(inv.id)
	}
	select {
	case <-inv.done:
	case <-a.after(a.timeout):
		inv.terminate("Sandbox.Timedout", timeoutBody(started, inv.id, a.timeout), true)
		a.failWith("Sandbox.Timedout", timeoutBody(started, inv.id, a.timeout))
	case <-r.Context().Done():
		inv.abandon()
	case <-a.broken:
		f := a.failed()
		inv.terminate(f.errorType, f.body, true)
	case <-a.closed:
		inv.terminate("Runtime.ExitError", []byte(`{"errorMessage":"The runtime was stopped.","errorType":"Runtime.ExitError"}`), true)
	}
	a.mu.Lock()
	delete(a.active, inv.id)
	a.mu.Unlock()
	if a.hooks.Done != nil {
		a.hooks.Done(inv.id, a.now().Sub(started), inv.failedWith())
	}
}

func timeoutBody(start time.Time, id string, timeout time.Duration) []byte {
	body, _ := json.Marshal(doc{"errorMessage": fmt.Sprintf("%s %s Task timed out after %.2f seconds", start.UTC().Format("2006-01-02T15:04:05.000Z"), id, timeout.Seconds())})
	return body
}

// next is the runtime asking for work.
func (a *runtimeAPI) next(w http.ResponseWriter, r *http.Request) {
	for {
		select {
		case inv := <-a.queue:
			if inv.ctx.Err() != nil {
				continue // the caller gave up while the runtime was starting
			}
			inv.mu.Lock()
			inv.deadline = a.now().Add(a.timeout)
			inv.mu.Unlock()
			a.mu.Lock()
			a.active[inv.id] = inv
			a.mu.Unlock()
			h := w.Header()
			h.Set("Content-Type", "application/json")
			h.Set("Lambda-Runtime-Aws-Request-Id", inv.id)
			h.Set("Lambda-Runtime-Deadline-Ms", strconv.FormatInt(inv.deadline.UnixMilli(), 10))
			h.Set("Lambda-Runtime-Invoked-Function-Arn", a.function)
			trace := inv.header.Get("X-Amzn-Trace-Id")
			if trace == "" {
				trace = a.trace()
			}
			h.Set("Lambda-Runtime-Trace-Id", trace)
			if c := inv.header.Get("X-Amz-Client-Context"); c != "" {
				h.Set("Lambda-Runtime-Client-Context", c)
			}
			if c := inv.header.Get("X-Amz-Cognito-Identity"); c != "" {
				h.Set("Lambda-Runtime-Cognito-Identity", c)
			}
			w.Write(inv.payload)
			return
		case <-r.Context().Done():
			return
		case <-a.closed:
			http.Error(w, "The runtime was stopped.", http.StatusServiceUnavailable)
			return
		}
	}
}

func (a *runtimeAPI) claim(w http.ResponseWriter, id string) *invocation {
	a.mu.Lock()
	inv := a.active[id]
	a.mu.Unlock()
	if inv == nil {
		writeRuntimeError(w, http.StatusBadRequest, "InvalidRequestID", "Invalid request ID")
		return nil
	}
	return inv
}

func writeRuntimeError(w http.ResponseWriter, status int, errorType, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(doc{"errorMessage": message, "errorType": errorType})
}

func writeAccepted(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	io.WriteString(w, `{"status":"OK"}`+"\n")
}

// response is the runtime returning the function's output, either in one
// request or as a stream (Lambda-Runtime-Function-Response-Mode: streaming).
func (a *runtimeAPI) response(w http.ResponseWriter, r *http.Request) {
	inv := a.claim(w, r.PathValue("id"))
	if inv == nil {
		return
	}
	streaming := r.Header.Get("Lambda-Runtime-Function-Response-Mode") == "streaming"
	limit := maxBufferedResponse
	if streaming {
		limit = maxStreamedResponse
	}
	tooLarge := func() {
		message := fmt.Sprintf("Response payload size exceeded maximum allowed payload size (%d bytes).", limit)
		body, _ := json.Marshal(doc{"errorMessage": message, "errorType": "Function.ResponseSizeTooLarge"})
		inv.terminate("Function.ResponseSizeTooLarge", body, false)
		writeRuntimeError(w, http.StatusRequestEntityTooLarge, "PayloadTooLarge", fmt.Sprintf("Exceeded maximum allowed payload size (%d bytes).", limit))
	}
	if !streaming {
		body, err := io.ReadAll(io.LimitReader(r.Body, int64(limit)+1))
		if err != nil {
			writeRuntimeError(w, http.StatusBadRequest, "InvalidRequest", err.Error())
			return
		}
		if len(body) > limit {
			tooLarge()
			return
		}
		if !inv.write(body, false) {
			writeRuntimeError(w, http.StatusBadRequest, "InvalidStateTransition", "Invocation has already ended")
			return
		}
		inv.complete("", nil)
		writeAccepted(w)
		return
	}
	var sent int
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Body.Read(buf)
		if n > 0 {
			if sent += n; sent > limit {
				tooLarge()
				return
			}
			if !inv.write(buf[:n], true) {
				io.Copy(io.Discard, r.Body)
				writeRuntimeError(w, http.StatusBadRequest, "InvalidStateTransition", "Invocation has already ended")
				return
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			inv.terminate("Runtime.StreamError", []byte(`{"errorMessage":"The response stream ended before it finished.","errorType":"Runtime.StreamError"}`), false)
			return
		}
	}
	// The runtime reports a failure after it has started the stream in
	// trailers.
	inv.complete(r.Trailer.Get(errorTypeHeader), []byte(r.Trailer.Get(errorBodyHeader)))
	writeAccepted(w)
}

// invocationError is the runtime reporting that the function failed.
func (a *runtimeAPI) invocationError(w http.ResponseWriter, r *http.Request) {
	inv := a.claim(w, r.PathValue("id"))
	if inv == nil {
		return
	}
	errorType := r.Header.Get(errorTypeHeader)
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if !json.Valid(body) {
		body, _ = json.Marshal(doc{"errorMessage": string(body), "errorType": errorType})
	}
	if !inv.terminate(errorType, body, false) {
		writeRuntimeError(w, http.StatusBadRequest, "InvalidStateTransition", "Invocation has already ended")
		return
	}
	writeAccepted(w)
}

// initError is the runtime reporting that it couldn't start.
func (a *runtimeAPI) initError(w http.ResponseWriter, r *http.Request) {
	errorType := r.Header.Get(errorTypeHeader)
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if !json.Valid(body) {
		body, _ = json.Marshal(doc{"errorMessage": string(body), "errorType": errorType})
	}
	a.failWith(errorType, body)
	writeAccepted(w)
}

// write sends output to the caller, starting the response on the first call.
// It reports false once the invocation has ended.
func (inv *invocation) write(p []byte, streaming bool) bool {
	inv.mu.Lock()
	defer inv.mu.Unlock()
	if inv.finished {
		return false
	}
	if !inv.headerSent {
		h := inv.w.Header()
		h.Set("Content-Type", "application/octet-stream")
		if streaming {
			h.Set("Lambda-Runtime-Function-Response-Mode", "streaming")
			h.Set("Trailer", errorTypeHeader+", "+errorBodyHeader)
		}
		inv.w.WriteHeader(http.StatusOK)
		inv.headerSent, inv.streaming = true, streaming
	}
	if _, err := inv.w.Write(p); err == nil {
		http.NewResponseController(inv.w).Flush()
	}
	return true
}

// complete ends the response. A failure the runtime reported after streaming
// started goes out as trailers.
func (inv *invocation) complete(errorType string, errorBody []byte) {
	inv.mu.Lock()
	defer inv.mu.Unlock()
	if inv.finished {
		return
	}
	if !inv.headerSent {
		inv.w.WriteHeader(http.StatusOK)
		inv.headerSent = true
	}
	if errorType != "" {
		inv.errorType = errorType
		if inv.streaming {
			inv.w.Header().Set(errorTypeHeader, errorType)
			inv.w.Header().Set(errorBodyHeader, string(errorBody))
		}
	}
	inv.finish()
}

// terminate ends the invocation with an error. Before any output it is a
// normal response with the error type in a header, as the RIE answers; after
// output has started it ends the stream with trailers. It reports whether it
// ended the invocation.
func (inv *invocation) terminate(errorType string, body []byte, restart bool) bool {
	inv.mu.Lock()
	defer inv.mu.Unlock()
	if inv.finished {
		return false
	}
	inv.errorType = errorType
	if errorType == "" {
		inv.errorType = "Unhandled"
	}
	if inv.headerSent {
		if inv.streaming {
			inv.w.Header().Set(errorTypeHeader, inv.errorType)
			inv.w.Header().Set(errorBodyHeader, base64.StdEncoding.EncodeToString(body))
		}
	} else {
		h := inv.w.Header()
		h.Set("Content-Type", "application/json")
		h.Set(errorTypeHeader, inv.errorType)
		if restart {
			h.Set(restartHeader, "1")
		}
		inv.w.WriteHeader(http.StatusOK)
		inv.w.Write(body)
		inv.headerSent = true
	}
	inv.finish()
	return true
}

// abandon ends an invocation whose caller has gone.
func (inv *invocation) abandon() {
	inv.mu.Lock()
	defer inv.mu.Unlock()
	inv.finish()
}

func (inv *invocation) finish() {
	if !inv.finished {
		inv.finished = true
		close(inv.done)
	}
}

func (inv *invocation) failedWith() string {
	inv.mu.Lock()
	defer inv.mu.Unlock()
	return inv.errorType
}

// runtimeListener listens where a container can reach the Runtime API, and
// returns the host:port the container is given. For Docker it listens on
// loopback (Docker Desktop, OrbStack and Colima forward host.docker.internal
// to the host's loopback), except on Linux, where host.docker.internal is the
// default bridge's gateway address and aws-local listens there instead. It
// never listens on every interface.
func runtimeListener(ctx context.Context, rt containers.Runtime) (net.Listener, string, error) {
	docker, ok := rt.(*containers.Docker)
	if !ok {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return nil, "", err
		}
		return ln, ln.Addr().String(), nil
	}
	host := "127.0.0.1"
	if runtime.GOOS == "linux" {
		if gateway := bridgeGateway(ctx, docker); gateway != "" {
			host = gateway
		}
	}
	ln, err := net.Listen("tcp4", net.JoinHostPort(host, "0"))
	if err != nil {
		return nil, "", err
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return ln, net.JoinHostPort("host.docker.internal", port), nil
}

// bridgeGateway is the address of Docker's default bridge on the host.
func bridgeGateway(ctx context.Context, docker *containers.Docker) string {
	binary := docker.Binary
	if binary == "" {
		binary = "docker"
	}
	out, err := exec.CommandContext(ctx, binary, "network", "inspect", "bridge", "--format", "{{range .IPAM.Config}}{{.Gateway}} {{end}}").Output()
	if err != nil {
		return ""
	}
	for _, field := range strings.Fields(string(bytes.TrimSpace(out))) {
		if ip := net.ParseIP(field); ip != nil && ip.To4() != nil {
			return field
		}
	}
	return ""
}
