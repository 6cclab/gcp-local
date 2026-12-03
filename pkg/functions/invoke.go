package functions

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"cloud.google.com/go/functions/apiv2/functionspb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/grpc/status"
)

// eventPath is where Pub/Sub pushes events for a function:
// /_eventarc/projects/{p}/locations/{l}/functions/{f}.
const eventPath = "/_eventarc/"

// maxRequestBytes caps a request body, as Cloud Run does (32 MiB).
const maxRequestBytes = 32 << 20

// serveInvoke answers calls to functions (/{project}/{region}/{function}/...)
// and Pub/Sub event deliveries.
func (s *Service) serveInvoke(w http.ResponseWriter, r *http.Request) {
	if name, ok := strings.CutPrefix(r.URL.Path, eventPath); ok {
		s.serveEvent(w, r, name)
		return
	}
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 4)
	if len(parts) < 3 {
		http.Error(w, "No function here. Function URLs look like /PROJECT_ID/REGION/FUNCTION_ID.", http.StatusNotFound)
		return
	}
	n, err := parseFunctionName("projects/" + parts[0] + "/locations/" + parts[1] + "/functions/" + parts[2])
	if err != nil {
		http.Error(w, "No function here. Function URLs look like /PROJECT_ID/REGION/FUNCTION_ID.", http.StatusNotFound)
		return
	}
	path := "/"
	if len(parts) == 4 {
		path += parts[3]
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
	if err != nil {
		http.Error(w, "Couldn't read the request body.", http.StatusBadRequest)
		return
	}
	if len(body) > maxRequestBytes {
		http.Error(w, "The request body is larger than 32 MiB.", http.StatusRequestEntityTooLarge)
		return
	}
	s.forward(w, r, n, path, r.Header, body)
}

// serveEvent turns a Pub/Sub push into the CloudEvent Eventarc would send
// (a Pub/Sub message, or a Cloud Storage change for storage triggers), and
// calls the function with it. Without a retry policy, failures are
// acknowledged anyway, as Eventarc does; with RETRY_POLICY_RETRY they're
// returned to Pub/Sub, which redelivers with backoff.
func (s *Service) serveEvent(w http.ResponseWriter, r *http.Request, name string) {
	n, err := parseFunctionName(name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	s.mu.Lock()
	_, rec, err := s.loadLocked(n)
	s.mu.Unlock()
	if err != nil || rec.fn.GetEventTrigger() == nil {
		// The function is gone: acknowledge, so Pub/Sub stops delivering.
		w.WriteHeader(http.StatusNoContent)
		return
	}
	push, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes))
	if err != nil {
		http.Error(w, "Couldn't read the request body.", http.StatusBadRequest)
		return
	}
	headers, body, err := cloudEvent(push, rec.fn.EventTrigger.PubsubTopic)
	if triggerBucket(rec.fn.EventTrigger) != "" {
		headers, body, err = storageCloudEvent(push)
		if err == nil && headers["Ce-Type"] != rec.fn.EventTrigger.EventType {
			w.WriteHeader(http.StatusNoContent) // not an event this trigger wants
			return
		}
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	h := http.Header{}
	for k, v := range headers {
		h.Set(k, v)
	}
	rec2 := &statusRecorder{header: http.Header{}}
	s.forward(rec2, r, n, "/", h, body)
	if rec.fn.EventTrigger.RetryPolicy != functionspb.EventTrigger_RETRY_POLICY_RETRY || rec2.code < 300 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.WriteHeader(rec2.code)
}

// statusRecorder keeps only a response's status.
type statusRecorder struct {
	header http.Header
	code   int
}

func (r *statusRecorder) Header() http.Header         { return r.header }
func (r *statusRecorder) Write(b []byte) (int, error) { return len(b), nil }
func (r *statusRecorder) WriteHeader(code int) {
	if r.code == 0 {
		r.code = code
	}
}

// forward sends a request to the function's container, starting it first
// if needed.
func (s *Service) forward(w http.ResponseWriter, r *http.Request, n functionName, path string, header http.Header, body []byte) {
	s.mu.Lock()
	_, rec, err := s.loadLocked(n)
	s.mu.Unlock()
	if err != nil {
		http.Error(w, fmt.Sprintf("Function %s doesn't exist.", n.ID), http.StatusNotFound)
		return
	}
	if rec.image == "" {
		msg := fmt.Sprintf("Function %s is still deploying. Try again when the deploy finishes.", n.ID)
		if rec.fn.State == functionspb.Function_FAILED {
			msg = fmt.Sprintf("Function %s failed to deploy: %s", n.ID, firstMessage(rec.fn))
		}
		http.Error(w, msg, http.StatusServiceUnavailable)
		return
	}
	timeout := time.Duration(rec.fn.GetServiceConfig().GetTimeoutSeconds()) * time.Second
	if timeout <= 0 {
		timeout = time.Minute
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.opts.ColdStart+timeout)
	defer cancel()
	inst, addr, err := s.ensureRunning(ctx, n, rec)
	if err != nil {
		log.Printf("functions: start %s: %v", n, err)
		http.Error(w, fmt.Sprintf("Function %s couldn't start: %v", n.ID, err), http.StatusInternalServerError)
		return
	}

	target := "http://" + addr + path
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	// A new container accepts connections before the function listens, so
	// until it first answers, retry while the connection is refused or
	// dropped, up to the cold-start limit. Once it has answered, a dropped
	// connection means the function failed, and retrying could run it twice.
	startBy := time.Now().Add(s.opts.ColdStart)
	var res *http.Response
	for {
		req, err := http.NewRequestWithContext(ctx, r.Method, target, bytes.NewReader(body))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		for k, v := range header {
			if !hopHeader(k) {
				req.Header[k] = v
			}
		}
		req.Header.Set("X-Forwarded-Host", r.Host)
		res, err = (&http.Client{Timeout: timeout}).Do(req)
		if err == nil {
			break
		}
		if inst.answered.Load() || !notListening(err) || time.Now().After(startBy) || ctx.Err() != nil {
			http.Error(w, fmt.Sprintf("Function %s didn't answer: %v", n.ID, err), http.StatusBadGateway)
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	inst.answered.Store(true)
	defer res.Body.Close()
	for k, v := range res.Header {
		if !hopHeader(k) {
			w.Header()[k] = v
		}
	}
	w.WriteHeader(res.StatusCode)
	io.Copy(w, res.Body)
}

func firstMessage(f *functionspb.Function) string {
	if len(f.StateMessages) > 0 {
		return f.StateMessages[0].Message
	}
	return "no details"
}

// notListening reports whether a request failed because nothing was
// listening yet (as opposed to the function failing).
func notListening(err error) bool {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Timeout() {
		return false
	}
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || isOpDial(err) ||
		// net/http's unexported errServerClosedIdle: a pooled connection the
		// container dropped.
		strings.Contains(err.Error(), "server closed idle connection")
}

func isOpDial(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

func hopHeader(k string) bool {
	switch http.CanonicalHeaderKey(k) {
	case "Connection", "Keep-Alive", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade", "Content-Length":
		return true
	}
	return false
}

// ensureRunning returns the address of the function's container, starting
// one for its current image if none runs.
func (s *Service) ensureRunning(ctx context.Context, n functionName, rec *record) (*instance, string, error) {
	s.mu.Lock()
	inst, ok := s.instances[n.String()]
	if !ok {
		inst = &instance{}
		s.instances[n.String()] = inst
	}
	s.mu.Unlock()

	inst.mu.Lock()
	defer inst.mu.Unlock()
	if inst.addr != "" && inst.image == rec.image {
		return inst, inst.addr, nil
	}
	env, err := s.containerEnv(ctx, n, rec.fn)
	if err != nil {
		return nil, "", err
	}
	labels := map[string]string{"local-stack.state": s.stateKey, "local-stack.function": n.String()}
	addr, err := s.opts.Runtime.Start(ctx, rec.image, containerName(s.stateKey, n), env, labels)
	if err != nil {
		return nil, "", err
	}
	inst.addr, inst.image = addr, rec.image
	inst.answered.Store(false)
	return inst, addr, nil
}

// stopInstance removes a function's container; the next call starts a new one.
func (s *Service) stopInstance(ctx context.Context, n functionName) {
	s.mu.Lock()
	inst, ok := s.instances[n.String()]
	delete(s.instances, n.String())
	s.mu.Unlock()
	if !ok || s.opts.Runtime == nil {
		return
	}
	inst.mu.Lock()
	defer inst.mu.Unlock()
	if inst.addr != "" {
		s.opts.Runtime.Stop(ctx, containerName(s.stateKey, n))
		inst.addr = ""
	}
}

// containerEnv is a function's environment: what Cloud Run sets, local-stack's
// service addresses, the function's own variables, and its secrets.
func (s *Service) containerEnv(ctx context.Context, n functionName, f *functionspb.Function) (map[string]string, error) {
	env := map[string]string{}
	for k, v := range s.opts.ContainerEnv {
		env[k] = v
	}
	sc := f.GetServiceConfig()
	for k, v := range sc.GetEnvironmentVariables() {
		env[k] = v
	}
	for _, sv := range sc.GetSecretEnvironmentVariables() {
		if s.opts.Secrets == nil {
			return nil, fmt.Errorf("Secret Manager isn't running, so secret %s can't be read", sv.Secret)
		}
		project := sv.ProjectId
		if project == "" {
			project = n.Project
		}
		version := sv.Version
		if version == "" {
			version = "latest"
		}
		res, err := s.opts.Secrets.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{
			Name: "projects/" + project + "/secrets/" + sv.Secret + "/versions/" + version,
		})
		if err != nil {
			return nil, fmt.Errorf("secret %s (for %s) can't be read: %v", sv.Secret, sv.Key, status.Convert(err).Message())
		}
		env[sv.Key] = string(res.GetPayload().GetData())
	}
	env["PORT"] = containerPort
	env["K_SERVICE"] = n.ID
	env["K_REVISION"] = sc.GetRevision()
	env["K_CONFIGURATION"] = n.ID
	env["FUNCTION_TARGET"] = f.GetBuildConfig().GetEntryPoint()
	env["FUNCTION_SIGNATURE_TYPE"] = signatureType(f)
	env["GOOGLE_CLOUD_PROJECT"] = n.Project
	return env, nil
}
