package iamcheck_test

// Inherited IAM: a binding or deny policy on a folder or the organization
// applies to the projects below it, and a binding that names a group applies
// to the group's members, directly or through nested groups. Cloud Storage
// stands for the services, with Google's client library; the hierarchy is
// set up through the gateway's REST API, as Terraform does.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	iamv2 "cloud.google.com/go/iam/apiv2"
	deny "cloud.google.com/go/iam/apiv2/iampb"
	gcs "cloud.google.com/go/storage"
	"google.golang.org/api/option"

	"github.com/6cclab/stackyard/pkg/gcp/gateway"
	"github.com/6cclab/stackyard/pkg/gcp/hierarchy"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
)

// gateway serves the gateway, guarded, with the stack's hierarchy.
func (s *stack) gateway(t *testing.T) string {
	t.Helper()
	gw := gateway.New(s.dir)
	t.Cleanup(func() { gw.Close() })
	gw.SetHierarchy(s.hier)
	gw.SetGuard(s.guard)
	return serve(t, gw)
}

// call sends a JSON request as the identity and returns the status and body.
func call(t *testing.T, addr, token, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var in io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		in = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, "http://"+addr+path, in)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	out := map[string]any{}
	json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func mustCall(t *testing.T, addr, token, method, path string, body any) map[string]any {
	t.Helper()
	code, out := call(t, addr, token, method, path, body)
	if code != http.StatusOK {
		t.Fatalf("%s %s: %d %v", method, path, code, out)
	}
	return out
}

func TestInheritedIAM(t *testing.T) {
	ctx := context.Background()
	s := newStack(t)
	gw := s.gateway(t)
	const admin = iamcheck.AdminToken
	org := "organizations/" + orgID

	folder := func(parent, name string) string {
		op := mustCall(t, gw, admin, "POST", "/resource_manager/v3/folders", map[string]string{"parent": parent, "displayName": name})
		return op["response"].(map[string]any)["name"].(string)
	}
	engineering := folder(org, "Engineering")
	production := folder(engineering, "Production")
	// shop-dev is in Engineering/Production; shop-prod is in no folder.
	_, folderID, _ := strings.Cut(production, "/")
	mustCall(t, gw, admin, "POST", "/resource_manager/v1/projects", map[string]any{
		"projectId": devProject, "name": "Shop dev", "parent": map[string]string{"type": "folder", "id": folderID}})
	mustCall(t, gw, admin, "POST", "/resource_manager/v1/projects", map[string]any{"projectId": prodProject, "name": "Shop prod"})

	storage := func(token string) *gcs.Client {
		hc := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			r.Header.Set("Authorization", "Bearer "+token)
			return http.DefaultTransport.RoundTrip(r)
		})}
		c, err := gcs.NewClient(ctx, option.WithEndpoint("http://"+s.addr["storage"]+"/storage/v1/"), option.WithHTTPClient(hc))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	owner := storage(admin)
	for bucket, project := range map[string]string{"dev-reports": devProject, "prod-reports": prodProject} {
		if err := owner.Bucket(bucket).Create(ctx, project, nil); err != nil {
			t.Fatal(err)
		}
		w := owner.Bucket(bucket).Object("q4.txt").NewWriter(ctx)
		io.WriteString(w, "numbers")
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	read := func(token, bucket string) error {
		r, err := storage(token).Bucket(bucket).Object("q4.txt").NewReader(ctx)
		if err == nil {
			defer r.Close()
			_, err = io.ReadAll(r)
		}
		return err
	}
	const viewer = "roles/storage.objectViewer"
	setPolicy := func(resource string, bindings ...map[string]any) {
		t.Helper()
		version := 1
		for _, b := range bindings {
			if b["condition"] != nil {
				version = 3
			}
		}
		verb := "/resource_manager/v3/" + resource + ":setIamPolicy"
		if strings.HasPrefix(resource, "organizations/") {
			verb = "/resource_manager/v1/" + resource + ":setIamPolicy"
		}
		mustCall(t, gw, admin, "POST", verb, map[string]any{"policy": map[string]any{"version": version, "bindings": bindings}})
	}
	binding := func(role string, members ...string) map[string]any {
		return map[string]any{"role": role, "members": members}
	}

	if err := read(allowed, "dev-reports"); err == nil {
		t.Fatal("a caller with no grants read an object")
	}

	// A grant on the folder reaches the project under it, and nothing outside.
	setPolicy(engineering, binding(viewer, "user:allowed@example.com"))
	if err := read(allowed, "dev-reports"); err != nil {
		t.Fatalf("grant on the folder above the project: %v", err)
	}
	if err := read(allowed, "prod-reports"); err == nil || !strings.Contains(err.Error(), "storage.objects.get") {
		t.Fatalf("project outside the folder: %v", err)
	}
	if err := read(denied, "dev-reports"); err == nil {
		t.Fatal("a caller the folder doesn't name read an object")
	}
	// testIamPermissions on the project counts the inherited grant.
	out := mustCall(t, gw, allowed, "POST", "/resource_manager/v1/projects/"+devProject+":testIamPermissions",
		map[string]any{"permissions": []string{"storage.objects.get", "storage.objects.delete"}})
	if got := out["permissions"]; len(got.([]any)) != 1 || got.([]any)[0] != "storage.objects.get" {
		t.Fatalf("testIamPermissions on the project: %v", out)
	}
}

func TestInheritedIAMDetails(t *testing.T) {
	ctx := context.Background()
	s := newStack(t)
	gw := s.gateway(t)
	const admin = iamcheck.AdminToken
	org := "organizations/" + orgID
	op := mustCall(t, gw, admin, "POST", "/resource_manager/v3/folders", map[string]string{"parent": org, "displayName": "Engineering"})
	engineering := op["response"].(map[string]any)["name"].(string)
	_, folderID, _ := strings.Cut(engineering, "/")
	mustCall(t, gw, admin, "POST", "/resource_manager/v1/projects", map[string]any{
		"projectId": devProject, "name": "Shop dev", "parent": map[string]string{"type": "folder", "id": folderID}})
	hc := func(token string) *http.Client {
		return &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			r.Header.Set("Authorization", "Bearer "+token)
			return http.DefaultTransport.RoundTrip(r)
		})}
	}
	storage := func(token string) *gcs.Client {
		c, err := gcs.NewClient(ctx, option.WithEndpoint("http://"+s.addr["storage"]+"/storage/v1/"), option.WithHTTPClient(hc(token)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	if err := storage(admin).Bucket("dev-reports").Create(ctx, devProject, nil); err != nil {
		t.Fatal(err)
	}
	w := storage(admin).Bucket("dev-reports").Object("q4.txt").NewWriter(ctx)
	io.WriteString(w, "numbers")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	read := func(token string) error {
		r, err := storage(token).Bucket("dev-reports").Object("q4.txt").NewReader(ctx)
		if err == nil {
			defer r.Close()
			_, err = io.ReadAll(r)
		}
		return err
	}
	setFolder := func(policy map[string]any) {
		t.Helper()
		mustCall(t, gw, admin, "POST", "/resource_manager/v3/"+engineering+":setIamPolicy", map[string]any{"policy": policy})
	}

	// A binding on the organization applies to everything in it.
	mustCall(t, gw, admin, "POST", "/resource_manager/v1/"+org+":setIamPolicy", map[string]any{"policy": map[string]any{
		"bindings": []map[string]any{{"role": "roles/storage.objectViewer", "members": []string{"user:allowed@example.com"}}}}})
	if err := read(allowed); err != nil {
		t.Fatalf("grant on the organization: %v", err)
	}
	mustCall(t, gw, admin, "POST", "/resource_manager/v1/"+org+":setIamPolicy", map[string]any{"policy": map[string]any{}})
	if err := read(allowed); err == nil {
		t.Fatal("grant removed from the organization, still allowed")
	}

	// A conditional grant on the folder lapses with the clock.
	setFolder(map[string]any{"version": 3, "bindings": []map[string]any{{
		"role": "roles/storage.objectViewer", "members": []string{"user:allowed@example.com"},
		"condition": map[string]string{"title": "temporary", "expression": "request.time < timestamp('" + s.now.Add(time.Hour).Format(time.RFC3339) + "')"}}}})
	if err := read(allowed); err != nil {
		t.Fatalf("conditional grant on the folder: %v", err)
	}
	s.now = s.now.Add(2 * time.Hour)
	if err := read(allowed); err == nil {
		t.Fatal("conditional grant on the folder after it expired")
	}
	s.now = s.now.Add(-2 * time.Hour)

	// Groups: member -> inner -> outer, and the folder grants to outer.
	create := func(email string) {
		t.Helper()
		if _, e := s.hier.CreateGroup(hierarchy.Group{GroupKey: hierarchy.EntityKey{ID: email}, Parent: "customers/" + s.hier.CustomerID(),
			Labels: map[string]string{"cloudidentity.googleapis.com/groups.discussion_forum": ""}}); e != nil {
			t.Fatal(e)
		}
	}
	create("outer@example.com")
	create("inner@example.com")
	add := func(group, member string) {
		t.Helper()
		g, e := s.hier.LookupGroup(group)
		if e != nil {
			t.Fatal(e)
		}
		if _, e := s.hier.CreateMembership(g.Name, hierarchy.EntityKey{ID: member}, nil); e != nil {
			t.Fatal(e)
		}
	}
	add("outer@example.com", "inner@example.com")
	add("inner@example.com", "denied@example.com")
	setFolder(map[string]any{"bindings": []map[string]any{{"role": "roles/storage.objectViewer", "members": []string{"group:outer@example.com"}}}})
	if err := read(denied); err != nil {
		t.Fatalf("grant to a group the caller is in through a nested group: %v", err)
	}
	if err := read(allowed); err == nil {
		t.Fatal("a caller outside the group read an object")
	}

	// An organization deny policy beats the grant, for a group principal too.
	policies, err := iamv2.NewPoliciesRESTClient(ctx, option.WithEndpoint("http://"+s.addr["iam"]), option.WithHTTPClient(hc(admin)))
	if err != nil {
		t.Fatal(err)
	}
	defer policies.Close()
	attachment := "policies/" + url.PathEscape("cloudresourcemanager.googleapis.com/"+org) + "/denypolicies"
	block := &deny.Policy{Rules: []*deny.PolicyRule{{Kind: &deny.PolicyRule_DenyRule{DenyRule: &deny.DenyRule{
		DeniedPrincipals:  []string{"principalSet://goog/group/inner@example.com"},
		DeniedPermissions: []string{"storage.googleapis.com/objects.get"},
	}}}}}
	create2, err := policies.CreatePolicy(ctx, &deny.CreatePolicyRequest{Parent: attachment, PolicyId: "block-reads", Policy: block})
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := create2.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := read(denied); err == nil || !strings.Contains(err.Error(), "storage.objects.get") {
		t.Fatalf("organization deny policy for a group: %v", err)
	}
	deletion, err := policies.DeletePolicy(ctx, &deny.DeletePolicyRequest{Name: persisted.Name})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deletion.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if err := read(denied); err != nil {
		t.Fatalf("after the deny policy was deleted: %v", err)
	}

	// A deny policy on the folder, for one user.
	folderAttachment := "policies/" + url.PathEscape("cloudresourcemanager.googleapis.com/"+engineering) + "/denypolicies"
	block.Rules[0].GetDenyRule().DeniedPrincipals = []string{"principal://goog/subject/denied@example.com"}
	if _, err := policies.CreatePolicy(ctx, &deny.CreatePolicyRequest{Parent: folderAttachment, PolicyId: "block-one", Policy: block}); err != nil {
		t.Fatal(err)
	}
	if err := read(denied); err == nil {
		t.Fatal("folder deny policy for a user")
	}
}

// Permissions on folders and the organization are checked when IAM is enforced.
func TestHierarchyPermissions(t *testing.T) {
	s := newStack(t)
	gw := s.gateway(t)
	const admin = iamcheck.AdminToken
	org := "organizations/" + orgID
	create := map[string]string{"parent": org, "displayName": "Engineering"}
	if code, out := call(t, gw, "gcp-local:user:allowed@example.com", "POST", "/resource_manager/v3/folders", create); code != http.StatusForbidden ||
		!strings.Contains(out["error"].(map[string]any)["message"].(string), "resourcemanager.folders.create") {
		t.Fatalf("create without the permission: %d %v", code, out)
	}
	mustCall(t, gw, admin, "POST", "/resource_manager/v1/"+org+":setIamPolicy", map[string]any{"policy": map[string]any{
		"bindings": []map[string]any{{"role": "roles/resourcemanager.folderCreator", "members": []string{"user:allowed@example.com"}}}}})
	op := mustCall(t, gw, "gcp-local:user:allowed@example.com", "POST", "/resource_manager/v3/folders", create)
	name := op["response"].(map[string]any)["name"].(string)
	// The creator can read it back, but can't delete it or change its policy.
	if code, _ := call(t, gw, "gcp-local:user:allowed@example.com", "GET", "/resource_manager/v3/"+name, nil); code != http.StatusOK {
		t.Fatalf("get with folders.get: %d", code)
	}
	if code, _ := call(t, gw, "gcp-local:user:allowed@example.com", "DELETE", "/resource_manager/v3/"+name, nil); code != http.StatusForbidden {
		t.Fatalf("delete without folders.delete: %d", code)
	}
	if code, _ := call(t, gw, "gcp-local:user:allowed@example.com", "POST", "/resource_manager/v3/"+name+":setIamPolicy",
		map[string]any{"policy": map[string]any{}}); code != http.StatusForbidden {
		t.Fatalf("setIamPolicy without the permission: %d", code)
	}
	if code, _ := call(t, gw, "", "GET", "/resource_manager/v3/"+name, nil); code != http.StatusUnauthorized {
		t.Fatalf("anonymous get: %d", code)
	}
}
