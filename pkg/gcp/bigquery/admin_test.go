package bigquery

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	connectionsapi "cloud.google.com/go/bigquery/connection/apiv1"
	cp "cloud.google.com/go/bigquery/connection/apiv1/connectionpb"
	reservationsapi "cloud.google.com/go/bigquery/reservation/apiv1"
	rp "cloud.google.com/go/bigquery/reservation/apiv1/reservationpb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

func TestBigQueryAdminResources(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	open := func() (*Service, *httptest.Server) {
		t.Helper()
		s, err := Open(dir, Options{})
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(s)
		return s, server
	}
	s, server := open()
	t.Cleanup(func() { server.Close(); s.Close() })
	endpoint := func() []option.ClientOption {
		return []option.ClientOption{option.WithEndpoint(server.URL), option.WithoutAuthentication()}
	}
	const parent = "projects/admin-test/locations/us"
	reservations, err := reservationsapi.NewRESTClient(ctx, endpoint()...)
	if err != nil {
		t.Fatal(err)
	}
	defer reservations.Close()
	r, err := reservations.CreateReservation(ctx, &rp.CreateReservationRequest{Parent: parent, ReservationId: "reports", Reservation: &rp.Reservation{SlotCapacity: 50, Edition: rp.Edition_ENTERPRISE}})
	if err != nil {
		t.Fatal(err)
	}
	assignment, err := reservations.CreateAssignment(ctx, &rp.CreateAssignmentRequest{Parent: r.Name, Assignment: &rp.Assignment{Assignee: "projects/reader-test", JobType: rp.Assignment_QUERY}})
	if err != nil {
		t.Fatal(err)
	}
	var apiErr *googleapi.Error
	if err := reservations.DeleteReservation(ctx, &rp.DeleteReservationRequest{Name: r.Name}); !errors.As(err, &apiErr) || apiErr.Code != http.StatusBadRequest {
		t.Fatalf("deleting assigned reservation: %v", err)
	}
	assignments, err := reservations.SearchAllAssignments(ctx, &rp.SearchAllAssignmentsRequest{Parent: parent, Query: "assignee=projects/reader-test"}).Next()
	if err != nil || assignments.Name != assignment.Name {
		t.Fatalf("search assignment: %v, %v", assignments, err)
	}
	commit, err := reservations.CreateCapacityCommitment(ctx, &rp.CreateCapacityCommitmentRequest{Parent: parent, CapacityCommitment: &rp.CapacityCommitment{SlotCount: 100, Plan: rp.CapacityCommitment_ANNUAL, Edition: rp.Edition_ENTERPRISE}})
	if err != nil {
		t.Fatal(err)
	}
	split, err := reservations.SplitCapacityCommitment(ctx, &rp.SplitCapacityCommitmentRequest{Name: commit.Name, SlotCount: 50})
	if err != nil || split.GetFirst().GetSlotCount() != 50 || split.GetSecond().GetSlotCount() != 50 {
		t.Fatalf("split capacity commitment: %v, %v", split, err)
	}

	connections, err := connectionsapi.NewRESTClient(ctx, endpoint()...)
	if err != nil {
		t.Fatal(err)
	}
	defer connections.Close()
	connection, err := connections.CreateConnection(ctx, &cp.CreateConnectionRequest{Parent: parent, ConnectionId: "reports", Connection: &cp.Connection{
		Properties: &cp.Connection_CloudSql{CloudSql: &cp.CloudSqlProperties{InstanceId: "admin-test:us-central1:example", Database: "reports", Type: cp.CloudSqlProperties_POSTGRES,
			Credential: &cp.CloudSqlCredential{Username: "test", Password: "credential"}},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !connection.HasCredential || connection.GetCloudSql().GetCredential() != nil {
		t.Fatal("Cloud SQL credentials should be write-only")
	}
	server.Close()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, server = open()
	reopened, err := connectionsapi.NewRESTClient(ctx, endpoint()...)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got, err := reopened.GetConnection(ctx, &cp.GetConnectionRequest{Name: connection.Name})
	if err != nil || !got.GetHasCredential() || got.GetCloudSql().GetServiceAccountId() != connection.GetCloudSql().GetServiceAccountId() {
		t.Fatalf("connection after reopen: %v, %v", got, err)
	}
}
