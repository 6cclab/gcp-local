package vpcaccess

import (
	"errors"
	"testing"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	vpcapi "cloud.google.com/go/vpcaccess/apiv1"
	pb "cloud.google.com/go/vpcaccess/apiv1/vpcaccesspb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	discovery "google.golang.org/api/vpcaccess/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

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

func newClients(t *testing.T, s *Service) (*vpcapi.Client, *discovery.Service) {
	t.Helper()
	h, err := s.Handler()
	noError(t, err)
	httpClient := resttest.Client(h)
	c, err := vpcapi.NewRESTClient(t.Context(), option.WithEndpoint("http://local"), option.WithHTTPClient(httpClient), option.WithoutAuthentication())
	noError(t, err)
	t.Cleanup(func() { noError(t, c.Close()) })
	// The Discovery client covers the PATCH method missing from the Go protos.
	d, err := discovery.NewService(t.Context(), option.WithEndpoint("http://local/"), option.WithHTTPClient(httpClient))
	noError(t, err)
	return c, d
}

func TestConnectorREST(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	now := time.Unix(1700000000, 0).UTC()
	s := Open(dir, func() time.Time { return now })
	t.Cleanup(func() { noError(t, s.Close()) })
	c, discoveryClient := newClients(t, s)

	const project = "test-project"
	const parent = "projects/" + project + "/locations/us-central1"
	r := &pb.CreateConnectorRequest{Parent: parent, ConnectorId: "network", Connector: &pb.Connector{Network: "default", IpCidrRange: "10.8.0.0/28"}}
	create, err := c.CreateConnector(ctx, r)
	noError(t, err)
	if !create.Done() {
		t.Fatal("connector create operation is pending")
	}
	conn, err := create.Wait(ctx)
	noError(t, err)
	if conn.Name != parent+"/connectors/network" || conn.State != pb.Connector_READY || conn.MachineType != "e2-micro" ||
		conn.MinInstances != 2 || conn.MaxInstances != 10 || conn.MinThroughput != 200 || conn.MaxThroughput != 1000 ||
		len(conn.ConnectedProjects) != 1 || conn.ConnectedProjects[0] != project {
		t.Fatalf("connector defaults: %v", conn)
	}
	r.ConnectorId = "collision"
	r.Connector.Network = "projects/" + project + "/global/networks/default"
	_, err = c.CreateConnector(ctx, r)
	httpError(t, err, 409)
	r.Connector.IpCidrRange = "10.8.0.0/24"
	_, err = c.CreateConnector(ctx, r)
	httpError(t, err, 400)
	r.Connector.IpCidrRange = "10.8.0.0/28"
	r.ConnectorId = "Bad"
	_, err = c.CreateConnector(ctx, r)
	httpError(t, err, 400)

	patch, err := discoveryClient.Projects.Locations.Connectors.Patch(conn.Name, &discovery.Connector{
		MinThroughput: 300, MaxInstances: 7,
	}).UpdateMask("minThroughput,maxInstances").Do()
	noError(t, err)
	updated := &pb.Connector{}
	noError(t, (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(patch.Response, updated))
	if !patch.Done || updated.Network != conn.Network || updated.IpCidrRange != conn.IpCidrRange ||
		updated.MinInstances != 3 || updated.MinThroughput != 300 || updated.MaxInstances != 7 || updated.MaxThroughput != 700 {
		t.Fatalf("patch operation: %v, connector %v", patch, updated)
	}
	_, err = discoveryClient.Projects.Locations.Connectors.Patch(conn.Name, &discovery.Connector{Network: "another"}).UpdateMask("network").Do()
	httpError(t, err, 400)

	createSubnet, err := c.CreateConnector(ctx, &pb.CreateConnectorRequest{
		Parent: parent, ConnectorId: "subnet", Connector: &pb.Connector{Subnet: &pb.Connector_Subnet{Name: "dedicated"}},
	})
	noError(t, err)
	subnet, err := createSubnet.Wait(ctx)
	noError(t, err)
	if subnet.GetSubnet().GetProjectId() != project {
		t.Fatalf("subnet project: %v", subnet)
	}
	byNumber := "projects/" + gcplocal.ProjectNumber(project) + "/locations/us-central1/connectors/network"
	got, err := c.GetConnector(ctx, &pb.GetConnectorRequest{Name: byNumber})
	noError(t, err)
	if !proto.Equal(got, updated) {
		t.Fatalf("get connector: %v", got)
	}
	pager := iterator.NewPager(c.ListConnectors(ctx, &pb.ListConnectorsRequest{Parent: parent}), 1, "")
	var page []*pb.Connector
	token, err := pager.NextPage(&page)
	noError(t, err)
	if len(page) != 1 || !proto.Equal(page[0], updated) || token == "" {
		t.Fatalf("connector page: %v, token %q", page, token)
	}
	page = nil
	token, err = pager.NextPage(&page)
	noError(t, err)
	if len(page) != 1 || !proto.Equal(page[0], subnet) || token != "" {
		t.Fatalf("second connector page: %v, token %q", page, token)
	}

	noError(t, s.Close())
	reopened := Open(dir, nil)
	t.Cleanup(func() { noError(t, reopened.Close()) })
	c, _ = newClients(t, reopened)
	got, err = c.GetConnector(ctx, &pb.GetConnectorRequest{Name: conn.Name})
	noError(t, err)
	if !proto.Equal(got, updated) {
		t.Fatalf("reopened connector: %v", got)
	}
	op, err := c.GetOperation(ctx, &longrunningpb.GetOperationRequest{Name: create.Name()})
	noError(t, err)
	metadata := &pb.OperationMetadata{}
	noError(t, op.GetMetadata().UnmarshalTo(metadata))
	if !op.Done || !metadata.GetEndTime().AsTime().Equal(now) {
		t.Fatalf("reopened operation: %v", op)
	}
	for _, name := range []string{conn.Name, subnet.Name} {
		del, err := c.DeleteConnector(ctx, &pb.DeleteConnectorRequest{Name: name})
		noError(t, err)
		noError(t, del.Wait(ctx))
	}
	_, err = c.GetConnector(ctx, &pb.GetConnectorRequest{Name: conn.Name})
	httpError(t, err, 404)
}
