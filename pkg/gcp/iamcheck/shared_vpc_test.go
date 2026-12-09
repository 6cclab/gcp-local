package iamcheck_test

import (
	"context"
	"testing"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
)

func TestSharedVPCSubnetUsePermission(t *testing.T) {
	s := newStack(t)
	const principal = "user:developer@example.com"
	s.grant(t, devProject, "projects/"+devProject, "roles/compute.instanceAdmin.v1", principal)
	subnet := "projects/" + prodProject + "/regions/us-central1/subnetworks/shared"
	req := &computepb.InsertInstanceRequest{Project: devProject, Zone: "us-central1-a",
		InstanceResource: &computepb.Instance{NetworkInterfaces: []*computepb.NetworkInterface{{Subnetwork: proto.String("https://www.googleapis.com/compute/v1/" + subnet)}}}}
	ctx := iamcheck.WithPrincipal(context.Background(), iamcheck.Principal{Member: principal})
	method := "google.cloud.compute.v1.Instances.Insert"
	if err := s.guard.Authorize(ctx, method, req); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("without host subnetwork permission: %v", err)
	}
	s.grant(t, prodProject, subnet, "roles/compute.networkUser", principal)
	if err := s.guard.Authorize(ctx, method, req); err != nil {
		t.Fatalf("with host subnetwork permission: %v", err)
	}
}
