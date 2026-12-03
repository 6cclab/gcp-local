package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"local-stack/pkg/localstack"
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
	db, err := localstack.OpenProjectDB(stateDir, "known-project")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	h := New(stateDir)
	t.Cleanup(func() { h.Close() })
	number := localstack.ProjectNumber("my-project")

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
	code, byNumber := get(t, h, "GET", "/resource_manager_v3/v3/projects/"+localstack.ProjectNumber("known-project"))
	if code != 200 || byNumber["projectId"] != "known-project" {
		t.Errorf("by number: %d %v", code, byNumber)
	}
	code, billing := get(t, h, "GET", "/cloud_billing/v1/projects/my-project/billingInfo")
	if code != 200 || billing["projectId"] != "my-project" || billing["billingEnabled"] != false {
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
		{"POST", "/resource_manager/v1/projects"}, // creating projects isn't emulated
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
// ProxyFromEnvironment, so local-stack endpoints never reach this path.)
func TestRefusesProxiedCalls(t *testing.T) {
	gwh := New(t.TempDir())
	t.Cleanup(func() { gwh.Close() })
	gw := httptest.NewServer(gwh)
	defer gw.Close()
	proxyURL, _ := url.Parse(gw.URL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}

	_, err := client.Get("https://oauth2.googleapis.com/token")
	if err == nil || !strings.Contains(err.Error(), "local-stack blocked a call to oauth2.googleapis.com:443") {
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
	code, p = call("/resource_manager3/v3/projects/"+localstack.ProjectNumber("my-project")+":getIamPolicy", ``)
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
