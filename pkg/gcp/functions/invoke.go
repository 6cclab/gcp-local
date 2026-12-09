package functions

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/events"
	"github.com/6cclab/stackyard/pkg/gcp/firestore"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/logging"
	"github.com/6cclab/stackyard/pkg/gcp/run"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/functions/apiv2/functionspb"
	"cloud.google.com/go/run/apiv2/runpb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/grpc/status"
)

// eventPath is where Pub/Sub pushes events for a function:
// /_eventarc/projects/{p}/locations/{l}/functions/{f}.
const eventPath = "/_eventarc/"

// FunctionStatusHeader, on the answer to an event delivery, is the status
// the function answered with.
const FunctionStatusHeader = "X-Local-Stack-Function-Status"

// maxRequestBytes caps a request body, as Cloud Run does (32 MiB).
const maxRequestBytes = 32 << 20

// serveInvoke answers calls to functions (/{project}/{region}/{function}/...)
// and Pub/Sub event deliveries.
func (s *Service) serveInvoke(w http.ResponseWriter, r *http.Request) {
	if project, id, ok := firestore.ParseEventPath(r.URL.Path); ok && r.Method == http.MethodPost {
		s.serveFirestoreEvent(w, r, project, id)
		return
	}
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
	s.serveHTTPBody(w, r, n, path)
}

func (s *Service) serveHTTPBody(w http.ResponseWriter, r *http.Request, n functionName, path string) {
	var body []byte
	var err error
	if r.Body != nil {
		body, err = io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
	}
	if err != nil {
		http.Error(w, "Couldn't read the request body.", http.StatusBadRequest)
		return
	}
	if len(body) > maxRequestBytes {
		http.Error(w, "The request body is larger than 32 MiB.", http.StatusRequestEntityTooLarge)
		return
	}
	s.invokeHTTP(w, r, n, path, body)
}

// serveFirestoreEvent passes a Firestore event to the function whose trigger
// it's for, as Eventarc delivers it: Firestore has already fixed the event's
// headers and decoded its protobuf data, and retries when this answers an
// error and the function's retry policy asks for it.
func (s *Service) serveFirestoreEvent(w http.ResponseWriter, r *http.Request, project, id string) {
	if s.opts.Invoker != nil && !run.IsInternal(r, s.opts.InternalKey) {
		http.Error(w, "This function accepts internal event deliveries.", http.StatusForbidden)
		return
	}
	s.mu.Lock()
	var rec *record
	if db, err := s.db(project); err == nil {
		recs, _ := s.listLocked(db, "")
		for _, x := range recs {
			if x.trigger.Firestore == id {
				rec = x
			}
		}
	}
	s.mu.Unlock()
	if rec == nil {
		w.WriteHeader(http.StatusNoContent) // a trigger no function has any more
		return
	}
	n, _ := parseFunctionName(rec.fn.Name)
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes))
	if err != nil {
		http.Error(w, "Couldn't read the request body.", http.StatusBadRequest)
		return
	}
	h := http.Header{}
	for k, v := range r.Header {
		if strings.HasPrefix(strings.ToLower(k), "ce-") {
			h[k] = v
		}
	}
	h.Set("Ce-Location", rec.fn.EventTrigger.GetTriggerRegion())
	h.Set("Content-Type", "application/protobuf")
	rec2 := &statusRecorder{header: http.Header{}}
	s.forward(rec2, r, n, "/", h, body)
	if rec2.code >= 300 {
		w.WriteHeader(rec2.code)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// serveEvent turns a Pub/Sub push into the CloudEvent Eventarc would send
// (a Pub/Sub message, or a Cloud Storage change for storage triggers), and
// calls the function with it. Without a retry policy, failures are
// acknowledged anyway, as Eventarc does; with RETRY_POLICY_RETRY they're
// returned to Pub/Sub, which redelivers with backoff.
func (s *Service) serveEvent(w http.ResponseWriter, r *http.Request, name string) {
	if s.opts.Invoker != nil && !run.IsInternal(r, s.opts.InternalKey) {
		http.Error(w, "This function accepts internal event deliveries.", http.StatusForbidden)
		return
	}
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
	if rec.trigger.Eventarc != "" && !fromConsole(push) {
		// Eventarc delivers this trigger's events; a push here is from an
		// older subscription, so acknowledge it rather than run it twice.
		w.WriteHeader(http.StatusNoContent)
		return
	}
	headers, body, err := events.FromPubSubPush(push, rec.fn.EventTrigger.PubsubTopic)
	if triggerBucket(rec.fn.EventTrigger) != "" {
		headers, body, err = events.FromStorageNotification(push)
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
	// The function's own status, for callers other than Pub/Sub (the
	// console's Invoke), which the acknowledgement below would hide.
	w.Header().Set(FunctionStatusHeader, strconv.Itoa(rec2.code))
	if rec.fn.EventTrigger.RetryPolicy != functionspb.EventTrigger_RETRY_POLICY_RETRY || rec2.code < 300 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.WriteHeader(rec2.code)
}

// consoleSubscription names the console's Invoke as the sender of a push
// (web/src/lib/invoke.ts). It never exists in Pub/Sub.
const consoleSubscription = "/subscriptions/gcp-local-console"

// fromConsole reports whether a push came from the console's Invoke.
func fromConsole(push []byte) bool {
	var p struct {
		Subscription string `json:"subscription"`
	}
	return json.Unmarshal(push, &p) == nil && strings.HasSuffix(p.Subscription, consoleSubscription)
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

func (s *Service) invokeHTTP(w http.ResponseWriter, r *http.Request, n functionName, path string, body []byte) {
	s.mu.Lock()
	_, rec, err := s.loadLocked(n)
	s.mu.Unlock()
	if err != nil {
		http.Error(w, fmt.Sprintf("Function %s doesn't exist.", n.ID), http.StatusNotFound)
		return
	}
	sc := rec.fn.GetServiceConfig()
	ingress := runpb.IngressTraffic_INGRESS_TRAFFIC_ALL
	switch sc.GetIngressSettings() {
	case functionspb.ServiceConfig_ALLOW_INTERNAL_ONLY:
		ingress = runpb.IngressTraffic_INGRESS_TRAFFIC_INTERNAL_ONLY
	case functionspb.ServiceConfig_ALLOW_INTERNAL_AND_GCLB:
		ingress = runpb.IngressTraffic_INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER
	}
	if !run.AllowsIngress(r, s.opts.InternalKey, ingress) {
		http.NotFound(w, r)
		return
	}
	permission := "run.routes.invoke"
	if rec.fn.Environment == functionspb.Environment_GEN_1 {
		permission = "cloudfunctions.functions.invoke"
	}
	if !iamcheck.AllowsInvoker(r, s.opts.Invoker, s.opts.IDTokens, permission, n.String(), "functions", sc.GetUri(), "https://"+functionHost(n)) {
		http.Error(w, "Your client does not have permission to get URL "+r.URL.Path+" from this server.", http.StatusForbidden)
		return
	}
	s.forwardRecord(w, r, n, rec, path, r.Header, body)
}

// forward sends a trusted event to the current function revision.
func (s *Service) forward(w http.ResponseWriter, r *http.Request, n functionName, path string, header http.Header, body []byte) {
	s.mu.Lock()
	_, rec, err := s.loadLocked(n)
	s.mu.Unlock()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.forwardRecord(w, r, n, rec, path, header, body)
}

func (s *Service) forwardRecord(w http.ResponseWriter, r *http.Request, n functionName, rec *record, path string, header http.Header, body []byte) {
	if rec.fn.State == functionspb.Function_DELETING {
		http.NotFound(w, r)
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
	if rec.fn.Environment == functionspb.Environment_GEN_1 && rec.fn.GetEventTrigger() != nil && header.Get("Ce-Id") != "" {
		var err error
		header, body, err = legacyEvent(rec.fn, header, body)
		if err != nil {
			http.Error(w, "Invalid background event.", http.StatusBadRequest)
			return
		}
	}
	src := functionSource(n, rec.fn)
	req := s.instanceRequest(n, rec)
	req.Path, req.RawQuery, req.Header, req.Body = path, r.URL.RawQuery, header, body
	req.Timeout = time.Duration(rec.fn.GetServiceConfig().GetTimeoutSeconds()) * time.Second
	if s.opts.Logs != nil {
		req.Done = func(code int, size int64, latency time.Duration) {
			ip := r.RemoteAddr
			if host, _, err := net.SplitHostPort(ip); err == nil {
				ip = host
			}
			s.opts.Logs.Write(logging.RequestEntry(src, logging.Request{
				Method: r.Method, URL: "http://" + r.Host + r.URL.RequestURI(), UserAgent: r.UserAgent(), Referer: r.Referer(),
				RemoteIP: ip, Protocol: r.Proto, TraceHeader: header.Get("X-Cloud-Trace-Context"),
				RequestSize: int64(len(body)), Status: code, ResponseSize: size, Latency: latency,
			}, s.opts.Now()))
		}
	}
	if s.opts.Metrics != nil {
		log := req.Done
		req.Done = func(code int, size int64, latency time.Duration) {
			if log != nil {
				log(code, size, latency)
			}
			status, trigger := "ok", "HTTP_TRIGGER"
			if code >= 400 {
				status = "error"
			}
			if rec.fn.GetEventTrigger() != nil {
				trigger = "EVENT_TRIGGER"
			}
			labels := map[string]string{"status": status, "trigger_type": trigger,
				"memory": strings.TrimSuffix(strings.TrimSuffix(rec.fn.GetServiceConfig().GetAvailableMemory(), "Mi"), "M")}
			base := gcplocal.ServiceMetric{Project: n.Project, ResourceType: "cloud_function", Labels: labels,
				ResourceLabels: map[string]string{"function_name": n.ID, "region": n.Location}}
			count, elapsed := base, base
			count.Type, count.Value = "cloudfunctions.googleapis.com/function/execution_count", 1
			elapsed.Type, elapsed.Value = "cloudfunctions.googleapis.com/function/execution_times", float64(latency.Nanoseconds())
			s.opts.Metrics(count, elapsed)
		}
	}
	s.pool.Forward(w, r, n.String(), req)
}

// functionSource is what a function's logs are about: as Cloud Run
// functions run on Cloud Run, the revision of a service named after the
// function.
func functionSource(n functionName, f *functionspb.Function) logging.Source {
	revision := f.GetServiceConfig().GetRevision()
	if revision == "" {
		revision = n.serviceID()
	}
	return logging.Source{Project: n.Project, Resource: &monitoredres.MonitoredResource{Type: "cloud_run_revision", Labels: map[string]string{
		"project_id": n.Project, "service_name": n.serviceID(), "revision_name": revision, "location": n.Location, "configuration_name": n.serviceID(),
	}}}
}

func firstMessage(f *functionspb.Function) string {
	if len(f.StateMessages) > 0 {
		return f.StateMessages[0].Message
	}
	return "no details"
}

// containerEnv is a function's environment: what Cloud Run sets, gcp-local's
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
	env["PORT"] = containers.DefaultPort
	if f.Environment == functionspb.Environment_GEN_1 {
		env["FUNCTION_NAME"] = n.ID
		env["FUNCTION_REGION"] = n.Location
	} else {
		env["K_SERVICE"] = n.serviceID()
		env["K_REVISION"] = sc.GetRevision()
		env["K_CONFIGURATION"] = n.serviceID()
	}
	env["FUNCTION_TARGET"] = f.GetBuildConfig().GetEntryPoint()
	env["FUNCTION_SIGNATURE_TYPE"] = signatureType(f)
	env["GOOGLE_CLOUD_PROJECT"] = n.Project
	return env, nil
}
