package gke

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"

	pb "cloud.google.com/go/container/apiv1/containerpb"
	"cloud.google.com/go/iam/apiv1/iampb"
	core "k8s.io/api/core/v1"

	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
)

const metadataName = "gcp-local-metadata"
const identityAnnotation = "iam.gke.io/gcp-service-account"
const metadataImage = "python:3.13.12-alpine3.23"

// WorkloadIdentity wires local service-account policies and token issuance to
// the cluster metadata service.
type WorkloadIdentity struct {
	Tokens *iamcheck.Tokens
	Policy func(context.Context, *iampb.GetIamPolicyRequest) (*iampb.Policy, error)
}

func (d *Docker) SetWorkloadIdentity(identity WorkloadIdentity) {
	d.identity = identity
}

func (d *Docker) syncIdentity(ctx context.Context, project string, c *pb.Cluster) error {
	name := d.clusterName(project, c)
	server := name + "-server"
	key := d.webhookSecret + "/" + name
	if c.GetWorkloadIdentityConfig().GetWorkloadPool() != project+".svc.id.goog" {
		if _, exists := d.identityClusters.LoadAndDelete(name); exists {
			_, err := d.kubectl(ctx, server, "-n", "kube-system", "delete", "deployment,service,secret", metadataName, "--ignore-not-found")
			return err
		}
		return nil
	}
	if _, exists := d.identityClusters.Load(name); exists {
		return nil
	}
	if d.identity.Policy == nil || d.identity.Tokens == nil {
		return nil
	}
	if err := d.pullImage(ctx, metadataImage); err != nil {
		return err
	}
	if err := d.docker.ImportK3sImage(ctx, server, metadataImage); err != nil {
		return err
	}
	raw, err := d.docker.Exec(ctx, server, "cat", "/etc/hosts")
	if err != nil {
		return err
	}
	var host string
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 1 && net.ParseIP(fields[0]) != nil && slices.Contains(fields[1:], "host.docker.internal") {
			host = fields[0]
			break
		}
	}
	if host == "" {
		return errors.New("Docker did not add host.docker.internal to the GKE server hosts file.")
	}
	_, port, err := net.SplitHostPort(d.webhookAddr)
	if err != nil {
		return err
	}
	upstream := "http://" + net.JoinHostPort(host, port) + "/workload/" + name
	manifest := fmt.Sprintf(identityManifest, shortHash(key), metadataImage, upstream, indentPython(metadataRelay), key)
	if _, err := d.applyManifest(ctx, server, manifest); err != nil {
		return err
	}
	d.identityClusters.Store(name, project)
	return nil
}

func (d *Docker) applyManifest(ctx context.Context, server, manifest string) ([]byte, error) {
	return d.docker.Exec(ctx, server, "sh", "-c", "printf '%s' \"$1\" | kubectl --request-timeout=10s apply -f -", "sh", manifest)
}

func indentPython(script string) string {
	return "          " + strings.ReplaceAll(strings.TrimSpace(script), "\n", "\n          ")
}

func workloadBinding(policy *iampb.Policy, project, namespace, account string) bool {
	member := fmt.Sprintf("serviceAccount:%s.svc.id.goog[%s/%s]", project, namespace, account)
	for _, binding := range policy.GetBindings() {
		if binding.GetRole() == "roles/iam.workloadIdentityUser" && binding.Condition == nil && slices.Contains(binding.Members, member) {
			return true
		}
	}
	return false
}

func (d *Docker) serveWorkloadMetadata(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Metadata-Flavor", "Google")
	name := r.PathValue("cluster")
	cluster, exists := d.identityClusters.Load(name)
	if !exists || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+d.webhookSecret+"/"+name)) != 1 {
		http.Error(w, "Metadata relay is not authorized.", http.StatusForbidden)
		return
	}
	if r.Header.Get("Metadata-Flavor") != "Google" {
		http.Error(w, "Metadata-Flavor: Google is required.", http.StatusForbidden)
		return
	}
	path := r.PathValue("metadata")
	project := cluster.(string)
	switch path {
	case "":
		fmt.Fprintln(w, "computeMetadata/")
		return
	case "computeMetadata/v1/project/project-id":
		fmt.Fprint(w, project)
		return
	case "computeMetadata/v1/instance/service-accounts/":
		fmt.Fprintln(w, "default/")
		return
	}
	IP := r.Header.Get("X-Gcp-Local-Pod-IP")
	if net.ParseIP(IP) == nil {
		http.Error(w, "Workload address is unavailable.", http.StatusForbidden)
		return
	}
	email, err := d.workloadAccount(r.Context(), name+"-server", project, IP)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	attribute, ok := strings.CutPrefix(path, "computeMetadata/v1/instance/service-accounts/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	account, attribute, _ := strings.Cut(attribute, "/")
	if account != "default" && account != email {
		http.NotFound(w, r)
		return
	}
	switch attribute {
	case "email":
		fmt.Fprint(w, email)
	case "token":
		token, _, err := d.identity.Tokens.Issue(email, iamcheck.TokenLifetime)
		if err != nil {
			http.Error(w, "Could not issue workload access token.", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": token, "token_type": "Bearer", "expires_in": int(iamcheck.TokenLifetime.Seconds()),
		})
	case "":
		fmt.Fprintln(w, "email\ntoken\nscopes")
	case "scopes":
		fmt.Fprintln(w, "https://www.googleapis.com/auth/cloud-platform")
	default:
		http.NotFound(w, r)
	}
}

func (d *Docker) workloadAccount(ctx context.Context, server, project, ip string) (string, error) {
	raw, err := d.kubectl(ctx, server, "get", "pods", "-A", "--field-selector", "status.podIP="+ip, "-o", "json")
	if err != nil {
		return "", errors.New("Could not look up the workload pod.")
	}
	var pods core.PodList
	if json.Unmarshal(raw, &pods) != nil || len(pods.Items) != 1 {
		return "", errors.New("Workload pod was not found.")
	}
	pod := pods.Items[0]
	if pod.Spec.HostNetwork || pod.DeletionTimestamp != nil || pod.Status.Phase != core.PodRunning {
		return "", errors.New("Workload pod is not eligible for a metadata token.")
	}
	account := pod.Spec.ServiceAccountName
	raw, err = d.kubectl(ctx, server, "-n", pod.Namespace, "get", "serviceaccount", account, "-o", "json")
	if err != nil {
		return "", errors.New("Could not look up the Kubernetes service account.")
	}
	var sa core.ServiceAccount
	if err := json.Unmarshal(raw, &sa); err != nil {
		return "", err
	}
	email := sa.Annotations[identityAnnotation]
	if email == "" || strings.ContainsAny(email, "/ \r\n") {
		return "", errors.New("Kubernetes service account has no Google service account annotation.")
	}
	policy, err := d.identity.Policy(ctx, &iampb.GetIamPolicyRequest{Resource: "projects/-/serviceAccounts/" + email})
	if err != nil || !workloadBinding(policy, project, pod.Namespace, account) {
		return "", errors.New("Kubernetes service account lacks roles/iam.workloadIdentityUser on the Google service account.")
	}
	return email, nil
}

const metadataRelay = `
import http.server
import os
import urllib.error
import urllib.request

class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path != "/" and not self.path.startswith("/computeMetadata/v1/"):
            self.send_response(404)
            self.end_headers()
            return
        request = urllib.request.Request(os.environ["METADATA_UPSTREAM"] + self.path, headers={
            "Authorization": "Bearer " + os.environ["METADATA_SECRET"],
            "Metadata-Flavor": self.headers.get("Metadata-Flavor", ""),
            "X-Gcp-Local-Pod-IP": self.client_address[0],
        })
        try:
            result = urllib.request.urlopen(request, timeout=10)
        except urllib.error.HTTPError as error:
            result = error
        except OSError:
            self.send_response(502)
            self.end_headers()
            return
        with result:
            self.send_response(result.code)
            self.send_header("Metadata-Flavor", "Google")
            self.send_header("Content-Type", result.headers.get("Content-Type", "text/plain"))
            self.end_headers()
            self.wfile.write(result.read())

http.server.ThreadingHTTPServer(("0.0.0.0", 8080), Handler).serve_forever()
`

const identityManifest = `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: gcp-local-metadata
  namespace: kube-system
spec:
  replicas: 1
  selector:
    matchLabels:
      app: gcp-local-metadata
  template:
    metadata:
      labels:
        app: gcp-local-metadata
        relay-version: %q
    spec:
      nodeSelector:
        node-role.kubernetes.io/control-plane: "true"
      automountServiceAccountToken: false
      containers:
      - name: metadata
        image: %s
        imagePullPolicy: IfNotPresent
        env:
        - name: METADATA_UPSTREAM
          value: %q
        - name: METADATA_SECRET
          valueFrom:
            secretKeyRef:
              name: gcp-local-metadata
              key: relay
        command:
        - python
        - -c
        - |
%s
---
apiVersion: v1
kind: Secret
metadata:
  name: gcp-local-metadata
  namespace: kube-system
stringData:
  relay: %q
---
apiVersion: v1
kind: Service
metadata:
  name: gcp-local-metadata
  namespace: kube-system
spec:
  selector:
    app: gcp-local-metadata
  ports:
  - port: 80
    targetPort: 8080
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: coredns-custom
  namespace: kube-system
data:
  gcp-local-metadata.override: |
    rewrite stop name exact metadata.google.internal gcp-local-metadata.kube-system.svc.cluster.local answer auto
`
