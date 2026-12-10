package datastream

import (
	"errors"
	"testing"
	"time"

	api "cloud.google.com/go/datastream/apiv1"
	pb "cloud.google.com/go/datastream/apiv1/datastreampb"
	"github.com/googleapis/gax-go/v2/apierror"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/gcp/rest/resttest"
)

func noError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func httpCode(err error) int {
	var apiErr *apierror.APIError
	if errors.As(err, &apiErr) {
		return apiErr.HTTPCode()
	}
	return 0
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

// A Cloud SQL to BigQuery CDC chain: a private connection, a MySQL source
// and a BigQuery destination, and a stream.
func TestReplicationChain(t *testing.T) {
	c := newClient(t)
	ctx := t.Context()
	const parent = "projects/test-project/locations/us-central1"

	pcOp, err := c.CreatePrivateConnection(ctx, &pb.CreatePrivateConnectionRequest{Parent: parent, PrivateConnectionId: "orders-pc", PrivateConnection: &pb.PrivateConnection{
		DisplayName: "orders", VpcPeeringConfig: &pb.VpcPeeringConfig{Vpc: "projects/test-project/global/networks/vpc", Subnet: "10.100.9.0/29"},
	}})
	noError(t, err)
	pc, err := pcOp.Wait(ctx)
	noError(t, err)
	if pc.Name != parent+"/privateConnections/orders-pc" || pc.State != pb.PrivateConnection_CREATED {
		t.Fatalf("private connection: %v", pc)
	}

	srcOp, err := c.CreateConnectionProfile(ctx, &pb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: "orders-source", ConnectionProfile: &pb.ConnectionProfile{
		Profile:      &pb.ConnectionProfile_MysqlProfile{MysqlProfile: &pb.MysqlProfile{Hostname: "10.0.0.5", Port: 3306, Username: "datastream", Password: "secret"}},
		Connectivity: &pb.ConnectionProfile_PrivateConnectivity{PrivateConnectivity: &pb.PrivateConnectivity{PrivateConnection: pc.Name}},
	}})
	noError(t, err)
	src, err := srcOp.Wait(ctx)
	noError(t, err)
	if src.GetMysqlProfile().GetHostname() != "10.0.0.5" || src.GetMysqlProfile().GetPassword() != "" {
		t.Fatalf("source profile (the password must not come back): %v", src)
	}
	dstOp, err := c.CreateConnectionProfile(ctx, &pb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: "bq", ConnectionProfile: &pb.ConnectionProfile{
		Profile: &pb.ConnectionProfile_BigqueryProfile{BigqueryProfile: &pb.BigQueryProfile{}},
	}})
	noError(t, err)
	dst, err := dstOp.Wait(ctx)
	noError(t, err)

	_, err = c.CreateConnectionProfile(ctx, &pb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: "dangling", ConnectionProfile: &pb.ConnectionProfile{
		Profile:      &pb.ConnectionProfile_MysqlProfile{MysqlProfile: &pb.MysqlProfile{Hostname: "h"}},
		Connectivity: &pb.ConnectionProfile_PrivateConnectivity{PrivateConnectivity: &pb.PrivateConnectivity{PrivateConnection: parent + "/privateConnections/missing"}},
	}})
	if httpCode(err) != 404 {
		t.Fatalf("profile on a missing private connection: %v", err)
	}

	stOp, err := c.CreateStream(ctx, &pb.CreateStreamRequest{Parent: parent, StreamId: "orders-sync", Stream: &pb.Stream{
		DisplayName:       "orders",
		SourceConfig:      &pb.SourceConfig{SourceConnectionProfile: src.Name, SourceStreamConfig: &pb.SourceConfig_MysqlSourceConfig{MysqlSourceConfig: &pb.MysqlSourceConfig{}}},
		DestinationConfig: &pb.DestinationConfig{DestinationConnectionProfile: dst.Name, DestinationStreamConfig: &pb.DestinationConfig_BigqueryDestinationConfig{BigqueryDestinationConfig: &pb.BigQueryDestinationConfig{}}},
		BackfillStrategy:  &pb.Stream_BackfillNone{BackfillNone: &pb.Stream_BackfillNoneStrategy{}},
	}})
	noError(t, err)
	st, err := stOp.Wait(ctx)
	noError(t, err)
	if st.State != pb.Stream_NOT_STARTED {
		t.Fatalf("stream: %v", st)
	}
	if _, err := c.CreateStream(ctx, &pb.CreateStreamRequest{Parent: parent, StreamId: "paused", Stream: &pb.Stream{
		State: pb.Stream_PAUSED, SourceConfig: st.SourceConfig, DestinationConfig: st.DestinationConfig,
	}}); httpCode(err) != 400 {
		t.Fatalf("stream created PAUSED: %v", err)
	}

	setState := func(state pb.Stream_State) (*pb.Stream, error) {
		op, err := c.UpdateStream(ctx, &pb.UpdateStreamRequest{Stream: &pb.Stream{Name: st.Name, State: state}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"state"}}})
		if err != nil {
			return nil, err
		}
		return op.Wait(ctx)
	}
	running, err := setState(pb.Stream_RUNNING)
	noError(t, err)
	if running.State != pb.Stream_RUNNING {
		t.Fatalf("started: %v", running)
	}
	paused, err := setState(pb.Stream_PAUSED)
	noError(t, err)
	if paused.State != pb.Stream_PAUSED {
		t.Fatalf("paused: %v", paused)
	}
	if _, err := setState(pb.Stream_NOT_STARTED); httpCode(err) != 400 {
		t.Fatalf("back to NOT_STARTED: %v", err)
	}

	// A profile a stream uses can't be deleted; once the stream is gone it can.
	if _, err := c.DeleteConnectionProfile(ctx, &pb.DeleteConnectionProfileRequest{Name: src.Name}); httpCode(err) != 400 {
		t.Fatalf("delete of a profile in use: %v", err)
	}
	del, err := c.DeleteStream(ctx, &pb.DeleteStreamRequest{Name: st.Name})
	noError(t, err)
	noError(t, del.Wait(ctx))
	delProfile, err := c.DeleteConnectionProfile(ctx, &pb.DeleteConnectionProfileRequest{Name: src.Name})
	noError(t, err)
	noError(t, delProfile.Wait(ctx))
	if _, err := c.GetConnectionProfile(ctx, &pb.GetConnectionProfileRequest{Name: src.Name}); httpCode(err) != 404 {
		t.Fatalf("get after delete: %v", err)
	}
	list, err := c.ListConnectionProfiles(ctx, &pb.ListConnectionProfilesRequest{Parent: parent}).Next()
	noError(t, err)
	if list.Name != dst.Name {
		t.Fatalf("list: %v", list)
	}
}
