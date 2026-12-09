package iampolicy

import (
	"encoding/base64"
	"testing"

	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/genproto/googleapis/type/expr"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

func binding(role string, members ...string) *iampb.Binding {
	return &iampb.Binding{Role: role, Members: members}
}

func TestMerge(t *testing.T) {
	empty := &iampb.Policy{Version: 1}
	empty.Etag = Etag(empty)
	if base64.StdEncoding.EncodeToString(empty.Etag) != "ACAB" {
		t.Errorf("empty etag %x", empty.Etag)
	}

	next, err := Merge(empty, &iampb.Policy{Etag: empty.Etag, Bindings: []*iampb.Binding{
		binding("roles/viewer", "user:a@example.com", "user:a@example.com"),
		binding("roles/editor"), // no members: dropped
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(next.Bindings) != 1 || len(next.Bindings[0].Members) != 1 || next.Version != 1 {
		t.Errorf("normalized: %v", next)
	}
	if string(next.Etag) == string(empty.Etag) {
		t.Error("etag didn't change")
	}

	// A stale etag loses.
	if _, err := Merge(next, &iampb.Policy{Etag: empty.Etag}, nil); status.Code(err) != codes.Aborted {
		t.Errorf("stale etag: %v", err)
	}
	// No etag: last write wins.
	if _, err := Merge(next, &iampb.Policy{}, nil); err != nil {
		t.Errorf("no etag: %v", err)
	}
	// The default mask leaves audit configs alone.
	withAudit := &iampb.Policy{AuditConfigs: []*iampb.AuditConfig{{Service: "allServices"}}}
	got, _ := Merge(next, withAudit, nil)
	if len(got.AuditConfigs) != 0 || len(got.Bindings) != 0 {
		t.Errorf("default mask: %v", got)
	}
	got, _ = Merge(next, withAudit, &fieldmaskpb.FieldMask{Paths: []string{"audit_configs"}})
	if len(got.AuditConfigs) != 1 || len(got.Bindings) != 1 {
		t.Errorf("audit_configs mask: %v", got)
	}
}

func TestValidate(t *testing.T) {
	cond := &expr.Expr{Title: "until 2030", Expression: `request.time < timestamp("2030-01-01T00:00:00Z")`}
	good := []*iampb.Policy{
		{Bindings: []*iampb.Binding{binding("roles/iam.workloadIdentityUser", "serviceAccount:my-project.svc.id.goog[gke-demo/demo]")}},
		{Bindings: []*iampb.Binding{binding("roles/storage.objectViewer", "allUsers", "serviceAccount:app@my-project.iam.gserviceaccount.com", "domain:example.com", "projectViewer:my-project")}},
		{Bindings: []*iampb.Binding{binding("projects/my-project/roles/custom_role", "group:team@example.com")}},
		{Version: 3, Bindings: []*iampb.Binding{{Role: "roles/viewer", Members: []string{"user:a@example.com"}, Condition: cond}}},
	}
	for _, p := range good {
		if err := Validate(p); err != nil {
			t.Errorf("%v: %v", p, err)
		}
	}
	bad := []*iampb.Policy{
		{Bindings: []*iampb.Binding{binding("roles/iam.workloadIdentityUser", "serviceAccount:my-project.svc.id.goog[missing-namespace]")}},
		{Bindings: []*iampb.Binding{binding("viewer", "user:a@example.com")}},
		{Bindings: []*iampb.Binding{binding("roles/viewer", "a@example.com")}},
		{Bindings: []*iampb.Binding{binding("roles/viewer", "user:")}},
		{Version: 1, Bindings: []*iampb.Binding{{Role: "roles/viewer", Members: []string{"user:a@example.com"}, Condition: cond}}},
	}
	for _, p := range bad {
		if err := Validate(p); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%v: want InvalidArgument, got %v", p, err)
		}
	}
}

func TestStore(t *testing.T) {
	db, err := gcplocal.OpenProjectDB(t.TempDir(), "my-project")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	def := &iampb.Policy{Version: 1, Bindings: []*iampb.Binding{binding("roles/storage.legacyBucketOwner", "projectOwner:my-project")}}
	p, err := Get(db, "b", def)
	if err != nil || len(p.Bindings) != 1 || len(p.Etag) == 0 {
		t.Fatalf("default: %v %v", p, err)
	}
	p.Bindings = append(p.Bindings, binding("roles/storage.objectViewer", "allUsers"))
	set, err := Set(db, "b", p, nil, def)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := Get(db, "b", def)
	if len(got.Bindings) != 2 || string(got.Etag) != string(set.Etag) {
		t.Errorf("after set: %v", got)
	}
	if _, err := Set(db, "b", p, nil, def); status.Code(err) != codes.Aborted {
		t.Errorf("reusing the old etag: %v", err)
	}
	Delete(db, "b")
	if got, _ := Get(db, "b", nil); len(got.Bindings) != 0 {
		t.Errorf("after delete: %v", got)
	}
}
