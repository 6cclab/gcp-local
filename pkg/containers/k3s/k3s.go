// Package k3s reconciles container-backed Kubernetes clusters.
package k3s

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	core "k8s.io/api/core/v1"

	"github.com/6cclab/stackyard/pkg/containers"
)

const APIPort = "6443"
const CAPath = "/var/lib/rancher/k3s/server/tls/server-ca.crt"

type Runtime interface {
	containers.Runtime
	Exec(context.Context, string, ...string) ([]byte, error)
	Running(context.Context, map[string]string) ([]string, error)
	EnsureNetwork(context.Context, string, map[string]string) error
	EnsureVolume(context.Context, string, map[string]string) error
	RemoveNetwork(context.Context, string) error
	RemoveVolume(context.Context, string) error
}

func Image(version string) string { return "rancher/k3s:v" + version + "-k3s1" }

type Server struct {
	Name, Image, Dir, HostPort, WebhookURL string
	Labels, ResourceLabels                 map[string]string
	APIArgs                                []string
}

func StartServer(ctx context.Context, runtime Runtime, s Server) (string, error) {
	if err := runtime.EnsureNetwork(ctx, s.Name, s.ResourceLabels); err != nil {
		return "", err
	}
	if err := runtime.EnsureVolume(ctx, s.Name, s.ResourceLabels); err != nil {
		return "", err
	}
	if err := os.MkdirAll(s.Dir, 0700); err != nil {
		return "", err
	}
	server := s.Name + "-server"
	password, err := nodePasswordPath(s.Dir, server)
	if err != nil {
		return "", err
	}
	mounts := map[string]string{s.Name: "/var/lib/rancher/k3s", password: "/etc/rancher/node"}
	args := []string{"server", "--node-name", server, "--tls-san", "127.0.0.1", "--disable", "traefik"}
	apiArgs := slices.Clone(s.APIArgs)
	if s.WebhookURL != "" {
		path := filepath.Join(s.Dir, "webhook.yaml")
		const mount = "/gcp-local-webhook.yaml"
		config := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: local\n  cluster:\n    server: %q\nusers:\n- name: kube-apiserver\n  user: {}\ncontexts:\n- name: local\n  context:\n    cluster: local\n    user: kube-apiserver\ncurrent-context: local\n", s.WebhookURL)
		if err := os.WriteFile(path, []byte(config), 0600); err != nil {
			return "", err
		}
		mounts[path] = mount + ":ro"
		apiArgs = append(apiArgs, "authentication-token-webhook-config-file="+mount, "authentication-token-webhook-version=v1", "authentication-token-webhook-cache-ttl=0s")
	}
	for _, arg := range apiArgs {
		args = append(args, "--kube-apiserver-arg", arg)
	}
	return runtime.Start(ctx, containers.Container{Name: server, Image: s.Image, Port: APIPort, HostPort: s.HostPort, Privileged: true, Network: s.Name, Labels: s.Labels, Mounts: mounts, Args: args})
}

func nodePasswordPath(dir, node string) (string, error) {
	path := filepath.Join(dir, "nodes", node)
	return path, os.MkdirAll(path, 0700)
}

type Agent struct {
	Name, Image string
	Args        []string
}

// AgentArgs builds stable k3s arguments for Kubernetes node labels and taints.
func AgentArgs(labels map[string]string, taints []string) []string {
	args := []string{"agent"}
	for _, key := range containers.SortedKeys(labels) {
		args = append(args, "--node-label", key+"="+labels[key])
	}
	for _, taint := range taints {
		args = append(args, "--node-taint", taint)
	}
	return args
}

func ReconcileAgents(ctx context.Context, runtime Runtime, dir, name string, running []string, labels map[string]string, agents []Agent, pull func(context.Context, string) error) (map[string]bool, error) {
	server := name + "-server"
	want := map[string]bool{server: true}
	for _, node := range agents {
		want[node.Name] = true
		if slices.Contains(running, node.Name) {
			continue
		}
		if err := pull(ctx, node.Image); err != nil {
			return nil, err
		}
		token, err := runtime.Exec(ctx, server, "cat", "/var/lib/rancher/k3s/server/node-token")
		if err != nil {
			return nil, err
		}
		passwordPath, err := nodePasswordPath(dir, node.Name)
		if err != nil {
			return nil, err
		}
		_, err = runtime.Start(ctx, containers.Container{Image: node.Image, Name: node.Name,
			Mounts:     map[string]string{passwordPath: "/etc/rancher/node"},
			Privileged: true, Network: name, Unpublished: true, Labels: labels,
			Env:  map[string]string{"K3S_URL": "https://" + server + ":" + APIPort, "K3S_TOKEN": strings.TrimSpace(string(token))},
			Args: append(slices.Clone(node.Args), "--node-name", node.Name)})
		if err != nil {
			return nil, err
		}
	}
	for _, node := range running {
		if !want[node] {
			if err := runtime.Stop(ctx, node); err != nil {
				return nil, err
			}
		}
	}
	return want, nil
}

func ReadyAPI(ctx context.Context, endpoint string, ca []byte, token string) bool {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return false
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+endpoint+"/readyz", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := client.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 4096))
	return err == nil && res.StatusCode == http.StatusOK && strings.TrimSpace(string(body)) == "ok"
}

func Kubectl(ctx context.Context, runtime Runtime, server string, args ...string) ([]byte, error) {
	return runtime.Exec(ctx, server, append([]string{"kubectl", "--request-timeout=5s"}, args...)...)
}

func Nodes(ctx context.Context, runtime Runtime, server string) (*core.NodeList, error) {
	raw, err := Kubectl(ctx, runtime, server, "get", "nodes", "-o", "json")
	if err != nil {
		return nil, err
	}
	var nodes core.NodeList
	return &nodes, json.Unmarshal(raw, &nodes)
}

func ReadyNodes(ctx context.Context, runtime Runtime, server string, nodes *core.NodeList, want map[string]bool) (bool, error) {
	ready := 0
	for _, node := range nodes.Items {
		if !want[node.Name] && strings.HasPrefix(node.Name, strings.TrimSuffix(server, "-server")+"-") {
			if _, err := Kubectl(ctx, runtime, server, "delete", "node", node.Name, "--ignore-not-found=true"); err != nil {
				return false, err
			}
		}
		if want[node.Name] {
			if slices.ContainsFunc(node.Spec.Taints, func(taint core.Taint) bool {
				return taint.Key == "node.cloudprovider.kubernetes.io/uninitialized" || taint.Key == core.TaintNodeNotReady
			}) {
				continue
			}
			for _, condition := range node.Status.Conditions {
				if condition.Type == core.NodeReady && condition.Status == core.ConditionTrue {
					ready++
					break
				}
			}
		}
	}
	return ready == len(want), nil
}

func JSONWebKeys(ctx context.Context, runtime Runtime, server string) ([]byte, error) {
	return Kubectl(ctx, runtime, server, "get", "--raw", "/openid/v1/jwks")
}

func Delete(ctx context.Context, runtime Runtime, name, dir string, labels map[string]string) error {
	if err := runtime.StopAll(ctx, labels); err != nil {
		return err
	}
	if err := errors.Join(runtime.RemoveNetwork(ctx, name), runtime.RemoveVolume(ctx, name)); err != nil {
		return err
	}
	return os.RemoveAll(dir)
}
