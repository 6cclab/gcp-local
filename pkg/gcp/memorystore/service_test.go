package memorystore

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"testing"
	"time"

	api "cloud.google.com/go/memorystore/apiv1"
	pb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	"github.com/googleapis/gax-go/v2/apierror"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/gcp/rest/resttest"
)

func noError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newClient(t *testing.T) *api.Client {
	t.Helper()
	now := time.Unix(1700000000, 0).UTC()
	s := Open(t.TempDir(), func() time.Time { return now })
	t.Cleanup(func() { noError(t, s.Close()) })
	h, err := s.Handler()
	noError(t, err)
	c, err := api.NewRESTClient(t.Context(), option.WithEndpoint("http://local"), option.WithHTTPClient(resttest.Client(h)), option.WithoutAuthentication())
	noError(t, err)
	t.Cleanup(func() { c.Close() })
	return c
}

// httpCode is the HTTP status of a REST client error, 0 for none.
func httpCode(err error) int {
	var apiErr *apierror.APIError
	if errors.As(err, &apiErr) {
		return apiErr.HTTPCode()
	}
	return 0
}

func connections(inst *pb.Instance) map[pb.ConnectionType]*pb.PscAutoConnection {
	out := map[pb.ConnectionType]*pb.PscAutoConnection{}
	for _, e := range inst.Endpoints {
		for _, c := range e.Connections {
			if a := c.GetPscAutoConnection(); a != nil {
				out[a.ConnectionType] = a
			}
		}
	}
	return out
}

// A single-node cache: Cluster Mode Disabled, IAM auth, server TLS and one
// auto-created endpoint.
func TestInstanceLifecycle(t *testing.T) {
	c := newClient(t)
	ctx := t.Context()
	const parent = "projects/test-project/locations/us-central1"
	const network = "projects/test-project/global/networks/vpc"

	op, err := c.CreateInstance(ctx, &pb.CreateInstanceRequest{Parent: parent, InstanceId: "cache", Instance: &pb.Instance{
		Mode: pb.Instance_CLUSTER_DISABLED, ShardCount: 1, ReplicaCount: proto.Int32(0),
		EngineVersion: "VALKEY_8_0", NodeType: pb.Instance_SHARED_CORE_NANO,
		AuthorizationMode: pb.Instance_IAM_AUTH, TransitEncryptionMode: pb.Instance_SERVER_AUTHENTICATION,
		DeletionProtectionEnabled: proto.Bool(true),
		Endpoints: []*pb.Instance_InstanceEndpoint{{Connections: []*pb.Instance_ConnectionDetail{{
			Connection: &pb.Instance_ConnectionDetail_PscAutoConnection{PscAutoConnection: &pb.PscAutoConnection{ProjectId: "test-project", Network: network}},
		}}}},
	}})
	noError(t, err)
	inst, err := op.Wait(ctx)
	noError(t, err)
	conns := connections(inst)
	primary := conns[pb.ConnectionType_CONNECTION_TYPE_PRIMARY]
	if inst.Name != parent+"/instances/cache" || inst.State != pb.Instance_ACTIVE || inst.Uid == "" || len(conns) != 1 || primary == nil ||
		primary.IpAddress == "" || primary.GetPort() != 6379 || primary.Network != network || primary.PscConnectionStatus != pb.PscConnectionStatus_ACTIVE {
		t.Fatalf("created instance: %v", inst)
	}

	got, err := c.GetInstance(ctx, &pb.GetInstanceRequest{Name: inst.Name})
	noError(t, err)
	if !proto.Equal(got, inst) {
		t.Fatalf("get: %v, want %v", got, inst)
	}

	ca, err := c.GetCertificateAuthority(ctx, &pb.GetCertificateAuthorityRequest{Name: inst.Name})
	noError(t, err)
	chains := ca.GetManagedServerCa().GetCaCerts()
	if len(chains) != 1 || len(chains[0].Certificates) != 1 {
		t.Fatalf("certificate authority: %v", ca)
	}
	block, _ := pem.Decode([]byte(chains[0].Certificates[0]))
	if block == nil {
		t.Fatalf("not PEM: %q", chains[0].Certificates[0])
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	noError(t, err)
	if !cert.IsCA {
		t.Fatalf("not a CA: %v", cert.Subject)
	}

	// A replica adds a reader endpoint; the primary keeps its address.
	op2, err := c.UpdateInstance(ctx, &pb.UpdateInstanceRequest{
		Instance:   &pb.Instance{Name: inst.Name, ReplicaCount: proto.Int32(1)},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"replica_count"}},
	})
	noError(t, err)
	updated, err := op2.Wait(ctx)
	noError(t, err)
	conns = connections(updated)
	if updated.GetReplicaCount() != 1 || conns[pb.ConnectionType_CONNECTION_TYPE_READER] == nil ||
		conns[pb.ConnectionType_CONNECTION_TYPE_PRIMARY].IpAddress != primary.IpAddress {
		t.Fatalf("updated instance: %v", updated)
	}
	_, err = c.UpdateInstance(ctx, &pb.UpdateInstanceRequest{
		Instance:   &pb.Instance{Name: inst.Name, Mode: pb.Instance_CLUSTER},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"mode"}},
	})
	if httpCode(err) != 400 {
		t.Fatalf("update of mode: %v", err)
	}

	list, err := c.ListInstances(ctx, &pb.ListInstancesRequest{Parent: parent}).Next()
	noError(t, err)
	if list.Name != inst.Name {
		t.Fatalf("list: %v", list)
	}

	if _, err := c.DeleteInstance(ctx, &pb.DeleteInstanceRequest{Name: inst.Name}); httpCode(err) != 400 {
		t.Fatalf("delete with deletion protection: %v", err)
	}
	op3, err := c.UpdateInstance(ctx, &pb.UpdateInstanceRequest{
		Instance:   &pb.Instance{Name: inst.Name, DeletionProtectionEnabled: proto.Bool(false)},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"deletion_protection_enabled"}},
	})
	noError(t, err)
	_, err = op3.Wait(ctx)
	noError(t, err)
	del, err := c.DeleteInstance(ctx, &pb.DeleteInstanceRequest{Name: inst.Name})
	noError(t, err)
	noError(t, del.Wait(ctx))
	if _, err := c.GetInstance(ctx, &pb.GetInstanceRequest{Name: inst.Name}); httpCode(err) != 404 {
		t.Fatalf("get after delete: %v", err)
	}
}

func TestCreateDefaultsAndChecks(t *testing.T) {
	c := newClient(t)
	ctx := t.Context()
	const parent = "projects/test-project/locations/us-central1"
	op, err := c.CreateInstance(ctx, &pb.CreateInstanceRequest{Parent: parent, InstanceId: "cluster", Instance: &pb.Instance{ShardCount: 3}})
	noError(t, err)
	inst, err := op.Wait(ctx)
	noError(t, err)
	if inst.Mode != pb.Instance_CLUSTER || inst.EngineVersion != "VALKEY_7_2" || inst.NodeType != pb.Instance_HIGHMEM_MEDIUM ||
		inst.AuthorizationMode != pb.Instance_AUTH_DISABLED || inst.TransitEncryptionMode != pb.Instance_TRANSIT_ENCRYPTION_DISABLED {
		t.Fatalf("defaults: %v", inst)
	}
	ca, err := c.GetCertificateAuthority(ctx, &pb.GetCertificateAuthorityRequest{Name: inst.Name})
	noError(t, err)
	if ca.GetManagedServerCa() != nil {
		t.Fatalf("CA without server authentication: %v", ca)
	}

	for name, in := range map[string]*pb.Instance{
		"no shards":               {},
		"two shards, cluster off": {Mode: pb.Instance_CLUSTER_DISABLED, ShardCount: 2},
	} {
		if _, err := c.CreateInstance(ctx, &pb.CreateInstanceRequest{Parent: parent, InstanceId: "bad", Instance: in}); httpCode(err) != 400 {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := c.CreateInstance(ctx, &pb.CreateInstanceRequest{Parent: parent, InstanceId: "cluster", Instance: &pb.Instance{ShardCount: 1}}); httpCode(err) != 409 {
		t.Fatalf("duplicate: %v", err)
	}
}
