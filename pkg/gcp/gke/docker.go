package gke

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	pb "cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/protobuf/encoding/protojson"
	core "k8s.io/api/core/v1"

	"gcp-local/pkg/containers"
	"gcp-local/pkg/gcp/iamcheck"
	"gcp-local/pkg/local"
)

const (
	kind         = "gke"
	clusterLabel = "gcp-local.gke-cluster"
	projectLabel = "gcp-local.gke-project"
	apiPort      = "6443"
)

func image(version string) string { return "rancher/k3s:v" + version + "-k3s1" }

type Docker struct {
	docker        *containers.Docker
	dir, stateKey string
	auth          TokenAuthorizer
	webhook       *http.Server
	webhookAddr   string
	webhookSecret string
	pulled        map[string]bool
}

func NewDocker(d *containers.Docker, dir string, auth TokenAuthorizer) *Docker {
	abs, err := filepath.Abs(dir)
	if err == nil {
		dir = abs
	}
	return &Docker{docker: d, dir: dir, stateKey: local.StateKey(dir), auth: auth, pulled: map[string]bool{}}
}

// The Docker bridge reaches this listener through host.docker.internal.
// A random URL keeps TokenReview requests scoped to the containers we start.
func (d *Docker) listen() error {
	if d.webhook != nil {
		return nil
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return err
	}
	l, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		return err
	}
	d.webhookSecret = hex.EncodeToString(secret)
	d.webhookAddr = net.JoinHostPort("host.docker.internal", strconv.Itoa(l.Addr().(*net.TCPAddr).Port))
	mux := http.NewServeMux()
	mux.HandleFunc("POST /"+d.webhookSecret+"/{project}", func(w http.ResponseWriter, r *http.Request) {
		d.auth.handler(r.PathValue("project")).ServeHTTP(w, r)
	})
	d.webhook = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second}
	go func() { _ = d.webhook.Serve(l) }()
	return nil
}

func (d *Docker) clusterName(project string, c *pb.Cluster) string {
	return "gcp-local-gke-" + d.stateKey + "-" + shortHash(project+"/"+c.Location+"/"+c.Name)
}

func (d *Docker) labels(project, name string) map[string]string {
	return map[string]string{containers.LabelKind: kind, containers.LabelState: d.stateKey, projectLabel: project, clusterLabel: name}
}

func (d *Docker) pullImage(ctx context.Context, name string) error {
	if d.pulled[name] {
		return nil
	}
	if err := d.docker.Pull(ctx, name, nil); err != nil {
		return err
	}
	d.pulled[name] = true
	return nil
}

func (d *Docker) Reconcile(ctx context.Context, project string, c *pb.Cluster, cap int32) (string, string, bool, error) {
	if err := d.listen(); err != nil {
		return "", "", false, err
	}
	name := d.clusterName(project, c)
	nodeLabels := d.labels(project, name)
	nodeLabels["gcp-local.gke-node"] = "true"
	running, err := d.docker.Running(ctx, nodeLabels)
	if err != nil {
		return "", "", false, err
	}
	server := name + "-server"
	serverLabels := d.labels(project, name)
	serverLabels["gcp-local.gke-node"] = "true"
	serverLabels["gcp-local.gke-version"] = c.CurrentMasterVersion
	serverLabels["gcp-local.gke-webhook"] = shortHash(d.webhookSecret)
	versioned, err := d.docker.Running(ctx, serverLabels)
	if err != nil {
		return "", "", false, err
	}
	var endpoint string
	if slices.Contains(versioned, server) {
		endpoint, err = d.docker.HostPort(ctx, server, apiPort)
	} else {
		endpoint, err = d.startServer(ctx, project, c, name, server, serverLabels)
	}
	if err != nil {
		return "", "", false, err
	}

	ca, err := d.docker.Exec(ctx, server, "cat", "/var/lib/rancher/k3s/server/tls/server-ca.crt")
	if err != nil || !readyAPI(ctx, endpoint, ca) {
		return "", "", false, nil
	}
	want, err := d.reconcileAgents(ctx, project, c, name, server, running, nodeLabels, cap)
	if err != nil {
		return "", "", false, err
	}
	nodes, err := d.nodes(ctx, server)
	if err != nil {
		return "", "", false, nil
	}
	ready, err := d.readyNodes(ctx, server, nodes, want)
	if ready && err == nil {
		// The API can report ready before the controllers create the default
		// service account that admission needs to accept pods.
		_, saErr := d.kubectl(ctx, server, "-n", "default", "get", "serviceaccount", "default")
		ready = saErr == nil
	}
	return endpoint, base64.StdEncoding.EncodeToString(ca), ready, err
}

func (d *Docker) startServer(ctx context.Context, project string, c *pb.Cluster, name, server string, labels map[string]string) (string, error) {
	if err := d.pullImage(ctx, image(c.CurrentMasterVersion)); err != nil {
		return "", err
	}
	baseLabels := d.labels(project, name)
	if err := d.docker.EnsureNetwork(ctx, name, baseLabels); err != nil {
		return "", err
	}
	if err := d.docker.EnsureVolume(ctx, name, baseLabels); err != nil {
		return "", err
	}
	configPath := d.configPath(project, c)
	if err := os.MkdirAll(filepath.Dir(configPath), 0700); err != nil {
		return "", err
	}
	webhook := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: gcp-local
  cluster:
    server: http://%s/%s/%s
users:
- name: kube-apiserver
  user: {}
contexts:
- name: gcp-local
  context:
    cluster: gcp-local
    user: kube-apiserver
current-context: gcp-local
`, d.webhookAddr, d.webhookSecret, project)
	if err := os.WriteFile(configPath, []byte(webhook), 0600); err != nil {
		return "", err
	}
	passwordPath, err := d.nodePasswordPath(project, c, server)
	if err != nil {
		return "", err
	}
	const authPath = "/gcp-local-webhook.yaml"
	_, hostPort, _ := net.SplitHostPort(c.Endpoint)
	return d.docker.Start(ctx, containers.Container{
		Name: server, Image: image(c.CurrentMasterVersion), Port: apiPort, HostPort: hostPort,
		Privileged: true, Network: name, Labels: labels,
		Mounts: map[string]string{name: "/var/lib/rancher/k3s", configPath: authPath + ":ro", passwordPath: "/etc/rancher/node"},
		Args: []string{"server", "--node-name", server, "--tls-san", "127.0.0.1", "--disable", "traefik",
			"--kube-apiserver-arg", "authentication-token-webhook-config-file=" + authPath,
			"--kube-apiserver-arg", "authentication-token-webhook-version=v1",
			"--kube-apiserver-arg", "authentication-token-webhook-cache-ttl=0s"},
	})
}

func (d *Docker) nodePasswordPath(project string, c *pb.Cluster, node string) (string, error) {
	path := filepath.Join(filepath.Dir(d.configPath(project, c)), "nodes", node)
	return path, os.MkdirAll(path, 0700)
}

func (d *Docker) configPath(project string, c *pb.Cluster) string {
	return filepath.Join(d.dir, "projects", project, "gke", c.Id, "webhook.yaml")
}

func readyAPI(ctx context.Context, endpoint string, ca []byte) bool {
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
	req.Header.Set("Authorization", "Bearer "+iamcheck.AdminToken)
	res, err := client.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 4096))
	return err == nil && res.StatusCode == http.StatusOK && strings.TrimSpace(string(body)) == "ok"
}

func taintFlag(t *pb.NodeTaint) string {
	effect := map[pb.NodeTaint_Effect]string{
		pb.NodeTaint_NO_SCHEDULE:        "NoSchedule",
		pb.NodeTaint_PREFER_NO_SCHEDULE: "PreferNoSchedule",
		pb.NodeTaint_NO_EXECUTE:         "NoExecute",
	}[t.Effect]
	if t.Value == "" {
		return t.Key + ":" + effect
	}
	return t.Key + "=" + t.Value + ":" + effect
}

func agentArgs(pool *pb.NodePool) []string {
	labels := map[string]string{}
	for k, v := range pool.Config.GetLabels() {
		labels[k] = v
	}
	labels["cloud.google.com/gke-nodepool"] = pool.Name
	labels["node.kubernetes.io/instance-type"] = pool.Config.GetMachineType()
	args := []string{"agent"}
	for _, k := range containers.SortedKeys(labels) {
		args = append(args, "--node-label", k+"="+labels[k])
	}
	for _, t := range pool.Config.GetTaints() {
		args = append(args, "--node-taint", taintFlag(t))
	}
	return args
}

func (d *Docker) reconcileAgents(ctx context.Context, project string, c *pb.Cluster, name, server string, running []string, labels map[string]string, cap int32) (map[string]bool, error) {
	want := map[string]bool{server: true}
	for _, pool := range c.NodePools {
		args := agentArgs(pool)
		fingerprint := shortHash(pool.Version + "\x00" + strings.Join(args, "\x00"))
		for i := int32(0); i < min(pool.InitialNodeCount, cap); i++ {
			node := fmt.Sprintf("%s-%s", name, shortHash(fmt.Sprintf("%s/%d/%s", pool.Name, i, fingerprint)))
			want[node] = true
			if slices.Contains(running, node) {
				continue
			}
			if err := d.pullImage(ctx, image(pool.Version)); err != nil {
				return nil, err
			}
			token, err := d.docker.Exec(ctx, server, "cat", "/var/lib/rancher/k3s/server/node-token")
			if err != nil {
				return nil, err
			}
			passwordPath, err := d.nodePasswordPath(project, c, node)
			if err != nil {
				return nil, err
			}
			_, err = d.docker.Start(ctx, containers.Container{Image: image(pool.Version), Name: node,
				Mounts:     map[string]string{passwordPath: "/etc/rancher/node"},
				Privileged: true, Network: name, Unpublished: true, Labels: labels,
				Env:  map[string]string{"K3S_URL": "https://" + server + ":" + apiPort, "K3S_TOKEN": strings.TrimSpace(string(token))},
				Args: append(slices.Clone(args), "--node-name", node)})
			if err != nil {
				return nil, err
			}
		}
	}
	for _, node := range running {
		if !want[node] {
			if err := d.docker.Stop(ctx, node); err != nil {
				return nil, err
			}
		}
	}
	return want, nil
}

func (d *Docker) kubectl(ctx context.Context, server string, args ...string) ([]byte, error) {
	return d.docker.Exec(ctx, server, append([]string{"kubectl", "--request-timeout=5s"}, args...)...)
}

func (d *Docker) nodes(ctx context.Context, server string) (*core.NodeList, error) {
	raw, err := d.kubectl(ctx, server, "get", "nodes", "-o", "json")
	if err != nil {
		return nil, err
	}
	var nodes core.NodeList
	return &nodes, json.Unmarshal(raw, &nodes)
}

func (d *Docker) readyNodes(ctx context.Context, server string, nodes *core.NodeList, want map[string]bool) (bool, error) {
	ready := 0
	for _, node := range nodes.Items {
		if !want[node.Name] && strings.HasPrefix(node.Name, strings.TrimSuffix(server, "-server")+"-") {
			if _, err := d.kubectl(ctx, server, "delete", "node", node.Name, "--ignore-not-found=true"); err != nil {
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

func (d *Docker) JSONWebKeys(ctx context.Context, project string, c *pb.Cluster) (*pb.GetJSONWebKeysResponse, error) {
	data, err := d.kubectl(ctx, d.clusterName(project, c)+"-server", "get", "--raw", "/openid/v1/jwks")
	if err != nil {
		return nil, err
	}
	out := &pb.GetJSONWebKeysResponse{}
	return out, protojson.Unmarshal(bytes.TrimSpace(data), out)
}

func (d *Docker) Delete(ctx context.Context, project string, c *pb.Cluster) error {
	name := d.clusterName(project, c)
	if err := d.docker.StopAll(ctx, d.labels(project, name)); err != nil {
		return err
	}
	if err := errors.Join(d.docker.RemoveNetwork(ctx, name), d.docker.RemoveVolume(ctx, name)); err != nil {
		return err
	}
	return os.RemoveAll(filepath.Dir(d.configPath(project, c)))
}

func (d *Docker) Close(ctx context.Context) error {
	if d.webhook == nil {
		return nil
	}
	return errors.Join(d.docker.StopAll(ctx, map[string]string{containers.LabelState: d.stateKey, containers.LabelKind: kind}), d.webhook.Shutdown(ctx))
}

// Reset removes GKE runtime resources for a project, or the entire state dir.
func Reset(ctx context.Context, d *containers.Docker, stateDir, project string) error {
	labels := map[string]string{containers.LabelState: local.StateKey(stateDir), containers.LabelKind: kind}
	if project != "" {
		labels[projectLabel] = project
	}
	if err := d.StopAll(ctx, labels); err != nil {
		return err
	}
	networks, err := d.Networks(ctx, labels)
	if err != nil {
		return err
	}
	volumes, err := d.Volumes(ctx, labels)
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range networks {
		errs = append(errs, d.RemoveNetwork(ctx, name))
	}
	for _, name := range volumes {
		errs = append(errs, d.RemoveVolume(ctx, name))
	}
	return errors.Join(errs...)
}
