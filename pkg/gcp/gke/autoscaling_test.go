package gke

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	container "cloud.google.com/go/container/apiv1"
	pb "cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/api/option"
)

type autoscalingRuntime struct {
	fakeRuntime
	activity PoolActivity
}

func (r *autoscalingRuntime) NodePoolActivity(context.Context, string, *pb.Cluster) (map[string]PoolActivity, error) {
	return map[string]PoolActivity{"workers": r.activity}, nil
}

func TestNodePoolAutoscalingREST(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2025, 6, 2, 13, 30, 0, 0, time.UTC)
	runtime := &autoscalingRuntime{fakeRuntime: fakeRuntime{ready: true}}
	service, err := Open(t.TempDir(), runtime, 4, func() time.Time { return at })
	must(t, err)
	handler, err := service.Handler()
	must(t, err)
	server := httptest.NewServer(handler)
	defer server.Close()
	client, err := container.NewClusterManagerRESTClient(ctx, option.WithEndpoint(server.URL), option.WithoutAuthentication())
	must(t, err)
	defer client.Close()
	_, err = client.CreateCluster(ctx, &pb.CreateClusterRequest{Parent: testLocation, Cluster: &pb.Cluster{
		Name: "test-cluster", NodePools: []*pb.NodePool{{Name: "workers", InitialNodeCount: 1,
			Autoscaling: &pb.NodePoolAutoscaling{Enabled: true, MinNodeCount: 1, MaxNodeCount: 3}}},
	}})
	must(t, err)
	step := func(by time.Duration) {
		at = at.Add(by)
		must(t, service.Tick(ctx))
	}
	check := func(count int32) {
		c, err := client.GetCluster(ctx, &pb.GetClusterRequest{Name: testCluster})
		must(t, err)
		if c.GetCurrentNodeCount() != count || c.NodePools[0].GetInitialNodeCount() != 1 || runtime.spec.NodePools[0].GetInitialNodeCount() != count {
			t.Fatalf("node count = %d, pool initial = %d, runtime = %d, want %d running", c.GetCurrentNodeCount(), c.NodePools[0].GetInitialNodeCount(), runtime.spec.NodePools[0].GetInitialNodeCount(), count)
		}
	}
	step(time.Second)
	check(1)
	runtime.activity.Pending = true
	step(time.Second)
	step(time.Second)
	check(2)
	runtime.activity = PoolActivity{IdleTail: true}
	step(time.Second)
	step(9 * time.Minute)
	check(2)
	step(time.Minute)
	step(time.Second)
	check(1)
}
