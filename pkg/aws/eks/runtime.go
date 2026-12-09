package eks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/k3s"
)

func (s *Service) runtimeName(c Document) string {
	return "aws-local-eks-" + s.stateKey + "-" + strings.ReplaceAll(c.str("_id"), "-", "")[:12]
}

func (s *Service) runtimeLabels(c Document) map[string]string {
	return map[string]string{containers.LabelState: s.stateKey, containers.LabelKind: "eks", "aws-local.eks-cluster": c.str("_id")}
}

func (s *Service) pull(ctx context.Context, image string) error {
	if s.pulled[image] {
		return nil
	}
	if err := s.runtime.Pull(ctx, image, &bytes.Buffer{}); err != nil {
		return err
	}
	s.pulled[image] = true
	return nil
}

func (s *Service) reconcile(ctx context.Context, account string, c Document) error {
	if s.runtime == nil {
		return fmt.Errorf("container runtime does not support Kubernetes")
	}
	sc, err := s.scope(account, c.str("_region"), c.str("name"))
	if err != nil {
		return err
	}
	name, dir, labels := s.runtimeName(c), s.clusterDir(c), s.runtimeLabels(c)
	if c.str("status") == "DELETING" {
		if err := k3s.Delete(ctx, s.runtime, name, dir, labels); err != nil {
			return err
		}
		_, err := sc.db.ExecContext(ctx, `DELETE FROM eks_resources WHERE region=? AND cluster=?`, sc.region, sc.cluster)
		return err
	}
	if err := s.startBridge(); err != nil {
		return err
	}
	server := name + "-server"
	webhook := s.bridge.edgeURL + webhookPrefix + c.str("_id") + "/" + c.str("_webhookSecret")
	running, err := s.runtime.Running(ctx, labels)
	if err != nil {
		return err
	}
	var endpoint string
	serverLabels := s.runtimeLabels(c)
	serverLabels["aws-local.eks-webhook"] = s.bridge.edgeURL
	versioned, err := s.runtime.Running(ctx, serverLabels)
	if err != nil {
		return err
	}
	if slices.Contains(versioned, server) {
		endpoint, err = s.runtime.HostPort(ctx, server, k3s.APIPort)
	} else {
		image := k3s.Image(runtimeVersion)
		if err := s.pull(ctx, image); err != nil {
			return err
		}
		issuer := c.obj("identity").obj("oidc").str("issuer")
		hostPort := ""
		if saved, err := url.Parse(c.str("endpoint")); err == nil {
			hostPort = saved.Port()
		}
		endpoint, err = k3s.StartServer(ctx, s.runtime, k3s.Server{Name: name, Image: image, Dir: dir, HostPort: hostPort, WebhookURL: webhook,
			Labels: serverLabels, ResourceLabels: labels, APIArgs: []string{"service-account-issuer=" + issuer}})
	}
	if err != nil {
		return err
	}
	if data, err := k3s.Kubectl(ctx, s.runtime, server, "get", "--raw", "/readyz"); err != nil || strings.TrimSpace(string(data)) != "ok" {
		return nil
	}
	ca, err := s.runtime.Exec(ctx, server, "cat", k3s.CAPath)
	if err != nil {
		return err
	}
	groups, err := sc.list(ctx, nodegroup.kind)
	if err != nil {
		return err
	}
	var agents []k3s.Agent
	for _, group := range groups {
		if group.str("status") != "DELETING" {
			agents = append(agents, groupAgents(name, group)...)
		}
	}
	want, err := k3s.ReconcileAgents(ctx, s.runtime, dir, name, running, labels, agents, s.pull)
	if err != nil {
		return err
	}
	nodes, err := k3s.Nodes(ctx, s.runtime, server)
	if err != nil {
		return nil
	}
	ready, err := k3s.ReadyNodes(ctx, s.runtime, server, nodes, want)
	if err != nil {
		return err
	}
	for _, group := range groups {
		if group.str("status") == "DELETING" {
			if err := sc.remove(ctx, nodegroup.kind, group.str(nodegroup.key)); err != nil {
				return err
			}
		}
	}
	if !ready {
		return nil
	}
	if c.str("status") == "CREATING" || c.str("endpoint") != "https://"+endpoint {
		if _, err := k3s.Kubectl(ctx, s.runtime, server, "-n", "default", "get", "serviceaccount", "default"); err != nil {
			return nil
		}
		if err := s.installAdmission(ctx, c); err != nil {
			return err
		}
		c["status"], c["endpoint"], c["certificateAuthority"] = "ACTIVE", "https://"+endpoint, Document{"data": base64.StdEncoding.EncodeToString(ca)}
		if err := sc.save(ctx, cluster.kind, sc.cluster, c); err != nil {
			return err
		}
	} else if err := s.installAdmission(ctx, c); err != nil {
		return err
	}
	for _, group := range groups {
		if !slices.Contains([]string{"CREATING", "UPDATING"}, group.str("status")) {
			continue
		}
		group["status"] = "ACTIVE"
		group["modifiedAt"] = s.stamp()
		if err := sc.save(ctx, nodegroup.kind, group.str(nodegroup.key), group); err != nil {
			return err
		}
	}
	updates, err := sc.list(ctx, "update")
	if err != nil {
		return err
	}
	for _, u := range updates {
		if u.str("status") == "InProgress" {
			u["status"] = "Successful"
			if err := sc.save(ctx, "update", u.str("id"), u); err != nil {
				return err
			}
		}
	}
	return nil
}

func groupAgents(clusterName string, group Document) []k3s.Agent {
	labels := map[string]string{}
	for key, value := range group.obj("labels") {
		if value, ok := value.(string); ok {
			labels[key] = value
		}
	}
	labels["eks.amazonaws.com/nodegroup"] = group.str("nodegroupName")
	labels["eks.amazonaws.com/capacityType"] = group.str("capacityType")
	var taints []string
	for _, item := range group.array("taints") {
		taint, ok := item.(map[string]any)
		if !ok {
			continue
		}
		t := Document(taint)
		effect := map[string]string{"NO_SCHEDULE": "NoSchedule", "NO_EXECUTE": "NoExecute", "PREFER_NO_SCHEDULE": "PreferNoSchedule"}[t.str("effect")]
		key := t.str("key")
		if value := t.str("value"); value != "" {
			key += "=" + value
		}
		taints = append(taints, key+":"+effect)
	}
	args := k3s.AgentArgs(labels, taints)
	fingerprint := sha256.Sum256([]byte(group.str("_id") + "\x00" + strings.Join(args, "\x00")))
	agents := make([]k3s.Agent, 0, group.obj("scalingConfig").integer("desiredSize"))
	for i := range cap(agents) {
		agents = append(agents, k3s.Agent{Name: fmt.Sprintf("%s-%x-%d", clusterName, fingerprint[:5], i), Image: k3s.Image(runtimeVersion), Args: args})
	}
	return agents
}

func (s *Service) applyManifest(ctx context.Context, c Document, d any) error {
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	_, err = s.kubectlInput(ctx, s.runtimeName(c)+"-server", raw, "apply", "-f", "-")
	return err
}

type stdinRuntime interface {
	ExecStream(context.Context, string, io.Reader, io.Writer, ...string) error
}

func (s *Service) kubectlInput(ctx context.Context, server string, raw []byte, args ...string) ([]byte, error) {
	if runtime, ok := s.runtime.(stdinRuntime); ok {
		var output bytes.Buffer
		command := append([]string{"kubectl", "--request-timeout=5s"}, args...)
		err := runtime.ExecStream(ctx, server, bytes.NewReader(raw), &output, command...)
		return output.Bytes(), err
	}
	return k3s.Kubectl(ctx, s.runtime, server, args...)
}

// Keep Docker's persisted bind mounts absolute.
func absoluteDir(dir string) string {
	if path, err := filepath.Abs(dir); err == nil {
		return path
	}
	return dir
}
