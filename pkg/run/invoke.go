package run

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"cloud.google.com/go/run/apiv2/runpb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/grpc/status"

	"local-stack/pkg/containers"
)

// maxRequestBytes caps a request body, as Cloud Run does (32 MiB).
const maxRequestBytes = 32 << 20

const notAService = "No service here. Service URLs look like /PROJECT_ID/REGION/SERVICE_ID, or http://SERVICE_ID.REGION.PROJECT_ID.localhost with this port."

// serveInvoke answers requests to services: at the root of
// {service}.{region}.{project}.localhost, or under /{project}/{region}/{service}.
func (s *Service) serveInvoke(w http.ResponseWriter, r *http.Request) {
	n, ok := parseHost(r.Host)
	path := r.URL.Path
	if !ok {
		parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 4)
		if len(parts) < 3 {
			http.Error(w, notAService, http.StatusNotFound)
			return
		}
		var err error
		if n, err = parseServiceName("projects/" + parts[0] + "/locations/" + parts[1] + "/services/" + parts[2]); err != nil {
			http.Error(w, notAService, http.StatusNotFound)
			return
		}
		path = "/"
		if len(parts) == 4 {
			path += parts[3]
		}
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

	s.mu.Lock()
	_, svc, err := s.loadLocked(n)
	s.mu.Unlock()
	if err != nil {
		http.Error(w, fmt.Sprintf("Service %s doesn't exist.", n.ID), http.StatusNotFound)
		return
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
		http.Error(w, "local-stack can't run Cloud Run services: no container runtime is set up.", http.StatusServiceUnavailable)
		return
	}
	s.pool.Forward(w, r, n.String(), containers.Request{
		Label:   "Service " + n.ID,
		Version: revision,
		Container: func(ctx context.Context) (containers.Container, error) {
			return s.container(ctx, n, svc, revision)
		},
		Path: path, RawQuery: r.URL.RawQuery, Header: r.Header, Body: body,
		Timeout: svc.GetTemplate().GetTimeout().AsDuration(),
	})
}

// container is the container for a service's revision: its image, command
// and port, the environment Cloud Run sets, local-stack's service
// addresses, and its variables, secrets read from Secret Manager.
func (s *Service) container(ctx context.Context, n serviceName, svc *runpb.Service, revision string) (containers.Container, error) {
	c := svc.Template.Containers[0]
	env, err := s.containerEnv(ctx, n.Project, c)
	if err != nil {
		return containers.Container{}, err
	}
	port := containerPort(svc)
	env["PORT"] = port
	env["K_SERVICE"] = n.ID
	env["K_REVISION"] = revision[strings.LastIndex(revision, "/")+1:]
	env["K_CONFIGURATION"] = n.ID
	env["GOOGLE_CLOUD_PROJECT"] = n.Project
	return containers.Container{
		Image: s.localImage(c.Image), Name: "local-stack-run-" + s.stateKey + "-" + n.Project + "-" + n.Location + "-" + n.ID,
		Env: env, Port: port, Command: c.Command, Args: c.Args,
		Labels: map[string]string{containers.LabelState: s.stateKey, containers.LabelKind: containers.KindRun, "local-stack.service": n.String()},
	}, nil
}

// containerEnv is a container's environment: local-stack's service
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
		if s.opts.Secrets == nil {
			return nil, fmt.Errorf("Secret Manager isn't running, so secret %s can't be read", ref.Secret)
		}
		name := ref.Secret
		if !strings.HasPrefix(name, "projects/") {
			name = "projects/" + project + "/secrets/" + name
		}
		version := ref.Version
		if version == "" {
			version = "latest"
		}
		res, err := s.opts.Secrets.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: name + "/versions/" + version})
		if err != nil {
			return nil, fmt.Errorf("secret %s (for %s) can't be read: %s", ref.Secret, e.Name, status.Convert(err).Message())
		}
		env[e.Name] = string(res.GetPayload().GetData())
	}
	return env, nil
}
