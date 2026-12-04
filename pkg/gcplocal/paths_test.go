package gcplocal

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func pathSeen(h func(http.Handler) http.Handler, target string) (path, raw string) {
	h(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		path, raw = r.URL.Path, r.URL.EscapedPath()
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", target, nil))
	return path, raw
}

// Provider 6.x and 7.x send some paths with the version twice.
func TestOneVersion(t *testing.T) {
	for target, want := range map[string]string{
		"/v1/v1/projects/p/serviceAccounts":             "/v1/projects/p/serviceAccounts",
		"/v1/projects/p/serviceAccounts":                "/v1/projects/p/serviceAccounts",
		"/v2/v2/projects/p/sinks":                       "/v2/projects/p/sinks",
		"/sql/v1beta4/sql/v1beta4/projects/p/instances": "/sql/v1beta4/projects/p/instances",
		"/v1/projects/v1/topics/v1":                     "/v1/projects/v1/topics/v1", // only a repeat straight after
		"/v1/v2/x":                                      "/v1/v2/x",                  // not the same version
		"/my-project/europe-west1/hello":                "/my-project/europe-west1/hello",
	} {
		if got, _ := pathSeen(OneVersion, target); got != want {
			t.Errorf("%s: %s, want %s", target, got, want)
		}
	}
	// The escaped path keeps its escapes.
	if path, raw := pathSeen(OneVersion, "/v1/v1/projects/p/secrets/a%2Fb"); path != "/v1/projects/p/secrets/a/b" || raw != "/v1/projects/p/secrets/a%2Fb" {
		t.Errorf("escaped: %s %s", path, raw)
	}
}

func TestOneVersionAfterAPI(t *testing.T) {
	for target, want := range map[string]string{
		"/resource_manager/v1/v1/projects/p":          "/resource_manager/v1/projects/p",
		"/cloud_billing/v1/v1/projects/p/billingInfo": "/cloud_billing/v1/projects/p/billingInfo",
		"/service_usage/v1/v1/projects/p/services":    "/service_usage/v1/projects/p/services",
		"/resource_manager/v1/projects/p":             "/resource_manager/v1/projects/p",
		"/resource_manager_v3/v1/v3/projects/p":       "/resource_manager_v3/v1/v3/projects/p", // a placeholder, handled by the gateway
	} {
		if got, _ := pathSeen(OneVersionAfterAPI, target); got != want {
			t.Errorf("%s: %s, want %s", target, got, want)
		}
	}
}

// DCL-based resources retry a 501 until their timeout; they get a 400.
func TestNotEmulatedFinal(t *testing.T) {
	h := NotEmulatedFinal(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" {
			w.Write([]byte("{}"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotImplemented)
		w.Write([]byte(`{"error":{"code":501,"message":"gcp-local doesn't emulate this API: POST /x.","status":"UNIMPLEMENTED"}}`))
	}))
	for _, c := range []struct {
		ua, path string
		want     int
	}{
		{"Terraform/1.17.2 terraform-provider-google/6.50.0 DeclarativeClientLib/0.0.1", "/firebaserules/v1/projects/p/rulesets", 400},
		{"Terraform/1.17.2 terraform-provider-google/6.50.0 DeclarativeClientLib/0.0.1", "/ok", 200},
		{"Terraform/1.17.2 terraform-provider-google/6.50.0", "/firebaserules/v1/projects/p/rulesets", 501},
		{"google-cloud-sdk gcloud/500.0.0", "/x", 501},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", c.path, nil)
		req.Header.Set("User-Agent", c.ua)
		h.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s %s: %d, want %d", c.ua, c.path, rec.Code, c.want)
		}
		// Google's client libraries take the code from the body.
		if c.want != 200 && !strings.Contains(rec.Body.String(), fmt.Sprintf(`"code":%d,`, c.want)) {
			t.Errorf("%s %s: body %s", c.ua, c.path, rec.Body)
		}
	}
}
