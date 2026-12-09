package gateway

// The resource hierarchy against Google's own API clients (Resource Manager
// v1 and v3, Cloud Identity v1), served by the gateway as `stackyard gcp start`
// serves it.

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	identity "google.golang.org/api/cloudidentity/v1"
	crmv1 "google.golang.org/api/cloudresourcemanager/v1"
	crmv2 "google.golang.org/api/cloudresourcemanager/v2"
	crm "google.golang.org/api/cloudresourcemanager/v3"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/hierarchy"
)

const testOrg = "123456789012"

type hierarchyStack struct {
	url string
	gw  *Gateway
}

func newHierarchyStack(t *testing.T) *hierarchyStack {
	t.Helper()
	dir := t.TempDir()
	now := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	store := hierarchy.Open(hierarchy.Options{StateDir: dir, Organization: gcplocal.OrganizationConfig{ID: testOrg, DisplayName: "example.com"},
		Now: func() time.Time { now = now.Add(time.Second); return now }})
	t.Cleanup(func() { store.Close() })
	gw := New(dir)
	t.Cleanup(func() { gw.Close() })
	gw.SetHierarchy(store)
	srv := httptest.NewServer(gw)
	t.Cleanup(srv.Close)
	return &hierarchyStack{url: srv.URL, gw: gw}
}

func (s *hierarchyStack) crm(t *testing.T, prefix string) *crm.Service {
	t.Helper()
	svc, err := crm.NewService(context.Background(), option.WithEndpoint(s.url+prefix), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

// folderOf returns the folder an operation's response holds.
func folderOf(t *testing.T, op *crm.Operation, err error) *crm.Folder {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if !op.Done {
		t.Fatalf("operation isn't done: %+v", op)
	}
	var f crm.Folder
	if err := json.Unmarshal(op.Response, &f); err != nil {
		t.Fatal(err)
	}
	return &f
}

func wantStatus(t *testing.T, err error, code int) {
	t.Helper()
	if e, ok := err.(*googleapi.Error); !ok || e.Code != code {
		t.Fatalf("got %v, want HTTP %d", err, code)
	}
}

func TestOrganizationAndFoldersWithResourceManagerV3(t *testing.T) {
	s := newHierarchyStack(t)
	svc := s.crm(t, "/resource_manager/")
	org := "organizations/" + testOrg

	got, err := svc.Organizations.Get(org).Do()
	if err != nil || got.DisplayName != "example.com" || got.DirectoryCustomerId == "" || got.State != "ACTIVE" {
		t.Fatalf("organization: %+v, %v", got, err)
	}
	found, err := svc.Organizations.Search().Query("domain:example.com").Do()
	if err != nil || len(found.Organizations) != 1 || found.Organizations[0].Name != org {
		t.Fatalf("search: %+v, %v", found, err)
	}
	if none, _ := svc.Organizations.Search().Query("domain:other.com").Do(); len(none.Organizations) != 0 {
		t.Errorf("search for another domain: %+v", none)
	}
	_, err = svc.Organizations.Get("organizations/1").Do()
	wantStatus(t, err, 403)

	op, err := svc.Folders.Create(&crm.Folder{Parent: org, DisplayName: "Engineering"}).Do()
	eng := folderOf(t, op, err)
	if eng.Parent != org || eng.State != "ACTIVE" || eng.Etag == "" || eng.CreateTime == "" {
		t.Fatalf("created: %+v", eng)
	}
	op, err = svc.Folders.Create(&crm.Folder{Parent: eng.Name, DisplayName: "Production"}).Do()
	prod := folderOf(t, op, err)
	// The operation can be read back by name.
	polled, err := svc.Operations.Get(op.Name).Do()
	if err != nil || !polled.Done {
		t.Fatalf("operation: %+v, %v", polled, err)
	}
	_, err = svc.Folders.Create(&crm.Folder{Parent: org, DisplayName: "engineering"}).Do()
	wantStatus(t, err, 409)

	list, err := svc.Folders.List().Parent(eng.Name).Do()
	if err != nil || len(list.Folders) != 1 || list.Folders[0].Name != prod.Name {
		t.Fatalf("list: %+v, %v", list, err)
	}
	search, err := svc.Folders.Search().Query("displayName:prod").Do()
	if err != nil || len(search.Folders) != 1 || search.Folders[0].Name != prod.Name {
		t.Fatalf("search: %+v, %v", search, err)
	}

	op, err = svc.Folders.Patch(prod.Name, &crm.Folder{DisplayName: "Prod"}).UpdateMask("displayName").Do()
	if renamed := folderOf(t, op, err); renamed.DisplayName != "Prod" {
		t.Fatalf("patch: %+v", renamed)
	}
	op, err = svc.Folders.Move(prod.Name, &crm.MoveFolderRequest{DestinationParent: org}).Do()
	if moved := folderOf(t, op, err); moved.Parent != org {
		t.Fatalf("move: %+v", moved)
	}

	_, err = svc.Folders.Delete(eng.Name).Do()
	if err != nil {
		t.Fatalf("delete an emptied folder: %v", err)
	}
	got2, err := svc.Folders.Get(eng.Name).Do()
	if err != nil || got2.State != "DELETE_REQUESTED" || got2.DeleteTime == "" {
		t.Fatalf("after delete: %+v, %v", got2, err)
	}
	op, err = svc.Folders.Undelete(eng.Name, &crm.UndeleteFolderRequest{}).Do()
	if back := folderOf(t, op, err); back.State != "ACTIVE" {
		t.Fatalf("undelete: %+v", back)
	}
	op, err = svc.Folders.Create(&crm.Folder{Parent: eng.Name, DisplayName: "Child"}).Do()
	folderOf(t, op, err)
	_, err = svc.Folders.Delete(eng.Name).Do()
	wantStatus(t, err, 400)

	// IAM policies of a folder and the organization.
	for _, resource := range []string{eng.Name, org} {
		policy, err := svc.Folders.GetIamPolicy(resource, &crm.GetIamPolicyRequest{}).Do()
		if resource == org {
			policy, err = svc.Organizations.GetIamPolicy(resource, &crm.GetIamPolicyRequest{}).Do()
		}
		if err != nil || len(policy.Bindings) != 0 {
			t.Fatalf("policy of %s: %+v, %v", resource, policy, err)
		}
		in := &crm.SetIamPolicyRequest{Policy: &crm.Policy{Bindings: []*crm.Binding{{Role: "roles/viewer", Members: []string{"user:ana@example.com"}}}}}
		if resource == org {
			_, err = svc.Organizations.SetIamPolicy(resource, in).Do()
		} else {
			_, err = svc.Folders.SetIamPolicy(resource, in).Do()
		}
		if err != nil {
			t.Fatalf("set policy of %s: %v", resource, err)
		}
	}
	policy, err := svc.Folders.GetIamPolicy(eng.Name, &crm.GetIamPolicyRequest{}).Do()
	if err != nil || len(policy.Bindings) != 1 || policy.Bindings[0].Members[0] != "user:ana@example.com" {
		t.Fatalf("policy after set: %+v, %v", policy, err)
	}
	held, err := svc.Folders.TestIamPermissions(eng.Name, &crm.TestIamPermissionsRequest{Permissions: []string{"resourcemanager.folders.get"}}).Do()
	if err != nil || len(held.Permissions) != 1 {
		t.Fatalf("testIamPermissions: %+v, %v", held, err)
	}

	// Google's clients call the API without a prefix.
	bare := s.crm(t, "/")
	if got, err := bare.Folders.Get(eng.Name).Do(); err != nil || got.DisplayName != "Engineering" {
		t.Fatalf("without a prefix: %+v, %v", got, err)
	}
}

func TestProjectsInTheHierarchy(t *testing.T) {
	s := newHierarchyStack(t)
	svc := s.crm(t, "/resource_manager/")
	v1, err := crmv1.NewService(context.Background(), option.WithEndpoint(s.url+"/resource_manager/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	org := "organizations/" + testOrg
	op, err := svc.Folders.Create(&crm.Folder{Parent: org, DisplayName: "Engineering"}).Do()
	eng := folderOf(t, op, err)
	op, err = svc.Folders.Create(&crm.Folder{Parent: org, DisplayName: "Sales"}).Do()
	sales := folderOf(t, op, err)
	engID := eng.Name[len("folders/"):]

	// v1 create with a folder parent, as Terraform's google_project does.
	created, err := v1.Projects.Create(&crmv1.Project{ProjectId: "shop-dev", Name: "Shop dev",
		Parent: &crmv1.ResourceId{Type: "folder", Id: engID}}).Do()
	if err != nil || !created.Done {
		t.Fatalf("create: %+v, %v", created, err)
	}
	got, err := v1.Projects.Get("shop-dev").Do()
	if err != nil || got.Parent == nil || got.Parent.Type != "folder" || got.Parent.Id != engID {
		t.Fatalf("v1 project: %+v, %v", got, err)
	}
	// v3 create with a string parent.
	op, err = svc.Projects.Create(&crm.Project{ProjectId: "shop-prod", DisplayName: "Shop prod", Parent: sales.Name}).Do()
	if err != nil || !op.Done {
		t.Fatalf("v3 create: %+v, %v", op, err)
	}
	v3, err := svc.Projects.Get("projects/shop-prod").Do()
	if err != nil || v3.Parent != sales.Name || v3.DisplayName != "Shop prod" {
		t.Fatalf("v3 project: %+v, %v", v3, err)
	}
	if _, err := v1.Projects.Create(&crmv1.Project{ProjectId: "lost-project", Name: "Lost", Parent: &crmv1.ResourceId{Type: "folder", Id: "404"}}).Do(); err == nil {
		t.Error("a project was created under a folder that doesn't exist")
	}
	if _, err := v1.Projects.Create(&crmv1.Project{ProjectId: "odd-project", Name: "Odd", Parent: &crmv1.ResourceId{Type: "billing", Id: "1"}}).Do(); err == nil {
		t.Error("a project was created under a parent that isn't a folder or organization")
	}

	// Search and list by parent.
	found, err := svc.Projects.Search().Query("parent:" + eng.Name).Do()
	if err != nil || len(found.Projects) != 1 || found.Projects[0].ProjectId != "shop-dev" {
		t.Fatalf("search: %+v, %v", found, err)
	}
	listed, err := svc.Projects.List().Parent(sales.Name).Do()
	if err != nil || len(listed.Projects) != 1 || listed.Projects[0].ProjectId != "shop-prod" {
		t.Fatalf("list: %+v, %v", listed, err)
	}
	old, err := v1.Projects.List().Filter("parent.type:folder parent.id:" + engID).Do()
	if err != nil || len(old.Projects) != 1 || old.Projects[0].ProjectId != "shop-dev" {
		t.Fatalf("v1 list: %+v, %v", old, err)
	}

	// A folder with a project in it can't be deleted; moving the project out lets it go.
	if _, err := svc.Folders.Delete(eng.Name).Do(); err == nil {
		t.Error("deleted a folder with a project in it")
	}
	moved, err := svc.Projects.Move("projects/shop-dev", &crm.MoveProjectRequest{DestinationParent: sales.Name}).Do()
	if err != nil || !moved.Done {
		t.Fatalf("move: %+v, %v", moved, err)
	}
	if got, _ := svc.Projects.Get("projects/shop-dev").Do(); got.Parent != sales.Name {
		t.Errorf("parent after move: %q", got.Parent)
	}
	if _, err := svc.Folders.Delete(eng.Name).Do(); err != nil {
		t.Fatalf("delete the emptied folder: %v", err)
	}

	// getAncestry lists the project, then each folder and the organization.
	nested, err := svc.Folders.Create(&crm.Folder{Parent: sales.Name, DisplayName: "EMEA"}).Do()
	emea := folderOf(t, nested, err)
	if _, err := svc.Projects.Move("projects/shop-prod", &crm.MoveProjectRequest{DestinationParent: emea.Name}).Do(); err != nil {
		t.Fatal(err)
	}
	ancestry, err := v1.Projects.GetAncestry("shop-prod", &crmv1.GetAncestryRequest{}).Do()
	if err != nil {
		t.Fatal(err)
	}
	var chain []string
	for _, a := range ancestry.Ancestor {
		chain = append(chain, a.ResourceId.Type+"/"+a.ResourceId.Id)
	}
	want := []string{"project/shop-prod", "folder/" + emea.Name[len("folders/"):], "folder/" + sales.Name[len("folders/"):], "organization/" + testOrg}
	if !slices.Equal(chain, want) {
		t.Errorf("ancestry %v, want %v", chain, want)
	}

	// An update that leaves out the parent keeps it; one that names another is refused.
	if _, err := v1.Projects.Update("shop-prod", &crmv1.Project{ProjectId: "shop-prod", Name: "Shop (prod)"}).Do(); err != nil {
		t.Fatal(err)
	}
	if got, _ := svc.Projects.Get("projects/shop-prod").Do(); got.Parent != emea.Name || got.DisplayName != "Shop (prod)" {
		t.Errorf("after update: %+v", got)
	}
	if _, err := v1.Projects.Update("shop-prod", &crmv1.Project{ProjectId: "shop-prod", Name: "Shop (prod)",
		Parent: &crmv1.ResourceId{Type: "folder", Id: engID}}).Do(); err == nil {
		t.Error("an update changed the parent")
	}
}

func TestCloudIdentityGroupsWithTheGoClient(t *testing.T) {
	s := newHierarchyStack(t)
	ctx := context.Background()
	svc, err := identity.NewService(ctx, option.WithEndpoint(s.url+"/cloud_identity/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	const parent = "customers/C0abc123"
	label := map[string]string{"cloudidentity.googleapis.com/groups.discussion_forum": ""}
	group := func(email, name string) *identity.Group {
		t.Helper()
		op, err := svc.Groups.Create(&identity.Group{Parent: parent, GroupKey: &identity.EntityKey{Id: email}, DisplayName: name, Labels: label}).
			InitialGroupConfig("EMPTY").Do()
		if err != nil || !op.Done {
			t.Fatalf("create %s: %+v, %v", email, op, err)
		}
		var g identity.Group
		if err := json.Unmarshal(op.Response, &g); err != nil {
			t.Fatal(err)
		}
		return &g
	}
	eng, all := group("eng@example.com", "Engineering"), group("all@example.com", "Everyone")
	if eng.Name == "" || eng.GroupKey.Id != "eng@example.com" || eng.Parent != parent {
		t.Fatalf("group: %+v", eng)
	}
	if _, err := svc.Groups.Create(&identity.Group{Parent: parent, GroupKey: &identity.EntityKey{Id: "eng@example.com"}, Labels: label}).Do(); err == nil {
		t.Error("created a group twice")
	}
	got, err := svc.Groups.Get(eng.Name).Do()
	if err != nil || got.DisplayName != "Engineering" {
		t.Fatalf("get: %+v, %v", got, err)
	}
	looked, err := svc.Groups.Lookup().GroupKeyId("ENG@example.com").Do()
	if err != nil || looked.Name != eng.Name {
		t.Fatalf("lookup: %+v, %v", looked, err)
	}
	listed, err := svc.Groups.List().Parent(parent).Do()
	if err != nil || len(listed.Groups) != 2 {
		t.Fatalf("list: %+v, %v", listed, err)
	}
	if _, err := svc.Groups.Patch(eng.Name, &identity.Group{DisplayName: "Eng"}).UpdateMask("displayName").Do(); err != nil {
		t.Fatal(err)
	}
	if got, _ := svc.Groups.Get(eng.Name).Do(); got.DisplayName != "Eng" {
		t.Errorf("after patch: %+v", got)
	}

	member := func(group *identity.Group, email string) *identity.Membership {
		t.Helper()
		op, err := svc.Groups.Memberships.Create(group.Name, &identity.Membership{
			PreferredMemberKey: &identity.EntityKey{Id: email}, Roles: []*identity.MembershipRole{{Name: "MEMBER"}}}).Do()
		if err != nil || !op.Done {
			t.Fatalf("add %s: %+v, %v", email, op, err)
		}
		var m identity.Membership
		if err := json.Unmarshal(op.Response, &m); err != nil {
			t.Fatal(err)
		}
		return &m
	}
	ana := member(eng, "ana@example.com")
	nested := member(all, "eng@example.com")
	if ana.Type != "USER" || nested.Type != "GROUP" || ana.PreferredMemberKey.Id != "ana@example.com" {
		t.Fatalf("memberships: %+v, %+v", ana, nested)
	}
	members, err := svc.Groups.Memberships.List(eng.Name).Do()
	if err != nil || len(members.Memberships) != 1 {
		t.Fatalf("members: %+v, %v", members, err)
	}
	if got, err := svc.Groups.Memberships.Get(ana.Name).Do(); err != nil || got.Name != ana.Name {
		t.Fatalf("get membership: %+v, %v", got, err)
	}
	if found, err := svc.Groups.Memberships.Lookup(eng.Name).MemberKeyId("ana@example.com").Do(); err != nil || found.Name != ana.Name {
		t.Fatalf("lookup membership: %+v, %v", found, err)
	}
	if _, err := svc.Groups.Memberships.Delete(ana.Name).Do(); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Groups.Memberships.Get(ana.Name).Do(); err == nil {
		t.Error("a deleted membership is still there")
	}
	if _, err := svc.Groups.Delete(eng.Name).Do(); err != nil {
		t.Fatal(err)
	}
	_, err = svc.Groups.Get(eng.Name).Do()
	wantStatus(t, err, 404)
	if left, _ := svc.Groups.Memberships.List(all.Name).Do(); len(left.Memberships) != 0 {
		t.Errorf("a deleted group is still a member: %+v", left.Memberships)
	}
}

func TestFoldersWithResourceManagerV2(t *testing.T) {
	s := newHierarchyStack(t)
	svc, err := crmv2.NewService(context.Background(), option.WithEndpoint(s.url+"/resource_manager/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	org := "organizations/" + testOrg
	op, err := svc.Folders.Create(&crmv2.Folder{DisplayName: "Engineering"}).Parent(org).Do()
	if err != nil || !op.Done {
		t.Fatalf("create: %+v, %v", op, err)
	}
	var eng crmv2.Folder
	if err := json.Unmarshal(op.Response, &eng); err != nil || eng.Parent != org || eng.LifecycleState != "ACTIVE" {
		t.Fatalf("created: %+v, %v", eng, err)
	}
	if _, err := svc.Folders.Create(&crmv2.Folder{DisplayName: "engineering"}).Parent(org).Do(); err == nil {
		t.Error("created two folders with one name")
	}
	list, err := svc.Folders.List().Parent(org).Do()
	if err != nil || len(list.Folders) != 1 {
		t.Fatalf("list: %+v, %v", list, err)
	}
	found, err := svc.Folders.Search(&crmv2.SearchFoldersRequest{Query: "displayName=Engineering"}).Do()
	if err != nil || len(found.Folders) != 1 {
		t.Fatalf("search: %+v, %v", found, err)
	}
	renamed, err := svc.Folders.Patch(eng.Name, &crmv2.Folder{DisplayName: "Platform"}).UpdateMask("displayName").Do()
	if err != nil || renamed.DisplayName != "Platform" {
		t.Fatalf("patch: %+v, %v", renamed, err)
	}
	deleted, err := svc.Folders.Delete(eng.Name).Do()
	if err != nil || deleted.LifecycleState != "DELETE_REQUESTED" {
		t.Fatalf("delete: %+v, %v", deleted, err)
	}
	back, err := svc.Folders.Undelete(eng.Name, &crmv2.UndeleteFolderRequest{}).Do()
	if err != nil || back.LifecycleState != "ACTIVE" {
		t.Fatalf("undelete: %+v, %v", back, err)
	}
	op, err = svc.Folders.Create(&crmv2.Folder{DisplayName: "Child"}).Parent(eng.Name).Do()
	if err != nil {
		t.Fatal(err)
	}
	var child crmv2.Folder
	json.Unmarshal(op.Response, &child)
	moved, err := svc.Folders.Move(child.Name, &crmv2.MoveFolderRequest{DestinationParent: org}).Do()
	if err != nil || !moved.Done {
		t.Fatalf("move: %+v, %v", moved, err)
	}
	if got, _ := svc.Folders.Get(child.Name).Do(); got.Parent != org {
		t.Errorf("parent after move: %+v", got)
	}
}
