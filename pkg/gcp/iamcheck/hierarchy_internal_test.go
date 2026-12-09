package iamcheck

import (
	"slices"
	"testing"

	"cloud.google.com/go/iam/apiv1/iampb"
	deny "cloud.google.com/go/iam/apiv2/iampb"

	"github.com/6cclab/stackyard/pkg/gcp/iamcondition"
)

// fakeHierarchy is a fixed tree: shop-dev is in folders/2, in folders/1, in
// organizations/9; ana is in the group dev@, which is in all@.
type fakeHierarchy struct{}

func (fakeHierarchy) Ancestors(resource string) []string {
	switch resource {
	case "projects/shop-dev":
		return []string{"folders/2", "folders/1", "organizations/9"}
	case "folders/1":
		return []string{"organizations/9"}
	}
	return nil
}

func (fakeHierarchy) Policy(name string) *iampb.Policy {
	return policy(bind("roles/storage.objectViewer", "user:on-"+name+"@example.com"))
}

func (fakeHierarchy) Groups(member string) []string {
	if member == "user:ana@example.com" {
		return []string{"all@example.com", "dev@example.com"}
	}
	return nil
}

func TestInheritedPolicies(t *testing.T) {
	g := New(Options{Hierarchy: fakeHierarchy{}})
	var got []string
	for _, p := range g.inherited("projects/shop-dev") {
		got = append(got, p.GetBindings()[0].GetMembers()[0])
	}
	want := []string{"user:on-folders/2@example.com", "user:on-folders/1@example.com", "user:on-organizations/9@example.com"}
	if !slices.Equal(got, want) {
		t.Errorf("project shop-dev inherits %v, want %v", got, want)
	}
	if got := g.inherited("projects/elsewhere"); len(got) != 0 {
		t.Errorf("a project outside the tree inherits %v", got)
	}
	if got := New(Options{}).inherited("projects/shop-dev"); got != nil {
		t.Errorf("with no hierarchy a project inherits %v", got)
	}
	if got := len(g.inherited("folders/1")); got != 1 {
		t.Errorf("folders/1 inherits %d policies, want the organization's", got)
	}
}

func TestEffectiveAllowIsTheUnionAlongTheChain(t *testing.T) {
	g := New(Options{Hierarchy: fakeHierarchy{}})
	project := policy(bind("roles/storage.objectCreator", "user:ana@example.com"))
	chain := append([]*iampb.Policy{project}, g.inherited("projects/shop-dev")...)
	e := Evaluator{}
	for member, perms := range map[string]map[string]bool{
		"user:ana@example.com":                {"storage.objects.create": true, "storage.objects.get": false},
		"user:on-folders/2@example.com":       {"storage.objects.get": true, "storage.objects.create": false},
		"user:on-organizations/9@example.com": {"storage.objects.get": true},
		"user:on-folders/7@example.com":       {"storage.objects.get": false},
	} {
		for perm, want := range perms {
			if got := e.Allowed(Principal{Member: member}, perm, chain...); got != want {
				t.Errorf("%s holds %s = %t, want %t", member, perm, got, want)
			}
		}
	}
}

func TestGroupMembersMatch(t *testing.T) {
	g := New(Options{Hierarchy: fakeHierarchy{}})
	ana := g.withGroups(Principal{Member: "user:ana@example.com"})
	bob := g.withGroups(Principal{Member: "user:bob@example.com"})
	if !ana.InGroup("ALL@example.com") || !ana.InGroup("dev@example.com") || ana.InGroup("ops@example.com") || bob.InGroup("all@example.com") {
		t.Errorf("groups: ana %q, bob %q", ana.groups, bob.groups)
	}
	e := Evaluator{}
	onGroup := policy(bind("roles/storage.objectViewer", "group:All@Example.com"))
	if !e.Allowed(ana, "storage.objects.get", onGroup) {
		t.Error("a group binding didn't reach a member of the group")
	}
	if e.Allowed(bob, "storage.objects.get", onGroup) {
		t.Error("a group binding reached a caller outside the group")
	}
	if e.Allowed(Principal{Member: "user:ana@example.com"}, "storage.objects.get", onGroup) {
		t.Error("a caller whose groups weren't looked up matched a group")
	}
}

func TestDenyPrincipalSetOfAGroup(t *testing.T) {
	g := New(Options{Hierarchy: fakeHierarchy{}})
	ana := g.withGroups(Principal{Member: "user:ana@example.com"})
	policies := []*deny.Policy{{Rules: []*deny.PolicyRule{{Kind: &deny.PolicyRule_DenyRule{DenyRule: &deny.DenyRule{
		DeniedPrincipals:  []string{"principalSet://goog/group/dev@example.com"},
		DeniedPermissions: []string{"storage.googleapis.com/objects.get"},
	}}}}}}
	attrs := iamcondition.Attributes{}
	if !deniedBy(ana, "storage.objects.get", attrs, policies) {
		t.Error("a group deny didn't reach a member")
	}
	if deniedBy(g.withGroups(Principal{Member: "user:bob@example.com"}), "storage.objects.get", attrs, policies) {
		t.Error("a group deny reached a caller outside the group")
	}
	if deniedBy(ana, "storage.objects.create", attrs, policies) {
		t.Error("a deny of one permission reached another")
	}
}

func TestDenyAttachment(t *testing.T) {
	for _, c := range []struct {
		name, attachment, id string
		ok                   bool
	}{
		{"policies/cloudresourcemanager.googleapis.com%2Fprojects%2Fshop-dev/denypolicies/block", "projects/shop-dev", "block", true},
		{"policies/cloudresourcemanager.googleapis.com%2Ffolders%2F123/denypolicies", "folders/123", "", true},
		{"policies/cloudresourcemanager.googleapis.com/organizations/9/denypolicies/x", "organizations/9", "x", true},
		{"policies/cloudresourcemanager.googleapis.com%2Ftags%2F1/denypolicies/x", "", "", false},
		{"policies/cloudresourcemanager.googleapis.com%2Ffolders%2F1%2F2/denypolicies/x", "", "", false},
		{"policies/other.googleapis.com%2Ffolders%2F1/denypolicies/x", "", "", false},
	} {
		attachment, id, ok := DenyAttachment(c.name)
		if attachment != c.attachment || id != c.id || ok != c.ok {
			t.Errorf("DenyAttachment(%q) = %q, %q, %t; want %q, %q, %t", c.name, attachment, id, ok, c.attachment, c.id, c.ok)
		}
	}
	if _, _, ok := DenyTarget("policies/cloudresourcemanager.googleapis.com%2Ffolders%2F123/denypolicies/x"); ok {
		t.Error("DenyTarget accepted a folder")
	}
}
