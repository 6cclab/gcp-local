package netconnectivity

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	pb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"google.golang.org/api/googleapi"
	api "google.golang.org/api/networkconnectivity/v1"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/rest/resttest"
)

func noError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func httpError(t *testing.T, err error, code int) {
	t.Helper()
	var apiErr *googleapi.Error
	if !errors.As(err, &apiErr) || apiErr.Code != code {
		t.Fatalf("got %v, want HTTP %d", err, code)
	}
}

func newClient(t *testing.T, s *Service) *api.Service {
	t.Helper()
	h, err := s.Handler()
	noError(t, err)
	// CrossNetworkAutomation's pinned apiv1 client offers only gRPC.
	c, err := api.NewService(t.Context(), option.WithEndpoint("http://local/"), option.WithHTTPClient(resttest.Client(h)))
	noError(t, err)
	return c
}

func operationPolicy(t *testing.T, op *api.GoogleLongrunningOperation) *pb.ServiceConnectionPolicy {
	t.Helper()
	if !op.Done || op.Error != nil {
		t.Fatalf("operation did not succeed: %v", op)
	}
	var envelope map[string]json.RawMessage
	noError(t, json.Unmarshal(op.Response, &envelope))
	if string(envelope["@type"]) != `"type.googleapis.com/google.cloud.networkconnectivity.v1.ServiceConnectionPolicy"` {
		t.Fatalf("wrong operation response: %s", op.Response)
	}
	policy := &pb.ServiceConnectionPolicy{}
	noError(t, (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(op.Response, policy))
	return policy
}

func TestPolicyREST(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1700000000, 0).UTC()
	s := Open(dir, func() time.Time { return now })
	t.Cleanup(func() { noError(t, s.Close()) })
	c := newClient(t, s)
	policies := c.Projects.Locations.ServiceConnectionPolicies

	const parent = "projects/test-project/locations/us-central1"
	const network = "projects/test-project/global/networks/default"
	subnets := []string{"projects/test-project/regions/us-central1/subnetworks/psc"}
	input := &api.ServiceConnectionPolicy{Network: network, ServiceClass: "google-cloud-sql", PscConfig: &api.PscConfig{Subnetworks: subnets, Limit: 2}}
	create, err := policies.Create(parent, input).ServiceConnectionPolicyId("policy").Do()
	noError(t, err)
	p := operationPolicy(t, create)
	if p.Name != parent+"/serviceConnectionPolicies/policy" || p.GetEtag() == "" || p.Infrastructure != pb.Infrastructure_PSC ||
		!p.CreateTime.AsTime().Equal(now) || !p.UpdateTime.AsTime().Equal(now) ||
		len(p.PscConnections) != 0 || p.GetPscConfig().GetLimit() != 2 {
		t.Fatalf("created policy: %v", p)
	}
	_, err = policies.Create(parent, input).ServiceConnectionPolicyId("policy").Do()
	httpError(t, err, 409)
	input.Network = "https://www.googleapis.com/compute/v1/" + network
	_, err = policies.Create(parent, input).ServiceConnectionPolicyId("duplicate").Do()
	httpError(t, err, 409)
	input.ServiceClass = "other-class"
	second, err := policies.Create(parent, input).ServiceConnectionPolicyId("second").Do()
	noError(t, err)
	q := operationPolicy(t, second)
	if q.Network != input.Network {
		t.Fatalf("network ref changed: %s", q.Network)
	}
	input.PscConfig = nil
	_, err = policies.Create(parent, input).ServiceConnectionPolicyId("no-subnets").Do()
	httpError(t, err, 400)

	now = now.Add(time.Minute)
	patch := &api.ServiceConnectionPolicy{Description: "patched", Etag: p.GetEtag(), PscConfig: &api.PscConfig{Limit: 3}}
	up, err := policies.Patch(p.Name, patch).UpdateMask("description,pscConfig.limit").Do()
	noError(t, err)
	updated := operationPolicy(t, up)
	if updated.Description != patch.Description || updated.GetPscConfig().GetLimit() != 3 ||
		!slices.Equal(updated.GetPscConfig().GetSubnetworks(), subnets) ||
		updated.GetEtag() == patch.Etag || !updated.UpdateTime.AsTime().Equal(now) ||
		!updated.CreateTime.AsTime().Equal(p.CreateTime.AsTime()) {
		t.Fatalf("updated policy: %v", updated)
	}
	_, err = policies.Patch(p.Name, patch).UpdateMask("description").Do()
	httpError(t, err, 409)
	_, err = policies.Patch(p.Name, &api.ServiceConnectionPolicy{Network: "elsewhere"}).UpdateMask("network").Do()
	httpError(t, err, 400)
	_, err = policies.Delete(p.Name).Etag(p.GetEtag()).Do()
	httpError(t, err, 409)

	byNumber := "projects/" + gcplocal.ProjectNumber("test-project") + "/locations/us-central1/serviceConnectionPolicies/policy"
	got, err := policies.Get(byNumber).Do()
	noError(t, err)
	if got.Name != p.Name || got.Etag != updated.GetEtag() || got.Description != updated.Description {
		t.Fatalf("get policy: %v", got)
	}
	page, err := policies.List(parent).PageSize(1).Do()
	noError(t, err)
	if len(page.ServiceConnectionPolicies) != 1 || page.ServiceConnectionPolicies[0].Name != p.Name || page.NextPageToken == "" {
		t.Fatalf("policy page: %+v", page)
	}
	page, err = policies.List(parent).PageSize(1).PageToken(page.NextPageToken).Do()
	noError(t, err)
	if len(page.ServiceConnectionPolicies) != 1 || page.ServiceConnectionPolicies[0].Name != q.Name || page.NextPageToken != "" {
		t.Fatalf("second policy page: %+v", page)
	}

	noError(t, s.Close())
	reopened := Open(dir, nil)
	t.Cleanup(func() { noError(t, reopened.Close()) })
	c = newClient(t, reopened)
	policies = c.Projects.Locations.ServiceConnectionPolicies
	got, err = policies.Get(p.Name).Do()
	noError(t, err)
	if got.Etag != updated.GetEtag() || got.PscConfig.Limit != 3 {
		t.Fatalf("reopened policy: %+v", got)
	}
	ops := c.Projects.Locations.Operations
	persisted, err := ops.Get(create.Name).Do()
	noError(t, err)
	if created := operationPolicy(t, persisted); created.GetEtag() != p.GetEtag() {
		t.Fatalf("persisted create response: %v", created)
	}
	_, err = ops.Cancel(create.Name, &api.GoogleLongrunningCancelOperationRequest{}).Do()
	noError(t, err)
	_, err = ops.Delete(create.Name).Do()
	noError(t, err)
	_, err = ops.Get(create.Name).Do()
	httpError(t, err, 404)
	_, err = c.Projects.Locations.ServiceConnectionMaps.List(parent).Do()
	httpError(t, err, 501)
	_, err = c.Projects.Locations.InternalRanges.List(parent).Do()
	httpError(t, err, 501)

	del, err := policies.Delete(p.Name).Etag(updated.GetEtag()).Do()
	noError(t, err)
	if !del.Done || del.Error != nil {
		t.Fatalf("delete operation: %+v", del)
	}
	_, err = policies.Get(p.Name).Do()
	httpError(t, err, 404)
}
