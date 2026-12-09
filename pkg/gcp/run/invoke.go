package run

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/run/apiv2/runpb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/logging"
)

// maxRequestBytes caps a request body, as Cloud Run does (32 MiB).
const maxRequestBytes = 32 << 20

const notAService = "No service here. Service URLs look like /PROJECT_ID/REGION/SERVICE_ID, or http://SERVICE_ID.REGION.PROJECT_ID.localhost with this port."

// serveInvoke answers requests to services: at the root of
// {service}.{region}.{project}.localhost, or under /{project}/{region}/{service}.
func (s *Service) serveInvoke(w http.ResponseWriter, r *http.Request) {
	n, ok := parseHost(r.Host)
	tag, _ := splitTarget(strings.Split(r.Host, ".")[0])
	path := r.URL.Path
	if !ok {
		parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 4)
		if len(parts) < 3 {
			http.Error(w, notAService, http.StatusNotFound)
			return
		}
		var err error
		var id string
		tag, id = splitTarget(parts[2])
		if n, err = parseServiceName("projects/" + parts[0] + "/locations/" + parts[1] + "/services/" + id); err != nil {
			http.Error(w, notAService, http.StatusNotFound)
			return
		}
		path = "/"
		if len(parts) == 4 {
			path += parts[3]
		}
	}
	s.invoke(w, r, n, tag, path)
}

func (s *Service) invoke(w http.ResponseWriter, r *http.Request, n serviceName, tag, path string) {

	s.mu.Lock()
	db, svc, err := s.loadLocked(n)
	var rev *runpb.Revision
	var revErr error
	if err == nil && svc.LatestReadyRevision != "" {
		targets := svc.TrafficStatuses
		if len(targets) == 0 || targets[0].GetRevision() == "" {
			targets = resolveTraffic(svc, n, s.opts.BaseURL, svc.LatestReadyRevision)
		}
		short := pickRevision(targets, tag, (s.opts.Random()%100+100)%100)
		if short != "" {
			rev, revErr = revisionLocked(db, n.String()+"/revisions/"+short)
		}
	}
	s.mu.Unlock()
	if err != nil {
		http.Error(w, fmt.Sprintf("Service %s doesn't exist.", n.ID), http.StatusNotFound)
		return
	}
	if !AllowsIngress(r, s.internalKey, svc.Ingress) {
		ingressNotFound(w)
		return
	}
	if !s.verifyInvoker(r, n, svc) {
		http.Error(w, "Your client does not have permission to get URL "+r.URL.Path+" from this server.", http.StatusForbidden)
		return
	}
	var body []byte
	if r.Body != nil {
		body, err = io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
		if err != nil {
			http.Error(w, "Couldn't read the request body.", http.StatusBadRequest)
			return
		}
		if len(body) > maxRequestBytes {
			http.Error(w, "The request body is larger than 32 MiB.", http.StatusRequestEntityTooLarge)
			return
		}
	}
	revision := svc.LatestReadyRevision
	if revision == "" {
		msg := fmt.Sprintf("Service %s is still deploying. Try again when the deploy finishes.", n.ID)
		if svc.GetTerminalCondition().GetState() == runpb.Condition_CONDITION_FAILED {
			msg = fmt.Sprintf("Service %s failed to deploy: %s", n.ID, svc.TerminalCondition.Message)
		}
		http.Error(w, msg, http.StatusServiceUnavailable)
		return
	}
	if s.opts.Runtime == nil {
		http.Error(w, "gcp-local can't run Cloud Run services: no container runtime is set up.", http.StatusServiceUnavailable)
		return
	}
	if rev == nil {
		if revErr != nil || tag != "" {
			http.NotFound(w, r)
		} else {
			http.Error(w, "The service has no traffic target.", http.StatusServiceUnavailable)
		}
		return
	}
	revision = rev.Name
	req := s.instanceRequest(n, revisionTemplate(rev), revision)
	req.Path, req.RawQuery, req.Header, req.Body = path, r.URL.RawQuery, r.Header.Clone(), body
	req.Header.Del(internalHeader)
	req.Header.Del("X-Serverless-Authorization")
	if s.opts.Logs != nil {
		src := revisionSource(n, revision)
		req.Done = func(code int, size int64, latency time.Duration) {
			s.opts.Logs.Write(logging.RequestEntry(src, logging.Request{
				Method: r.Method, URL: "http://" + r.Host + r.URL.RequestURI(), UserAgent: r.UserAgent(), Referer: r.Referer(),
				RemoteIP: remoteIP(r), Protocol: r.Proto, TraceHeader: r.Header.Get("X-Cloud-Trace-Context"),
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
			labels := map[string]string{"response_code": strconv.Itoa(code), "response_code_class": strconv.Itoa(code/100) + "xx", "route": ""}
			resource := map[string]string{"service_name": n.ID, "configuration_name": n.ID, "revision_name": strings.TrimPrefix(revision, n.String()+"/revisions/"), "location": n.Location}
			active, idle := s.pool.Count(revision)
			base := gcplocal.ServiceMetric{Project: n.Project, ResourceType: "cloud_run_revision", ResourceLabels: resource}
			count, elapsed, running, resting := base, base, base, base
			count.Type, count.Value, count.Labels = "run.googleapis.com/request_count", 1, labels
			elapsed.Type, elapsed.Value, elapsed.Labels = "run.googleapis.com/request_latencies", float64(latency)/float64(time.Millisecond), labels
			running.Type, running.Value, running.Labels = "run.googleapis.com/container/instance_count", float64(active), map[string]string{"state": "active"}
			resting.Type, resting.Value, resting.Labels = running.Type, float64(idle), map[string]string{"state": "idle"}
			s.opts.Metrics(count, elapsed, running, resting)
		}
	}
	s.pool.Forward(w, r, revision, req)
}

// container is the container for a service's revision: its image, command
// and port, the environment Cloud Run sets, gcp-local's service
// addresses, and its variables, secrets read from Secret Manager.
func (s *Service) container(ctx context.Context, n serviceName, svc *runpb.Service, revision string, index int) (containers.Container, error) {
	c := svc.Template.Containers[index]
	env, err := s.containerEnv(ctx, n.Project, c)
	if err != nil {
		return containers.Container{}, err
	}
	port := containerPort(svc)
	if index == ingressIndex(svc.Template.Containers) {
		env["PORT"] = port
	}
	env["K_SERVICE"] = n.ID
	env["K_REVISION"] = revision[strings.LastIndex(revision, "/")+1:]
	env["K_CONFIGURATION"] = n.ID
	env["GOOGLE_CLOUD_PROJECT"] = n.Project
	out := containers.Container{
		Image: s.localImage(c.Image),
		Env:   env, Port: port, Command: c.Command, Args: c.Args,
		Labels: map[string]string{containers.LabelState: s.stateKey, containers.LabelKind: containers.KindRun, "gcp-local.service": n.String()},
	}
	if s.opts.Logs != nil {
		src := revisionSource(n, revision)
		out.Stdout = logging.OutputWriter(s.opts.Logs, s.opts.Now, src, "stdout")
		out.Stderr = logging.OutputWriter(s.opts.Logs, s.opts.Now, src, "stderr")
	}
	return out, nil
}

// revisionSource is what a service's logs are about: its revision, as
// Cloud Run's cloud_run_revision resource.
func revisionSource(n serviceName, revision string) logging.Source {
	return logging.Source{Project: n.Project, Resource: &monitoredres.MonitoredResource{Type: "cloud_run_revision", Labels: map[string]string{
		"project_id": n.Project, "service_name": n.ID, "revision_name": revision[strings.LastIndex(revision, "/")+1:],
		"location": n.Location, "configuration_name": n.ID,
	}}}
}

// remoteIP is the address a request came from, without its port.
func remoteIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// containerEnv is a container's environment: gcp-local's service
// addresses, then its variables, with secrets read from Secret Manager.
func (s *Service) containerEnv(ctx context.Context, project string, c *runpb.Container) (map[string]string, error) {
	env := map[string]string{}
	for k, v := range s.opts.ContainerEnv {
		env[k] = v
	}
	for _, e := range c.Env {
		ref := e.GetValueSource().GetSecretKeyRef()
		if ref == nil {
			env[e.Name] = e.GetValue()
			continue
		}
		data, err := s.readSecret(ctx, project, ref.Secret, ref.Version)
		if err != nil {
			return nil, fmt.Errorf("secret %s (for %s) can't be read: %s", ref.Secret, e.Name, status.Convert(err).Message())
		}
		env[e.Name] = string(data)
	}
	return env, nil
}

func (s *Service) readSecret(ctx context.Context, project, name, version string) ([]byte, error) {
	if s.opts.Secrets == nil {
		return nil, fmt.Errorf("Secret Manager isn't running, so secret %s can't be read", name)
	}
	if !strings.HasPrefix(name, "projects/") {
		name = "projects/" + project + "/secrets/" + name
	}
	if version == "" {
		version = "latest"
	}
	res, err := s.opts.Secrets.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: name + "/versions/" + version})
	return res.GetPayload().GetData(), err
}
