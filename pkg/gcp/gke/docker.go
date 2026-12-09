package gke

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	pb "cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/k3s"
	"github.com/6cclab/stackyard/pkg/gcp/compute"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/local"
)

const (
	kind         = "gke"
	clusterLabel = "gcp-local.gke-cluster"
	projectLabel = "gcp-local.gke-project"
)

type Docker struct {
	docker           *containers.Docker
	dir, stateKey    string
	auth             TokenAuthorizer
	identity         WorkloadIdentity
	ingress          *compute.Service
	identityClusters sync.Map
	webhook          *http.Server
	webhookAddr      string
	webhookSecret    string
	pulled           map[string]bool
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
	mux.HandleFunc("GET /workload/{cluster}/{metadata...}", d.serveWorkloadMetadata)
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
		endpoint, err = d.docker.HostPort(ctx, server, k3s.APIPort)
	} else {
		endpoint, err = d.startServer(ctx, project, c, name, serverLabels)
	}
	if err != nil {
		return "", "", false, err
	}

	ca, err := d.docker.Exec(ctx, server, "cat", k3s.CAPath)
	if err != nil || !k3s.ReadyAPI(ctx, endpoint, ca, iamcheck.AdminToken) {
		return "", "", false, nil
	}
	want, err := d.reconcileAgents(ctx, project, c, name, running, nodeLabels, cap)
	if err != nil {
		return "", "", false, err
	}
	nodes, err := k3s.Nodes(ctx, d.docker, server)
	if err != nil {
		return "", "", false, nil
	}
	ready, err := k3s.ReadyNodes(ctx, d.docker, server, nodes, want)
	if ready && err == nil {
		// The API can report ready before the controllers create the default
		// service account that admission needs to accept pods.
		_, saErr := k3s.Kubectl(ctx, d.docker, server, "-n", "default", "get", "serviceaccount", "default")
		ready = saErr == nil
	}
	if ready && err == nil {
		err = d.syncIdentity(ctx, project, c)
	}
	return endpoint, base64.StdEncoding.EncodeToString(ca), ready, err
}

func (d *Docker) startServer(ctx context.Context, project string, c *pb.Cluster, name string, labels map[string]string) (string, error) {
	img := k3s.Image(c.CurrentMasterVersion)
	if err := d.pullImage(ctx, img); err != nil {
		return "", err
	}
	_, port, _ := net.SplitHostPort(c.Endpoint)
	return k3s.StartServer(ctx, d.docker, k3s.Server{Name: name, Image: img, Dir: d.clusterDir(project, c), HostPort: port, WebhookURL: "http://" + d.webhookAddr + "/" + d.webhookSecret + "/" + project, Labels: labels, ResourceLabels: d.labels(project, name)})
}

func (d *Docker) clusterDir(project string, c *pb.Cluster) string {
	return filepath.Join(d.dir, "projects", project, "gke", c.Id)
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
	taints := make([]string, 0, len(pool.Config.GetTaints()))
	for _, t := range pool.Config.GetTaints() {
		taints = append(taints, taintFlag(t))
	}
	return k3s.AgentArgs(labels, taints)
}

func (d *Docker) reconcileAgents(ctx context.Context, project string, c *pb.Cluster, name string, running []string, labels map[string]string, cap int32) (map[string]bool, error) {
	var agents []k3s.Agent
	for _, pool := range c.NodePools {
		args := agentArgs(pool)
		for i := int32(0); i < min(pool.InitialNodeCount, cap); i++ {
			node := agentName(name, pool, i)
			agents = append(agents, k3s.Agent{Name: node, Image: k3s.Image(pool.Version), Args: args})
		}
	}
	return k3s.ReconcileAgents(ctx, d.docker, d.clusterDir(project, c), name, running, labels, agents, d.pullImage)
}

func (d *Docker) JSONWebKeys(ctx context.Context, project string, c *pb.Cluster) (*pb.GetJSONWebKeysResponse, error) {
	data, err := k3s.JSONWebKeys(ctx, d.docker, d.clusterName(project, c)+"-server")
	if err != nil {
		return nil, err
	}
	out := &pb.GetJSONWebKeysResponse{}
	return out, protojson.Unmarshal(bytes.TrimSpace(data), out)
}

func (d *Docker) Delete(ctx context.Context, project string, c *pb.Cluster) error {
	name := d.clusterName(project, c)
	d.identityClusters.Delete(name)
	if d.ingress != nil {
		if err := d.ingress.PruneGKEIngress(project, ingressZone(c), ingressPrefix(name), nil); err != nil {
			return err
		}
	}
	return k3s.Delete(ctx, d.docker, name, d.clusterDir(project, c), d.labels(project, name))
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

func (d *Docker) kubectl(ctx context.Context, server string, args ...string) ([]byte, error) {
	return k3s.Kubectl(ctx, d.docker, server, args...)
}
