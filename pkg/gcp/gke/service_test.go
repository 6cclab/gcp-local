package gke

import (
	"context"
	"testing"
	"time"

	pb "cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestValidation(t *testing.T) {
	for _, test := range []struct {
		name    string
		cluster *pb.Cluster
		valid   bool
	}{
		{"name", &pb.Cluster{Name: "Bad-", InitialNodeCount: 1}, false},
		{"count and pools", &pb.Cluster{Name: "sample", InitialNodeCount: 1, NodePools: []*pb.NodePool{{Name: "pool"}}}, false},
		{"missing pools", &pb.Cluster{Name: "sample"}, false},
		{"negative count", &pb.Cluster{Name: "sample", InitialNodeCount: -1}, false},
		{"default pool", &pb.Cluster{Name: "sample", InitialNodeCount: 1}, true},
		{"autopilot", &pb.Cluster{Name: "sample", Autopilot: &pb.Autopilot{Enabled: true}}, true},
		{"autopilot with pools", &pb.Cluster{Name: "sample", Autopilot: &pb.Autopilot{Enabled: true}, NodePools: []*pb.NodePool{{Name: "pool"}}}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := validateCluster(test.cluster); (err == nil) != test.valid {
				t.Fatalf("validate: %v", err)
			}
		})
	}
	for _, test := range []struct {
		location string
		valid    bool
	}{
		{"europe-west1", true}, {"us-central1-a", true}, {"northamerica-northeast2", true},
		{"not-a-region", false}, {"us-central1-abc", false}, {"../us-central1", false}, {"-", false},
	} {
		if got := locationName.MatchString(test.location); got != test.valid {
			t.Errorf("%q: %v", test.location, got)
		}
	}
}

func TestProvisioningTimeout(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 5, 1, 0, 0, 0, time.UTC)
	s, err := Open(t.TempDir(), &fakeRuntime{}, 3, func() time.Time { return now })
	must(t, err)
	op, err := s.CreateCluster(ctx, &pb.CreateClusterRequest{Parent: testLocation, Cluster: &pb.Cluster{Name: "test-cluster", Autopilot: &pb.Autopilot{Enabled: true}}})
	must(t, err)
	must(t, s.Tick(ctx))
	now = now.Add(5 * time.Minute)
	must(t, s.Tick(ctx))
	c, err := s.GetCluster(ctx, &pb.GetClusterRequest{Name: testCluster})
	must(t, err)
	if c.Status != pb.Cluster_ERROR {
		t.Fatalf("cluster status: %v", c.Status)
	}
	op, err = s.GetOperation(ctx, &pb.GetOperationRequest{Name: testLocation + "/operations/" + op.Name})
	must(t, err)
	if op.Status != pb.Operation_DONE || status.FromProto(op.Error).Code() != codes.DeadlineExceeded {
		t.Fatalf("operation: %v", op)
	}
}
