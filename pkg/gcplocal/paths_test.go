package gcplocal

import (
	"net/http"
	"net/http/httptest"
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
