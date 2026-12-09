package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
)

func get(t *testing.T, h http.Handler, method, path string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s %s: %v: %s", method, path, err, rec.Body)
	}
	return rec.Code, body
}

func TestProjectLookup(t *testing.T) {
	stateDir := t.TempDir()
	db, err := gcplocal.OpenProjectDB(stateDir, "known-project")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	h := New(stateDir)
	h.Mount("firebase_billing", h.FirebaseBillingHandler())
	t.Cleanup(func() { h.Close() })
	number := gcplocal.ProjectNumber("my-project")

	code, v1 := get(t, h, "GET", "/resource_manager/v1/projects/my-project")
	if code != 200 || v1["projectId"] != "my-project" || v1["projectNumber"] != number || v1["lifecycleState"] != "ACTIVE" {
		t.Errorf("v1: %d %v", code, v1)
	}
	code, v3 := get(t, h, "GET", "/resource_manager_v3/v3/projects/my-project")
	if code != 200 || v3["name"] != "projects/"+number || v3["state"] != "ACTIVE" {
		t.Errorf("v3: %d %v", code, v3)
	}
	// A v3 setting gets v3 even when the path carries the endpoint's placeholder version.
	if code, body := get(t, h, "GET", "/resource_manager_v3/v1/projects/my-project"); code != 200 || body["state"] != "ACTIVE" {
		t.Errorf("v3 via placeholder: %d %v", code, body)
	}

	// A number resolves when a project with that number has state.
	code, byNumber := get(t, h, "GET", "/resource_manager_v3/v3/projects/"+gcplocal.ProjectNumber("known-project"))
	if code != 200 || byNumber["projectId"] != "known-project" {
		t.Errorf("by number: %d %v", code, byNumber)
	}
	code, billing := get(t, h, "GET", "/firebase_billing/v1/projects/my-project/billingInfo")
	// No billing account, but billing on: firebase-tools needs it to deploy.
	if code != 200 || billing["projectId"] != "my-project" || billing["billingEnabled"] != true || billing["billingAccountName"] != nil {
		t.Errorf("billing: %d %v", code, billing)
	}
	if code, _ := get(t, h, "GET", "/resource_manager/v1/projects/123456789012"); code != 403 {
		t.Errorf("unknown number: %d", code)
	}
}

func TestUnemulatedAPIsAnswer501(t *testing.T) {
	h := New(t.TempDir())
	t.Cleanup(func() { h.Close() })
	for _, c := range []struct{ method, path string }{
		{"POST", "/compute/projects/my-project/zones/a/instances"},
		{"GET", "/"},
		{"GET", "/v1/projects/x"}, // a client that dropped the API name
	} {
		code, body := get(t, h, c.method, c.path)
		msg, _ := body["error"].(map[string]any)["message"].(string)
		if code != 501 || !strings.Contains(msg, "doesn't emulate") {
			t.Errorf("%s %s: %d %v", c.method, c.path, code, body)
		}
	}
	_, body := get(t, h, "POST", "/compute/projects/x")
	if msg := body["error"].(map[string]any)["message"].(string); !strings.Contains(msg, "compute_custom_endpoint") {
		t.Errorf("message should name the setting: %s", msg)
	}
	_, body = get(t, h, "GET", "/v1/projects/x")
	if msg := body["error"].(map[string]any)["message"].(string); !strings.Contains(msg, "unknown endpoint setting") {
		t.Errorf("a version isn't a setting name: %s", msg)
	}
}

// Used as a proxy, the gateway fails a call to a real host with an error that
// names the host. (Loopback calls bypass HTTPS_PROXY in Go's
// ProxyFromEnvironment, so gcp-local endpoints never reach this path.)
func TestRefusesProxiedCalls(t *testing.T) {
	gwh := New(t.TempDir())
	t.Cleanup(func() { gwh.Close() })
	gw := httptest.NewServer(gwh)
	defer gw.Close()
	proxyURL, _ := url.Parse(gw.URL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}

	_, err := client.Get("https://oauth2.googleapis.com/token")
	if err == nil || !strings.Contains(err.Error(), "gcp-local blocked a call to oauth2.googleapis.com:443") {
		t.Errorf("HTTPS through proxy: %v", err)
	}

	res, err := client.Get("http://metadata.google.internal/computeMetadata/v1/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("plain HTTP through proxy: %d", res.StatusCode)
	}
}

func TestProjectIAMPolicy(t *testing.T) {
	h := New(t.TempDir())
	t.Cleanup(func() { h.Close() })
	call := func(path, body string) (int, map[string]any) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", path, strings.NewReader(body)))
		var out map[string]any
		json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	code, p := call("/resource_manager/v1/projects/my-project:getIamPolicy", `{"options":{"requestedPolicyVersion":3}}`)
	if code != 200 || p["etag"] != "ACAB" {
		t.Fatalf("new project policy: %d %v", code, p)
	}
	code, p = call("/resource_manager/v1/projects/my-project:setIamPolicy",
		`{"policy":{"etag":"ACAB","bindings":[{"role":"roles/viewer","members":["user:dev@example.com"]}]}}`)
	if code != 200 || len(p["bindings"].([]any)) != 1 {
		t.Fatalf("set: %d %v", code, p)
	}
	// v3 reads the same policy, by project number too.
	code, p = call("/resource_manager3/v3/projects/"+gcplocal.ProjectNumber("my-project")+":getIamPolicy", ``)
	if code != 200 || len(p["bindings"].([]any)) != 1 {
		t.Errorf("v3 by number: %d %v", code, p)
	}
	if code, p := call("/resource_manager/v1/projects/my-project:setIamPolicy", `{"policy":{"etag":"ACAB"}}`); code != 409 || p["error"].(map[string]any)["status"] != "ABORTED" {
		t.Errorf("stale etag: %d %v", code, p)
	}
	if code, _ := call("/resource_manager/v1/projects/my-project:setIamPolicy", `{"policy":{"bindings":[{"role":"viewer","members":["user:a@b.c"]}]}}`); code != 400 {
		t.Errorf("bad role: %d", code)
	}
}

// With IAM enforced, a project's testIamPermissions answers with what the
// caller holds.
func TestProjectTestIamPermissionsEnforced(t *testing.T) {
	dir := t.TempDir()
	h := New(dir)
	t.Cleanup(func() { h.Close() })
	guard := iamcheck.New(iamcheck.Options{StateDir: dir, Tokens: iamcheck.NewTokens(nil, nil)})
	t.Cleanup(func() { guard.Close() })
	h.SetGuard(guard)
	call := func(token, verb, body string) (int, string) {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/resource_manager/v1/projects/my-project:"+verb, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		h.ServeHTTP(rec, req)
		return rec.Code, strings.TrimSpace(rec.Body.String())
	}
	if code, body := call(iamcheck.AdminToken, "setIamPolicy",
		`{"policy":{"bindings":[{"role":"roles/resourcemanager.projectIamAdmin","members":["user:dev@example.com"]}]}}`); code != 200 {
		t.Fatalf("set the policy: %d %s", code, body)
	}
	ask := `{"permissions":["resourcemanager.projects.getIamPolicy","resourcemanager.projects.delete"]}`
	for token, want := range map[string]string{
		"gcp-local:user:dev@example.com":   `{"permissions":["resourcemanager.projects.getIamPolicy"]}`,
		"gcp-local:user:other@example.com": `{"permissions":[]}`,
		iamcheck.AdminToken:                `{"permissions":["resourcemanager.projects.getIamPolicy","resourcemanager.projects.delete"]}`,
	} {
		if code, body := call(token, "testIamPermissions", ask); code != 200 || body != want {
			t.Errorf("as %s: %d %s, want %s", token, code, body, want)
		}
	}
	if code, _ := call("not-a-token", "testIamPermissions", ask); code != http.StatusUnauthorized {
		t.Errorf("an unknown token: %d", code)
	}
}

// google_billing_project_info reaches billing through core_billing and sends
// a trailing slash; both have to land on the billing handler's route.
func TestBillingMountTakesEverySettingAndTrailingSlash(t *testing.T) {
	g := New(t.TempDir())
	var got []string
	g.MountBilling(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.Path)
	}), func(string) error { return nil })
	for _, path := range []string{
		"/core_billing/v1/projects/p/billingInfo/",
		"/cloud_billing/v1/billingAccounts",
		"/billing_budgets/v1/billingAccounts/A/budgets",
	} {
		g.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPut, path, nil))
	}
	want := []string{"PUT /v1/projects/p/billingInfo", "PUT /v1/billingAccounts", "PUT /v1/billingAccounts/A/budgets"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("billing handler saw %q, want %q", got, want)
	}
}
