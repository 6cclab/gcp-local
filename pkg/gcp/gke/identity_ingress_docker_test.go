package gke

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	pb "cloud.google.com/go/container/apiv1/containerpb"
	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	"cloud.google.com/go/iam/apiv1/iampb"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/compute"
	"github.com/6cclab/stackyard/pkg/gcp/iam"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
)

func TestDockerWorkloadIdentityAndIngress(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to run k3s in Docker")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()
	dir := t.TempDir()
	docker := &containers.Docker{}
	must(t, docker.Available(ctx))
	computeSvc, err := compute.Open(dir, compute.Options{})
	must(t, err)
	t.Cleanup(func() { must(t, computeSvc.Close()) })
	runtime := NewDocker(docker, dir, TokenAuthorizer{})
	runtime.SetIngressCompute(computeSvc)
	tokens := iamcheck.NewTokens(nil, nil)
	accounts, err := iam.Open(dir, nil)
	must(t, err)
	t.Cleanup(func() { must(t, accounts.Close()) })
	account, err := accounts.CreateServiceAccount(ctx, &adminpb.CreateServiceAccountRequest{Name: "projects/my-project", AccountId: "workload"})
	must(t, err)
	email := account.GetEmail()
	_, err = accounts.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: account.GetName(), Policy: &iampb.Policy{
		Bindings: []*iampb.Binding{
			{Role: "roles/iam.workloadIdentityUser", Members: []string{"serviceAccount:my-project.svc.id.goog[default/allowed]"}},
		},
	}})
	must(t, err)
	runtime.SetWorkloadIdentity(WorkloadIdentity{Tokens: tokens, Policy: accounts.GetIamPolicy})
	service, err := Open(dir, runtime, 3, nil)
	must(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		must(t, service.Close(ctx))
		must(t, Reset(ctx, docker, dir, ""))
	})
	_, err = service.CreateCluster(ctx, &pb.CreateClusterRequest{Parent: testLocation, Cluster: &pb.Cluster{
		Name: "test-cluster", Autopilot: &pb.Autopilot{Enabled: true},
		WorkloadIdentityConfig: &pb.WorkloadIdentityConfig{WorkloadPool: "my-project.svc.id.goog"},
	}})
	must(t, err)
	err = wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		if err := service.Tick(ctx); err != nil {
			return false, err
		}
		cluster, err := service.GetCluster(ctx, &pb.GetClusterRequest{Name: testCluster})
		if err != nil {
			return false, err
		}
		if cluster.Status == pb.Cluster_ERROR {
			t.Fatal(cluster.StatusMessage)
		}
		return cluster.Status == pb.Cluster_RUNNING, nil
	})
	must(t, err)
	cluster, err := service.GetCluster(ctx, &pb.GetClusterRequest{Name: testCluster})
	must(t, err)
	server := runtime.clusterName("my-project", cluster) + "-server"
	must(t, runtime.pullImage(ctx, "alpine:3.20"))
	must(t, docker.ImportK3sImage(ctx, server, "alpine:3.20"))
	_, err = runtime.applyManifest(ctx, server, `
apiVersion: v1
kind: ServiceAccount
metadata:
  name: allowed
  annotations:
    iam.gke.io/gcp-service-account: workload@my-project.iam.gserviceaccount.com
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: denied
  annotations:
    iam.gke.io/gcp-service-account: workload@my-project.iam.gserviceaccount.com
---
apiVersion: v1
kind: Pod
metadata:
  name: allowed
  labels:
    app: sample
spec:
  serviceAccountName: allowed
  containers:
  - name: web
    image: `+metadataImage+`
    imagePullPolicy: Never
    command: [sh, -c, "echo ingress-content >/tmp/index.html && exec python -m http.server 8080 --directory /tmp"]
---
apiVersion: v1
kind: Pod
metadata:
  name: denied
spec:
  serviceAccountName: denied
  containers:
  - name: workload
    image: alpine:3.20
    imagePullPolicy: Never
    command: [sleep, "3600"]
---
apiVersion: v1
kind: Service
metadata:
  name: web
spec:
  type: NodePort
  selector:
    app: sample
  ports:
  - port: 80
    targetPort: 8080
---
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: web
spec:
  ingressClassName: gce
  rules:
  - host: local.example.test
    http:
      paths:
      - path: /
        pathType: Prefix
        backend:
          service:
            name: web
            port:
              number: 80
`)
	must(t, err)
	t.Run("WorkloadIdentity", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		const metadata = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
		var token, lastOutput string
		err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
			out, err := runtime.kubectl(ctx, server, "exec", "allowed", "--", "wget", "-T", "3", "-qO-", "--header=Metadata-Flavor: Google", metadata)
			if ctx.Err() != nil {
				// Keep the last real answer, not the deadline cutting this call short.
				return false, nil
			}
			lastOutput = string(out)
			if err != nil {
				lastOutput += " " + err.Error()
				return false, nil
			}
			var response struct {
				AccessToken string `json:"access_token"`
			}
			if err := json.Unmarshal(out, &response); err != nil {
				return false, err
			}
			token = response.AccessToken
			return token != "", nil
		})
		if err != nil {
			pods, _ := runtime.kubectl(context.Background(), server, "get", "pods", "-A", "-o", "wide")
			relay, _ := runtime.kubectl(context.Background(), server, "-n", "kube-system", "logs", "deployment/"+metadataName, "--tail=20")
			t.Fatalf("metadata: %v, last output %q\n%s\nrelay logs:\n%s", err, lastOutput, pods, relay)
		}
		principal, err := tokens.Resolve(token)
		must(t, err)
		if principal.Member != "serviceAccount:"+email {
			t.Fatalf("principal = %+v", principal)
		}
		out, err := runtime.kubectl(ctx, server, "exec", "denied", "--", "wget", "-T", "3", "-O-", "--header=Metadata-Flavor: Google", metadata)
		if err == nil || !strings.Contains(string(out)+err.Error(), "403") {
			t.Fatalf("unbound workload: %s, %v", out, err)
		}
	})
	t.Run("GCEIngress", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
			if err := service.Tick(ctx); err != nil {
				return false, err
			}
			lbs := computeSvc.LoadBalancers("my-project")
			if len(lbs) != 1 {
				return false, nil
			}
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, lbs[0].URL, nil)
			req.Host = "local.example.test"
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return false, nil
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			return err == nil && resp.StatusCode == http.StatusOK && string(body) == "ingress-content\n", err
		})
		must(t, err)
		out, err := runtime.kubectl(ctx, server, "get", "ingress", "web", "-o", "jsonpath={.status.loadBalancer.ingress[0].hostname}{.status.loadBalancer.ingress[0].ip}")
		must(t, err)
		if len(out) == 0 {
			t.Fatal("Ingress status has no address")
		}
		_, err = runtime.kubectl(ctx, server, "delete", "ingress", "web")
		must(t, err)
		must(t, service.Tick(ctx))
		if len(computeSvc.LoadBalancers("my-project")) != 0 {
			t.Fatal("deleted ingress kept its forwarding rule")
		}
	})
}
