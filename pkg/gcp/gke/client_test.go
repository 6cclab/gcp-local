package gke

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	container "cloud.google.com/go/container/apiv1"
	pb "cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type fakeRuntime struct {
	ready   bool
	spec    *pb.Cluster
	cap     int32
	deleted bool
}

func (f *fakeRuntime) Reconcile(_ context.Context, _ string, c *pb.Cluster, cap int32) (string, string, bool, error) {
	f.spec, f.cap = c, cap
	return "127.0.0.1:12345", "dGVzdA==", f.ready, nil
}

func (f *fakeRuntime) Delete(_ context.Context, _ string, _ *pb.Cluster) error {
	f.deleted = true
	return nil
}

func (*fakeRuntime) Close(context.Context) error { return nil }

func TestClusterManagerClients(t *testing.T) {
	for _, transport := range []string{"REST", "gRPC"} {
		t.Run(transport, func(t *testing.T) { testClusterManagerClient(t, transport) })
	}
}

func testClusterManagerClient(t *testing.T, transport string) {
	ctx := context.Background()
	dir := t.TempDir()
	at := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	now := func() time.Time { return at }
	runtime := &fakeRuntime{}
	s, err := Open(dir, runtime, 2, now)
	must(t, err)
	h, err := s.Handler()
	must(t, err)
	server := httptest.NewUnstartedServer(h)
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetHTTP1(true)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	defer server.Close()
	var client *container.ClusterManagerClient
	switch transport {
	case "REST":
		client, err = container.NewClusterManagerRESTClient(ctx, option.WithEndpoint(server.URL), option.WithoutAuthentication())
	case "gRPC":
		client, err = container.NewClusterManagerClient(ctx, option.WithEndpoint(server.Listener.Addr().String()),
			option.WithoutAuthentication(), option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	}
	must(t, err)
	defer client.Close()
	step := func() { at = at.Add(time.Second); must(t, s.Tick(ctx)) }
	get := func() *pb.Cluster {
		out, err := client.GetCluster(ctx, &pb.GetClusterRequest{Name: testCluster})
		must(t, err)
		return out
	}
	opStatus := func(op *pb.Operation, want pb.Operation_Status) *pb.Operation {
		t.Helper()
		out, err := client.GetOperation(ctx, &pb.GetOperationRequest{Name: testLocation + "/operations/" + op.Name})
		must(t, err)
		if out.Status != want {
			t.Fatalf("operation %s: %s, want %s", op.Name, out.Status, want)
		}
		return out
	}

	req := &pb.CreateClusterRequest{Parent: testLocation, Cluster: &pb.Cluster{Name: "test-cluster", InitialNodeCount: 1}}
	op, err := client.CreateCluster(ctx, req)
	must(t, err)
	if op.OperationType != pb.Operation_CREATE_CLUSTER || get().Status != pb.Cluster_PROVISIONING {
		t.Fatalf("create: %v", op)
	}
	opStatus(op, pb.Operation_PENDING)
	step()
	opStatus(op, pb.Operation_RUNNING)
	if get().Status != pb.Cluster_PROVISIONING {
		t.Fatal("cluster marked ready before runtime")
	}
	runtime.ready = true
	step()
	if opStatus(op, pb.Operation_DONE).GetError() != nil {
		t.Fatal("cluster creation failed")
	}
	if c := get(); c.Status != pb.Cluster_RUNNING || c.Endpoint != "127.0.0.1:12345" || c.NodePools[0].Name != "default-pool" {
		t.Fatalf("cluster: %v", c)
	}
	if _, err := client.CreateCluster(ctx, req); errorCode(err) != codes.AlreadyExists {
		t.Fatalf("duplicate: %v", err)
	}

	op, err = client.CreateNodePool(ctx, &pb.CreateNodePoolRequest{Parent: testCluster, NodePool: &pb.NodePool{Name: "workers", InitialNodeCount: 1}})
	must(t, err)
	if get().Status != pb.Cluster_RECONCILING {
		t.Fatal("cluster should be reconciling")
	}
	step()
	opStatus(op, pb.Operation_DONE)
	name := testCluster + "/nodePools/workers"
	op, err = client.SetNodePoolSize(ctx, &pb.SetNodePoolSizeRequest{Name: name, NodeCount: 5})
	must(t, err)
	step()
	opStatus(op, pb.Operation_DONE)
	pool, err := client.GetNodePool(ctx, &pb.GetNodePoolRequest{Name: name})
	must(t, err)
	if pool.InitialNodeCount != 5 || runtime.cap != 2 || !strings.Contains(pool.StatusMessage, "2 local nodes") {
		t.Fatalf("resized pool: %v", pool)
	}
	cancel, err := client.UpdateNodePool(ctx, &pb.UpdateNodePoolRequest{Name: name, NodeVersion: previousVersion})
	must(t, err)
	runtime.ready = false
	step()
	opStatus(cancel, pb.Operation_RUNNING)
	must(t, client.CancelOperation(ctx, &pb.CancelOperationRequest{Name: testLocation + "/operations/" + cancel.Name}))
	if got := opStatus(cancel, pb.Operation_DONE); got.GetError().GetCode() != int32(codes.Canceled) {
		t.Fatalf("cancelled operation: %v", got)
	}
	pool, err = client.GetNodePool(ctx, &pb.GetNodePoolRequest{Name: name})
	must(t, err)
	if pool.Version != Version || get().Status != pb.Cluster_RECONCILING {
		t.Fatalf("cancel did not restore previous pool spec: %v", pool)
	}
	runtime.ready = true
	step()

	res, err := http.Get(server.URL + "/v1beta1/projects/my-project/locations/-/clusters")
	must(t, err)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("v1beta1 listing returned %d", res.StatusCode)
	}

	op, err = client.DeleteCluster(ctx, &pb.DeleteClusterRequest{Name: testCluster})
	must(t, err)
	if get().Status != pb.Cluster_STOPPING {
		t.Fatal("cluster should be stopping")
	}
	step()
	opStatus(op, pb.Operation_DONE)
	if !runtime.deleted {
		t.Fatal("runtime was not deleted")
	}
	list, err := client.ListClusters(ctx, &pb.ListClustersRequest{Parent: "projects/my-project/locations/-"})
	must(t, err)
	if len(list.Clusters) != 0 {
		t.Fatalf("clusters after delete: %v", list)
	}
	ops, err := client.ListOperations(ctx, &pb.ListOperationsRequest{Parent: "projects/my-project/locations/-"})
	must(t, err)
	if len(ops.Operations) != 5 {
		t.Fatalf("operations: %v", ops)
	}

	reopened, err := Open(dir, &fakeRuntime{}, 2, now)
	must(t, err)
	persisted, err := reopened.GetOperation(ctx, &pb.GetOperationRequest{Name: testLocation + "/operations/" + op.Name})
	must(t, err)
	if persisted.Status != pb.Operation_DONE {
		t.Fatalf("persisted operation: %v", persisted)
	}
}

func errorCode(err error) codes.Code {
	// REST clients return googleapi errors for HTTP responses.
	var apiError *googleapi.Error
	if errors.As(err, &apiError) && apiError.Code == http.StatusConflict {
		return codes.AlreadyExists
	}
	return status.Code(err)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
