package eventarc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"cloud.google.com/go/container/apiv1/containerpb"
	"cloud.google.com/go/eventarc/apiv1/eventarcpb"
	"cloud.google.com/go/functions/apiv2/functionspb"
	"cloud.google.com/go/workflows/executions/apiv1/executionspb"
	kube "k8s.io/client-go/rest"

	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
)

type Executions interface {
	CreateExecution(context.Context, *executionspb.CreateExecutionRequest) (*executionspb.Execution, error)
}

type Functions interface {
	GetFunction(context.Context, *functionspb.GetFunctionRequest) (*functionspb.Function, error)
}

type Clusters interface {
	GetCluster(context.Context, *containerpb.GetClusterRequest) (*containerpb.Cluster, error)
}

func resourceDestination(name, collection string) bool {
	parts := strings.Split(name, "/")
	return len(parts) == 6 && parts[0] == "projects" && parts[1] != "" && parts[2] == "locations" &&
		parts[3] != "" && parts[4] == collection && parts[5] != ""
}

func executionArgument(headers map[string]string, body []byte) ([]byte, error) {
	event := map[string]any{}
	for key, val := range headers {
		if attr, ok := strings.CutPrefix(strings.ToLower(key), "ce-"); ok {
			switch attr {
			case "servicename":
				attr = "serviceName"
			case "methodname":
				attr = "methodName"
			case "resourcename":
				attr = "resourceName"
			}
			event[attr] = val
		}
	}
	contentType := headers["Content-Type"]
	if contentType != "" {
		event["datacontenttype"] = contentType
	}
	if len(body) > 0 {
		switch {
		case json.Valid(body) && (contentType == "" || strings.Contains(contentType, "json")):
			event["data"] = json.RawMessage(body)
		case strings.HasPrefix(contentType, "text/"):
			event["data"] = string(body)
		default:
			event["data_base64"] = base64.StdEncoding.EncodeToString(body)
		}
	}
	return json.Marshal(event)
}

func (s *Service) startExecution(ctx context.Context, name string, headers map[string]string, body []byte) int {
	if s.opts.Executions == nil {
		return 0
	}
	arg, err := executionArgument(headers, body)
	if err != nil {
		return 0
	}
	_, err = s.opts.Executions.CreateExecution(ctx, &executionspb.CreateExecutionRequest{
		Parent: name, Execution: &executionspb.Execution{Argument: string(arg)},
	})
	if err != nil {
		return http.StatusBadGateway
	}
	return http.StatusOK
}

func (s *Service) kubeTarget(ctx context.Context, project string, d *eventarcpb.GKE) (string, *http.Client, error) {
	if s.opts.Clusters == nil {
		return "", nil, fmt.Errorf("GKE is unavailable")
	}
	cluster, err := s.opts.Clusters.GetCluster(ctx, &containerpb.GetClusterRequest{
		Name: "projects/" + project + "/locations/" + d.Location + "/clusters/" + d.Cluster,
	})
	if err != nil {
		return "", nil, err
	}
	ca, err := base64.StdEncoding.DecodeString(cluster.GetMasterAuth().GetClusterCaCertificate())
	if err != nil || cluster.Endpoint == "" || len(ca) == 0 {
		return "", nil, fmt.Errorf("cluster %s has no Kubernetes endpoint", d.Cluster)
	}
	base := "https://" + cluster.Endpoint
	client, err := kube.HTTPClientFor(&kube.Config{
		Host: base, BearerToken: iamcheck.AdminToken, TLSClientConfig: kube.TLSClientConfig{CAData: ca},
		Timeout: s.opts.Client.Timeout,
	})
	if err != nil {
		return "", nil, err
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	name, port, explicit := strings.Cut(d.Service, ":")
	serviceURL := base + "/api/v1/namespaces/" + url.PathEscape(d.Namespace) + "/services/" + url.PathEscape(name)
	if !explicit {
		// Use the first declared service port when none was specified.
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, serviceURL, nil)
		if err != nil {
			return "", nil, err
		}
		res, err := client.Do(req)
		if err != nil {
			return "", nil, err
		}
		defer res.Body.Close()
		var svc struct {
			Spec struct{ Ports []struct{ Port int } }
		}
		if res.StatusCode != http.StatusOK {
			return "", nil, fmt.Errorf("Kubernetes service lookup returned %s", res.Status)
		}
		if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&svc); err != nil {
			return "", nil, err
		}
		if len(svc.Spec.Ports) == 0 {
			return "", nil, fmt.Errorf("Kubernetes service %s has no ports", name)
		}
		port = strconv.Itoa(svc.Spec.Ports[0].Port)
	} else if number, err := strconv.Atoi(port); err == nil && (number < 1 || number > 65535) {
		return "", nil, fmt.Errorf("invalid Kubernetes service port %d", number)
	}
	if port != "" {
		serviceURL += ":" + url.PathEscape(port)
	}
	path := (&url.URL{Path: "/" + strings.TrimPrefix(d.Path, "/")}).EscapedPath()
	return serviceURL + "/proxy" + path, client, nil
}
