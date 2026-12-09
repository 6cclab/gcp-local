package gke

import (
	"context"
	"encoding/base64"
	"os"
	"testing"
	"time"

	pb "cloud.google.com/go/container/apiv1/containerpb"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/local"
)

const testLocation = "projects/my-project/locations/europe-west1-b"
const testCluster = testLocation + "/clusters/test-cluster"

func TestDockerCluster(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to run k3s in Docker")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	dir := t.TempDir()
	d := &containers.Docker{}
	runtime := NewDocker(d, dir, TokenAuthorizer{})
	service, err := Open(dir, runtime, 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := service.Close(ctx); err != nil {
			t.Error(err)
		}
		if err := Reset(ctx, d, dir, ""); err != nil {
			t.Error(err)
		}
	})
	op, err := service.CreateCluster(ctx, &pb.CreateClusterRequest{Parent: testLocation, Cluster: &pb.Cluster{
		Name: "test-cluster", NodePools: []*pb.NodePool{{Name: "workers", InitialNodeCount: 2, Config: &pb.NodeConfig{
			MachineType: "e2-standard-2", Labels: map[string]string{"workload": "demo"},
			Taints: []*pb.NodeTaint{{Key: "workload", Value: "demo", Effect: pb.NodeTaint_NO_SCHEDULE}},
		}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	runOperation := func(op *pb.Operation) {
		t.Helper()
		err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
			if err := service.Tick(ctx); err != nil {
				return false, err
			}
			got, err := service.GetOperation(ctx, &pb.GetOperationRequest{Name: testLocation + "/operations/" + op.Name})
			if err != nil {
				return false, err
			}
			if got.Error != nil {
				t.Fatalf("operation failed: %v", got.Error)
			}
			return got.Status == pb.Operation_DONE, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	runOperation(op)

	cluster, err := service.GetCluster(ctx, &pb.GetClusterRequest{Name: testCluster})
	if err != nil {
		t.Fatal(err)
	}
	ca, err := base64.StdEncoding.DecodeString(cluster.MasterAuth.ClusterCaCertificate)
	if err != nil {
		t.Fatal(err)
	}
	client, err := coreclient.NewForConfig(&rest.Config{Host: "https://" + cluster.Endpoint,
		TLSClientConfig: rest.TLSClientConfig{CAData: ca}, BearerToken: iamcheck.AdminToken})
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := client.Nodes().List(ctx, meta.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	poolNodes := 0
	for _, node := range nodes.Items {
		ready := false
		for _, condition := range node.Status.Conditions {
			ready = ready || condition.Type == core.NodeReady && condition.Status == core.ConditionTrue
		}
		if !ready {
			t.Errorf("%s is not Ready", node.Name)
		}
		if node.Labels["cloud.google.com/gke-nodepool"] == "workers" {
			poolNodes++
			if node.Labels["node.kubernetes.io/instance-type"] != "e2-standard-2" || node.Labels["workload"] != "demo" {
				t.Errorf("node labels: %v", node.Labels)
			}
			if len(node.Spec.Taints) != 1 || node.Spec.Taints[0].Key != "workload" || node.Spec.Taints[0].Effect != core.TaintEffectNoSchedule {
				t.Errorf("node taints: %v", node.Spec.Taints)
			}
		}
	}
	if len(nodes.Items) != 3 || poolNodes != 2 {
		t.Fatalf("got %d nodes, %d in workers pool", len(nodes.Items), poolNodes)
	}

	pods := client.Pods("default")
	pod, err := pods.Create(ctx, &core.Pod{
		ObjectMeta: meta.ObjectMeta{Name: "gke-test"},
		Spec: core.PodSpec{
			RestartPolicy: core.RestartPolicyNever,
			NodeSelector:  map[string]string{"cloud.google.com/gke-nodepool": "workers"},
			Tolerations:   []core.Toleration{{Key: "workload", Value: "demo", Effect: core.TaintEffectNoSchedule}},
			Containers:    []core.Container{{Name: "hello", Image: "busybox:1.37.0", Command: []string{"sh", "-c", "echo hello"}}},
		},
	}, meta.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		pod, err = pods.Get(ctx, pod.Name, meta.GetOptions{})
		if err != nil {
			return false, err
		}
		if pod.Status.Phase == core.PodFailed {
			t.Fatalf("pod failed: %+v", pod.Status)
		}
		return pod.Status.Phase == core.PodSucceeded, nil
	}); err != nil {
		t.Fatalf("wait for pod: %v, status: %+v", err, pod.Status)
	}

	keys, err := service.GetJSONWebKeys(ctx, &pb.GetJSONWebKeysRequest{Parent: testCluster})
	if err != nil || len(keys.GetKeys()) == 0 {
		t.Fatalf("cluster keys: %v, %v", keys, err)
	}

	// The API address and data survive a normal emulator restart.
	if err := service.Close(ctx); err != nil {
		t.Fatal(err)
	}
	runtime = NewDocker(d, dir, TokenAuthorizer{})
	service, err = Open(dir, runtime, 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		if err := service.Tick(ctx); err != nil {
			return false, err
		}
		got, err := service.GetCluster(ctx, &pb.GetClusterRequest{Name: testCluster})
		if err != nil {
			return false, err
		}
		if got.Status == pb.Cluster_ERROR {
			t.Fatalf("restore: %s", got.StatusMessage)
		}
		return got.Status == pb.Cluster_RUNNING, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := pods.Get(ctx, "gke-test", meta.GetOptions{}); err != nil {
		t.Fatalf("pod after restart: %v", err)
	}

	op, err = service.DeleteCluster(ctx, &pb.DeleteClusterRequest{Name: testCluster})
	if err != nil {
		t.Fatal(err)
	}
	runOperation(op)
	labels := map[string]string{containers.LabelState: local.StateKey(dir), containers.LabelKind: kind}
	if names, err := d.Running(ctx, labels); err != nil || len(names) != 0 {
		t.Fatalf("containers after delete: %v, %v", names, err)
	}
	if volumes, err := d.Volumes(ctx, labels); err != nil || len(volumes) != 0 {
		t.Fatalf("volumes after delete: %v, %v", volumes, err)
	}
}
