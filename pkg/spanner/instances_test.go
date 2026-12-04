package spanner

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

var testNow = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

// UpdateInstance, which the emulator doesn't have, changes what's recorded;
// reads show it, and so does the emulator's replacement after a restart.
func TestUpdateInstance(t *testing.T) {
	dir := t.TempDir()
	h := open(t, dir, nil)
	h.createInstanceAndDB()
	const inst = "/v1/projects/my-project/instances/main"

	code, body := h.do("PATCH", inst, `{"instance":{"displayName":"Renamed","labels":{"team":"payments"},"nodeCount":3},"fieldMask":"displayName,labels,nodeCount"}`)
	var op struct {
		Name     string
		Done     bool
		Response struct {
			DisplayName     string
			NodeCount       int
			ProcessingUnits int
			UpdateTime      string
		}
	}
	json.Unmarshal([]byte(body), &op)
	if code != 200 || !op.Done || !strings.HasPrefix(op.Name, "projects/my-project/instances/main/operations/") ||
		op.Response.DisplayName != "Renamed" || op.Response.NodeCount != 3 || op.Response.ProcessingUnits != 3000 || op.Response.UpdateTime != "2026-12-03T12:00:00Z" {
		t.Fatalf("update: %d %s", code, body)
	}
	// The operation can be read back, over REST and gRPC.
	if code, got := h.do("GET", "/v1/"+op.Name, ""); code != 200 || !strings.Contains(got, `"done":true`) {
		t.Errorf("GET operation: %d %s", code, got)
	}
	ops := longrunningpb.NewOperationsClient(h.conn)
	gop, err := ops.GetOperation(context.Background(), &longrunningpb.GetOperationRequest{Name: op.Name})
	if err != nil || !gop.Done {
		t.Errorf("gRPC GetOperation: %v %v", gop, err)
	}
	// An operation the emulator made is still the emulator's (the fake has
	// none: its answer is its own).
	if _, err := ops.GetOperation(context.Background(), &longrunningpb.GetOperationRequest{Name: "projects/my-project/instances/main/databases/shop/operations/x"}); status.Code(err) != codes.Unimplemented {
		t.Errorf("an emulator operation: %v", err)
	}

	admin := instancepb.NewInstanceAdminClient(h.conn)
	got, err := admin.GetInstance(context.Background(), &instancepb.GetInstanceRequest{Name: "projects/my-project/instances/main"})
	if err != nil || got.DisplayName != "Renamed" || got.Labels["team"] != "payments" || got.Config != "projects/my-project/instanceConfigs/regional-europe-west1" {
		t.Errorf("GetInstance: %v %v", got, err)
	}
	list, err := admin.ListInstances(context.Background(), &instancepb.ListInstancesRequest{Parent: "projects/my-project"})
	if err != nil || len(list.Instances) != 1 || list.Instances[0].NodeCount != 3 {
		t.Errorf("ListInstances: %v %v", list, err)
	}

	// Through gRPC, in processing units.
	if _, err := admin.UpdateInstance(ctxFor("projects/my-project/instances/main"), &instancepb.UpdateInstanceRequest{
		Instance:  &instancepb.Instance{Name: "projects/my-project/instances/main", ProcessingUnits: 500},
		FieldMask: &fieldmaskpb.FieldMask{Paths: []string{"processing_units"}},
	}); err != nil {
		t.Fatal(err)
	}
	if code, body := h.do("GET", inst, ""); code != 200 || !strings.Contains(body, `"processingUnits":500`) || strings.Contains(body, "nodeCount") || !strings.Contains(body, "Renamed") {
		t.Errorf("after the gRPC update: %d %s", code, body)
	}

	// A later admin write doesn't undo it.
	if _, err := databasepb.NewDatabaseAdminClient(h.conn).CreateDatabase(ctxFor("projects/my-project/instances/main"), &databasepb.CreateDatabaseRequest{
		Parent: "projects/my-project/instances/main", CreateStatement: "CREATE DATABASE `other`"}); err != nil {
		t.Fatal(err)
	}
	if sums, _ := h.svc.Summaries("my-project"); len(sums) != 1 || sums[0].Capacity != "500 processing units" || len(sums[0].Databases) != 2 {
		t.Errorf("recorded after a later write: %+v", sums)
	}

	// After a restart, the new emulator gets the updated instance, with the
	// one of nodes and processing units that is set.
	h.close()
	h2 := open(t, dir, nil)
	h2.do("GET", inst, "")
	h2.fake.mu.Lock()
	defer h2.fake.mu.Unlock()
	if got := h2.fake.instances["projects/my-project/instances/main"]; got == nil || got.DisplayName != "Renamed" || got.Labels["team"] != "payments" || got.ProcessingUnits != 500 {
		t.Errorf("restored: %v", got)
	}
}

func TestUpdateInstanceErrors(t *testing.T) {
	h := open(t, t.TempDir(), nil)
	h.createInstanceAndDB()
	const inst = "/v1/projects/my-project/instances/main"
	for _, c := range []struct {
		name, path, body string
		code             int
		msg              string
	}{
		{"no mask", inst, `{"instance":{"displayName":"x"}}`, 400, "field_mask"},
		{"config", inst, `{"instance":{"config":"other"},"fieldMask":"config"}`, 400, "config can't be updated"},
		{"unknown field", inst, `{"instance":{"displayName":"x"},"fieldMask":"colour"}`, 400, "unknown field"},
		{"missing instance", "/v1/projects/my-project/instances/none", `{"instance":{"displayName":"x"},"fieldMask":"displayName"}`, 404, "Instance not found"},
	} {
		if code, body := h.do("PATCH", c.path, c.body); code != c.code || !strings.Contains(body, c.msg) {
			t.Errorf("%s: %d %s", c.name, code, body)
		}
	}
	if code, body := h.do("GET", "/v1/projects/my-project/instances/none", ""); code != 404 {
		t.Errorf("missing instance: %d %s", code, body)
	}
	if code, body := h.do("GET", "/v1/projects/my-project/instances?filter=name:x", ""); code != 501 || !strings.Contains(body, "doesn't apply a filter") {
		t.Errorf("filter: %d %s", code, body)
	}
	// Nothing changed.
	if _, body := h.do("GET", inst, ""); !strings.Contains(body, `"displayName":"Main"`) {
		t.Errorf("instance: %s", body)
	}
}
