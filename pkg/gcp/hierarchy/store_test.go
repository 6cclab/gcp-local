package hierarchy

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// fakeProjects places projects by name.
type fakeProjects map[string]string

func (f fakeProjects) Parent(project string) string { return f[project] }
func (f fakeProjects) Under(parent string) []string {
	var out []string
	for p, par := range f {
		if par == parent {
			out = append(out, p)
		}
	}
	return out
}

func newStore(t *testing.T) (*Store, fakeProjects) {
	t.Helper()
	now := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	s := Open(Options{StateDir: t.TempDir(), Organization: gcplocal.OrganizationConfig{ID: "123456789012", DisplayName: "example.com"},
		Now: func() time.Time { now = now.Add(time.Second); return now }})
	t.Cleanup(func() { s.Close() })
	projects := fakeProjects{}
	s.SetProjects(projects)
	return s, projects
}

const org = "organizations/123456789012"

func mustFolder(t *testing.T, s *Store, parent, name string) Folder {
	t.Helper()
	f, e := s.CreateFolder(parent, name)
	if e != nil {
		t.Fatalf("create %q under %s: %v", name, parent, e)
	}
	return f
}

func wantError(t *testing.T, e *Error, code int, status string) {
	t.Helper()
	if e == nil || e.Code != code || e.Status != status {
		t.Fatalf("got %v, want %d %s", e, code, status)
	}
}

func TestFolderRules(t *testing.T) {
	s, _ := newStore(t)
	eng := mustFolder(t, s, org, "Engineering")
	if !strings.HasPrefix(eng.Name, "folders/") || eng.Parent != org || eng.State != "ACTIVE" || eng.Etag == "" {
		t.Fatalf("folder: %+v", eng)
	}
	_, e := s.CreateFolder(org, "engineering")
	wantError(t, e, 409, "ALREADY_EXISTS") // sibling names are unique, ignoring case
	_, e = s.CreateFolder(org, "x")
	wantError(t, e, 400, "INVALID_ARGUMENT")
	_, e = s.CreateFolder(org, " Leading space")
	wantError(t, e, 400, "INVALID_ARGUMENT")
	_, e = s.CreateFolder("organizations/1", "Other")
	wantError(t, e, 403, "PERMISSION_DENIED") // not this home's organization
	_, e = s.CreateFolder("folders/404", "Lost")
	wantError(t, e, 403, "PERMISSION_DENIED")
	mustFolder(t, s, eng.Name, "Engineering") // the same name under another parent

	got, e := s.RenameFolder(eng.Name, "Platform", "")
	if e != nil || got.DisplayName != "Platform" || got.UpdateTime == eng.UpdateTime || got.Etag == eng.Etag {
		t.Fatalf("rename: %+v, %v", got, e)
	}
	_, e = s.RenameFolder(eng.Name, "Platform 2", eng.Etag) // a stale etag
	wantError(t, e, 409, "ABORTED")
	other := mustFolder(t, s, org, "Sales")
	_, e = s.RenameFolder(other.Name, "platform", "")
	wantError(t, e, 409, "ALREADY_EXISTS")

	list, e := s.ListFolders(org, false)
	if e != nil || len(list) != 2 {
		t.Fatalf("list: %v, %v", list, e)
	}
	found, _ := s.SearchFolders("displayName:plat AND parent=" + org)
	if len(found) != 1 || found[0].Name != eng.Name {
		t.Errorf("search: %v", found)
	}
}

func TestFolderDepthLimit(t *testing.T) {
	s, _ := newStore(t)
	parent := org
	var chain []string
	for i := 1; i <= MaxFolderDepth; i++ {
		f := mustFolder(t, s, parent, fmt.Sprintf("Level %d", i))
		chain = append(chain, f.Name)
		parent = f.Name
	}
	_, e := s.CreateFolder(parent, "Too deep")
	wantError(t, e, 400, "FAILED_PRECONDITION")
	if !strings.Contains(e.Message, "10 levels") {
		t.Errorf("message: %s", e.Message)
	}
	// Moving the whole tree under one more folder passes the limit too, and
	// a folder can't go under itself or one of its own.
	top := mustFolder(t, s, org, "Another top")
	_, e = s.MoveFolder(chain[0], top.Name)
	wantError(t, e, 400, "FAILED_PRECONDITION")
	_, e = s.MoveFolder(chain[0], chain[3])
	wantError(t, e, 400, "FAILED_PRECONDITION")
	_, e = s.MoveFolder(chain[0], chain[0])
	wantError(t, e, 400, "FAILED_PRECONDITION")
	// A leaf can move up.
	moved, e := s.MoveFolder(chain[9], top.Name)
	if e != nil || moved.Parent != top.Name {
		t.Fatalf("move: %+v, %v", moved, e)
	}
}

func TestMoveKeepsNamesUnique(t *testing.T) {
	s, _ := newStore(t)
	a := mustFolder(t, s, org, "Alpha")
	b := mustFolder(t, s, org, "Beta")
	mustFolder(t, s, b.Name, "Shared")
	c := mustFolder(t, s, a.Name, "Shared")
	_, e := s.MoveFolder(c.Name, b.Name)
	wantError(t, e, 409, "ALREADY_EXISTS")
}

func TestFolderSoftDelete(t *testing.T) {
	s, projects := newStore(t)
	parent := mustFolder(t, s, org, "Parent")
	child := mustFolder(t, s, parent.Name, "Child")
	_, e := s.DeleteFolder(parent.Name)
	wantError(t, e, 400, "FAILED_PRECONDITION") // has a folder
	projects["shop-dev"] = child.Name
	_, e = s.DeleteFolder(child.Name)
	wantError(t, e, 400, "FAILED_PRECONDITION") // has a project
	delete(projects, "shop-dev")

	deleted, e := s.DeleteFolder(child.Name)
	if e != nil || deleted.State != "DELETE_REQUESTED" || deleted.DeleteTime == "" {
		t.Fatalf("delete: %+v, %v", deleted, e)
	}
	got, e := s.GetFolder(child.Name)
	if e != nil || got.State != "DELETE_REQUESTED" {
		t.Fatalf("get after delete: %+v, %v", got, e)
	}
	if list, _ := s.ListFolders(parent.Name, false); len(list) != 0 {
		t.Errorf("list hides deleted folders: %v", list)
	}
	if list, _ := s.ListFolders(parent.Name, true); len(list) != 1 {
		t.Errorf("list with showDeleted: %v", list)
	}
	// Its name is free again, and the parent is now empty.
	again := mustFolder(t, s, parent.Name, "Child")
	_, e = s.UndeleteFolder(child.Name)
	wantError(t, e, 409, "ALREADY_EXISTS")
	if _, e := s.DeleteFolder(again.Name); e != nil {
		t.Fatal(e)
	}
	back, e := s.UndeleteFolder(child.Name)
	if e != nil || back.State != "ACTIVE" || back.DeleteTime != "" {
		t.Fatalf("undelete: %+v, %v", back, e)
	}
	_, e = s.UndeleteFolder(child.Name)
	wantError(t, e, 400, "FAILED_PRECONDITION")
	// A deleted folder can't be a parent.
	if _, e := s.DeleteFolder(child.Name); e != nil {
		t.Fatal(e)
	}
	_, e = s.CreateFolder(child.Name, "Grandchild")
	wantError(t, e, 400, "FAILED_PRECONDITION")
}

func TestAncestors(t *testing.T) {
	s, projects := newStore(t)
	eng := mustFolder(t, s, org, "Engineering")
	prod := mustFolder(t, s, eng.Name, "Production")
	projects["shop-dev"] = prod.Name
	projects["shop-org"] = org
	for resource, want := range map[string][]string{
		"projects/shop-dev":   {prod.Name, eng.Name, org},
		"projects/shop-org":   {org},
		"projects/elsewhere":  nil,
		eng.Name:              {org},
		prod.Name:             {eng.Name, org},
		org:                   nil,
		"folders/404":         nil,
		"projects/shop-dev/x": nil,
	} {
		if got := s.Ancestors(resource); !slices.Equal(got, want) {
			t.Errorf("Ancestors(%s) = %v, want %v", resource, got, want)
		}
	}
}

func TestCheckParent(t *testing.T) {
	s, _ := newStore(t)
	eng := mustFolder(t, s, org, "Engineering")
	if e := s.CheckParent(eng.Name); e != nil {
		t.Error(e)
	}
	if e := s.CheckParent(org); e != nil {
		t.Error(e)
	}
	wantError(t, s.CheckParent("folders/404"), 403, "PERMISSION_DENIED")
	wantError(t, s.CheckParent("organizations/1"), 403, "PERMISSION_DENIED")
	if _, e := s.DeleteFolder(eng.Name); e != nil {
		t.Fatal(e)
	}
	wantError(t, s.CheckParent(eng.Name), 400, "FAILED_PRECONDITION")
	// Without an organization nothing is checked: parents are kept as sent.
	none := Open(Options{StateDir: t.TempDir()})
	defer none.Close()
	if e := none.CheckParent("folders/404"); e != nil {
		t.Error(e)
	}
}

func newGroup(t *testing.T, s *Store, email string) Group {
	t.Helper()
	g, e := s.CreateGroup(Group{GroupKey: EntityKey{ID: email}, Parent: "customers/" + s.CustomerID(),
		Labels: map[string]string{discussionForum: ""}})
	if e != nil {
		t.Fatalf("create group %s: %v", email, e)
	}
	return g
}

func TestGroupMembership(t *testing.T) {
	s, _ := newStore(t)
	all, dev := newGroup(t, s, "All@example.com"), newGroup(t, s, "dev@example.com")
	if all.GroupKey.ID != "all@example.com" || !strings.HasPrefix(all.Name, "groups/") {
		t.Fatalf("group: %+v", all)
	}
	_, e := s.CreateGroup(Group{GroupKey: EntityKey{ID: "ALL@example.com"}, Parent: all.Parent, Labels: all.Labels})
	wantError(t, e, 409, "ALREADY_EXISTS")
	_, e = s.CreateGroup(Group{GroupKey: EntityKey{ID: "not-an-email"}, Parent: all.Parent, Labels: all.Labels})
	wantError(t, e, 400, "INVALID_ARGUMENT")
	_, e = s.CreateGroup(Group{GroupKey: EntityKey{ID: "x@example.com"}, Parent: "customers/C1"})
	wantError(t, e, 400, "INVALID_ARGUMENT") // no discussion_forum label

	if _, e := s.CreateMembership(all.Name, EntityKey{ID: "dev@example.com"}, nil); e != nil {
		t.Fatal(e)
	}
	m, e := s.CreateMembership(dev.Name, EntityKey{ID: "ana@example.com"}, nil)
	if e != nil || m.Type != "USER" || len(m.Roles) != 1 || m.Roles[0].Name != "MEMBER" {
		t.Fatalf("membership: %+v, %v", m, e)
	}
	if sa, _ := s.CreateMembership(dev.Name, EntityKey{ID: "ci@shop-dev.iam.gserviceaccount.com"}, nil); sa.Type != "SERVICE_ACCOUNT" {
		t.Errorf("service account member: %+v", sa)
	}
	if nested, _ := s.ListMemberships(all.Name); len(nested) != 1 || nested[0].Type != "GROUP" {
		t.Errorf("nested group member: %+v", nested)
	}
	_, e = s.CreateMembership(dev.Name, EntityKey{ID: "ANA@example.com"}, nil)
	wantError(t, e, 409, "ALREADY_EXISTS")

	if got := s.Groups("user:ana@example.com"); !slices.Equal(got, []string{"all@example.com", "dev@example.com"}) {
		t.Errorf("ana's groups: %v", got)
	}
	if got := s.Groups("serviceAccount:ci@shop-dev.iam.gserviceaccount.com"); !slices.Equal(got, []string{"all@example.com", "dev@example.com"}) {
		t.Errorf("service account's groups: %v", got)
	}
	if got := s.Groups("user:bob@example.com"); len(got) != 0 {
		t.Errorf("bob's groups: %v", got)
	}

	// Removing the member, then the inner group, takes the access away.
	if e := s.DeleteMembership(m.Name); e != nil {
		t.Fatal(e)
	}
	if got := s.Groups("user:ana@example.com"); len(got) != 0 {
		t.Errorf("after the membership was deleted: %v", got)
	}
	if e := s.DeleteGroup(dev.Name); e != nil {
		t.Fatal(e)
	}
	if nested, _ := s.ListMemberships(all.Name); len(nested) != 0 {
		t.Errorf("a deleted group is still a member: %+v", nested)
	}
	if g, e := s.LookupGroup("all@example.com"); e != nil || g.Name != all.Name {
		t.Errorf("lookup: %+v, %v", g, e)
	}
}

func TestOrganizationSearch(t *testing.T) {
	s, _ := newStore(t)
	for filter, want := range map[string]bool{
		"": true, "domain:example.com": true, "domain:EXAMPLE.com": true, "domain:other.com": false,
		"directoryCustomerId:" + s.CustomerID(): true, "directoryCustomerId:C0nope": false,
	} {
		if got := s.matchOrganization(filter); got != want {
			t.Errorf("filter %q = %t, want %t", filter, got, want)
		}
	}
}
