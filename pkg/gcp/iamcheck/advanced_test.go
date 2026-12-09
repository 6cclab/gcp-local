package iamcheck_test

import (
	"context"
	"net/url"
	"os"
	"slices"
	"testing"
	"time"

	iamadmin "cloud.google.com/go/iam/admin/apiv1"
	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	"cloud.google.com/go/iam/apiv1/iampb"
	iamv2 "cloud.google.com/go/iam/apiv2"
	deny "cloud.google.com/go/iam/apiv2/iampb"
	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/genproto/googleapis/type/expr"
	"google.golang.org/grpc/codes"

	"github.com/6cclab/stackyard/pkg/gcp/client"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/local"
)

func (s *stack) endpoints(t *testing.T) *client.Endpoints {
	t.Helper()
	t.Setenv("GCP_LOCAL_HOME", t.TempDir())
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")
	var services []local.RunningService
	for _, name := range []string{"iam", "secretmanager"} {
		services = append(services, local.RunningService{Name: name, URL: "http://" + s.addr[name]})
	}
	if err := gcplocal.WriteRunState(local.RunState{PID: os.Getpid(), Services: services}); err != nil {
		t.Fatal(err)
	}
	ep, err := client.SetEndpoints(devProject)
	if err != nil {
		t.Fatal(err)
	}
	return ep
}

func TestAdvancedIAM(t *testing.T) {
	ctx := context.Background()
	s := newStack(t)
	ep := s.endpoints(t)
	const admin = iamcheck.AdminToken
	const parent = "projects/" + devProject
	const permission = "secretmanager.versions.access"
	roles, err := iamadmin.NewIamClient(ctx, ep.GRPCAs("iam", admin)...)
	if err != nil {
		t.Fatal(err)
	}
	defer roles.Close()
	roleReq := &adminpb.CreateRoleRequest{Parent: parent, RoleId: "secretReader", Role: &adminpb.Role{
		Title: "Secret reader", Stage: adminpb.Role_GA, IncludedPermissions: []string{permission},
	}}
	role, err := roles.CreateRole(ctx, roleReq)
	if err != nil {
		t.Fatal(err)
	}
	mkClient := func(token string) *secretmanager.Client {
		t.Helper()
		c, err := secretmanager.NewClient(ctx, ep.GRPCAs("secretmanager", token)...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	sm, reader, operator := mkClient(admin), mkClient(allowed), mkClient(denied)
	for _, id := range []string{"prod-db", "dev-db"} {
		_, err := sm.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{
			Parent: parent, SecretId: id,
			Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{
				Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}},
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sm.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{
			Parent: parent + "/secrets/" + id, Payload: &secretmanagerpb.SecretPayload{Data: []byte(id)},
		}); err != nil {
			t.Fatal(err)
		}
	}
	prod, dev := parent+"/secrets/prod-db", parent+"/secrets/dev-db"
	member := []string{"user:allowed@example.com", "user:denied@example.com"}
	prodOnly := "resource.name.startsWith('projects/" + gcplocal.ProjectNumber(devProject) + "/secrets/prod-')"
	before := s.now.Add(time.Hour).Format(time.RFC3339)
	set := func(resource string, version int32, expression string) error {
		t.Helper()
		binding := &iampb.Binding{Role: role.Name, Members: member, Condition: &expr.Expr{Title: "when", Expression: expression}}
		_, err := sm.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: resource, Policy: &iampb.Policy{Version: version, Bindings: []*iampb.Binding{binding}}})
		return err
	}
	wantCode(t, set(prod, 1, prodOnly), codes.InvalidArgument, "Policy version 1")
	wantCode(t, set(prod, 3, "resource.invalid == 'x'"), codes.InvalidArgument, "Invalid condition expression")
	wantCode(t, set(prod, 3, "resource.name"), codes.InvalidArgument, "must return a boolean")
	for _, secret := range []string{prod, dev} {
		if err := set(secret, 3, prodOnly+" && request.time < timestamp('"+before+"')"); err != nil {
			t.Fatal(err)
		}
	}
	access := func(c *secretmanager.Client, secret string) error {
		_, err := c.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: secret + "/versions/latest"})
		return err
	}
	holds := func(c *secretmanager.Client, allowed bool) {
		t.Helper()
		res, err := c.TestIamPermissions(ctx, &iampb.TestIamPermissionsRequest{Resource: prod, Permissions: []string{permission, "secretmanager.secrets.delete"}})
		if err != nil || (allowed && !slices.Equal(res.GetPermissions(), []string{permission})) || (!allowed && len(res.GetPermissions()) != 0) {
			t.Fatalf("TestIamPermissions = %v, %v, allowed = %t", res.GetPermissions(), err, allowed)
		}
	}
	if err := access(reader, prod); err != nil {
		t.Fatal(err)
	}
	holds(reader, true)
	wantCode(t, access(reader, dev), codes.PermissionDenied, permission)

	denies, err := iamv2.NewPoliciesRESTClient(ctx, ep.RESTAs("iam", admin)...)
	if err != nil {
		t.Fatal(err)
	}
	defer denies.Close()
	attachment := "policies/" + url.PathEscape("cloudresourcemanager.googleapis.com/"+parent) + "/denypolicies"
	policy := &deny.Policy{Rules: []*deny.PolicyRule{{Kind: &deny.PolicyRule_DenyRule{DenyRule: &deny.DenyRule{
		DeniedPrincipals:     []string{"principalSet://goog/public:all"},
		ExceptionPrincipals:  []string{"principal://goog/subject/denied@example.com"},
		DeniedPermissions:    []string{"secretmanager.googleapis.com/versions.*"},
		ExceptionPermissions: []string{"secretmanager.googleapis.com/versions.get"},
		DenialCondition:      &expr.Expr{Expression: "!resource.matchTag('shop-dev/env', 'test')"},
	}}}}}
	create, err := denies.CreatePolicy(ctx, &deny.CreatePolicyRequest{Parent: attachment, PolicyId: "block-access", Policy: policy})
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := create.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantCode(t, access(reader, prod), codes.PermissionDenied, permission)
	holds(reader, false)
	if err := access(operator, prod); err != nil {
		t.Fatal(err)
	}
	holds(operator, true)

	// Updating the rule to a nonmatching tag condition lifts the deny.
	persisted.Rules[0].GetDenyRule().DenialCondition.Expression = "resource.matchTagId('tagKeys/1', 'tagValues/2')"
	update, err := denies.UpdatePolicy(ctx, &deny.UpdatePolicyRequest{Policy: persisted})
	if err != nil {
		t.Fatal(err)
	}
	persisted, err = update.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := access(reader, prod); err != nil {
		t.Fatal(err)
	}
	deletion, err := denies.DeletePolicy(ctx, &deny.DeletePolicyRequest{Name: persisted.Name, Etag: persisted.Etag})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deletion.Wait(ctx); err != nil {
		t.Fatal(err)
	}

	if _, err := roles.DeleteRole(ctx, &adminpb.DeleteRoleRequest{Name: role.Name}); err != nil {
		t.Fatal(err)
	}
	wantCode(t, access(reader, prod), codes.PermissionDenied, permission)
	if _, err := roles.UndeleteRole(ctx, &adminpb.UndeleteRoleRequest{Name: role.Name}); err != nil {
		t.Fatal(err)
	}
	if err := access(reader, prod); err != nil {
		t.Fatal(err)
	}
	s.now = s.now.Add(time.Hour)
	wantCode(t, access(reader, prod), codes.PermissionDenied, permission)
	holds(reader, false)

	if _, err := roles.DeleteRole(ctx, &adminpb.DeleteRoleRequest{Name: role.Name}); err != nil {
		t.Fatal(err)
	}
	s.now = s.now.Add(7 * 24 * time.Hour)
	_, err = roles.UndeleteRole(ctx, &adminpb.UndeleteRoleRequest{Name: role.Name})
	wantCode(t, err, codes.NotFound, "not found")
	// The ID can be reused after the seven-day retention period.
	roleReq.Role = &adminpb.Role{Title: "Another role", IncludedPermissions: []string{permission}}
	if _, err := roles.CreateRole(ctx, roleReq); err != nil {
		t.Fatal(err)
	}
}
