package iam

import (
	"context"
	"slices"
	"testing"

	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

func TestProjectRoles(t *testing.T) {
	ctx := context.Background()
	e := startEmulator(t, t.TempDir())
	const perm = "secretmanager.versions.access"
	created, err := e.client.CreateRole(ctx, &adminpb.CreateRoleRequest{Parent: project, RoleId: "reader", Role: &adminpb.Role{
		Title: "Reader", Description: "Read secret values", IncludedPermissions: []string{perm}, Stage: adminpb.Role_GA,
	}})
	if err != nil {
		t.Fatal(err)
	}

	code, data := e.rest(t, "PATCH", "/v1/"+created.Name+"?updateMask=stage", `{"stage":"DISABLED"}`)
	if code != 200 {
		t.Fatalf("patch role: %d %s", code, data)
	}
	got, err := e.client.GetRole(ctx, &adminpb.GetRoleRequest{Name: created.Name})
	if err != nil || got.GetStage() != adminpb.Role_DISABLED || got.GetDescription() != created.Description ||
		!slices.Equal(got.GetIncludedPermissions(), []string{perm}) || e.svc.CustomRoleHas(created.Name, perm) {
		t.Fatalf("disabled role: %v %v", got, err)
	}
	_, err = e.client.UpdateRole(ctx, &adminpb.UpdateRoleRequest{
		Name: created.Name, Role: &adminpb.Role{Etag: created.Etag, Stage: adminpb.Role_GA},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"stage"}},
	})
	if status.Code(err) != codes.Aborted {
		t.Errorf("patch with stale etag: %v", err)
	}
	const resource = "//secretmanager.googleapis.com/" + project + "/secrets/test"
	roles, err := e.client.QueryGrantableRoles(ctx, &adminpb.QueryGrantableRolesRequest{FullResourceName: resource, View: adminpb.RoleView_FULL, PageSize: 1})
	if err != nil || len(roles.GetRoles()) != 1 || roles.GetRoles()[0].Name != created.Name || roles.GetNextPageToken() == "" {
		t.Fatalf("first grantable role page: %v %v", roles, err)
	}
	next, err := e.client.QueryGrantableRoles(ctx, &adminpb.QueryGrantableRolesRequest{FullResourceName: resource, PageSize: 1, PageToken: roles.GetNextPageToken()})
	if err != nil || len(next.GetRoles()) != 1 || next.GetRoles()[0].Name == created.Name {
		t.Fatalf("next grantable role page: %v %v", next, err)
	}
	permissions, err := e.client.QueryTestablePermissions(ctx, &adminpb.QueryTestablePermissionsRequest{FullResourceName: resource})
	if err != nil || !slices.ContainsFunc(permissions.GetPermissions(), func(p *adminpb.Permission) bool { return p.Name == perm }) {
		t.Fatalf("testable permissions: %v %v", permissions, err)
	}
	if _, err := e.client.DeleteRole(ctx, &adminpb.DeleteRoleRequest{Name: created.Name}); err != nil {
		t.Fatal(err)
	}
	list, err := e.client.ListRoles(ctx, &adminpb.ListRolesRequest{Parent: project})
	if err != nil || len(list.GetRoles()) != 0 {
		t.Errorf("default list after deletion: %v %v", list, err)
	}
	list, err = e.client.ListRoles(ctx, &adminpb.ListRolesRequest{Parent: project, ShowDeleted: true})
	if err != nil || len(list.GetRoles()) != 1 || !list.GetRoles()[0].GetDeleted() {
		t.Errorf("showDeleted list after deletion: %v %v", list, err)
	}
}
