package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
)

func TestModifiedGrantsCondition(t *testing.T) {
	dir := t.TempDir()
	h := New(dir)
	t.Cleanup(func() { h.Close() })
	guard := iamcheck.New(iamcheck.Options{StateDir: dir, Tokens: iamcheck.NewTokens(nil, nil)})
	t.Cleanup(func() { guard.Close() })
	h.SetGuard(guard)

	const delegation = `{"role":"roles/resourcemanager.projectIamAdmin","members":["user:delegate@example.com"],"condition":{
		"title":"delegate publisher grants",
		"expression":"api.getAttribute('iam.googleapis.com/modifiedGrantsByRole', []).hasOnly(['roles/pubsub.publisher'])"
	}}`
	const delegate = "gcp-local:user:delegate@example.com"
	set := func(token, bindings string, want int) {
		t.Helper()
		body := `{"policy":{"version":3,"bindings":[` + bindings + `]}}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/resource_manager/v1/projects/my-project:setIamPolicy", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("setIamPolicy = %d %s, want %d", rec.Code, rec.Body.String(), want)
		}
	}
	set(iamcheck.AdminToken, delegation, http.StatusOK)
	set(delegate, delegation+`,{"role":"roles/pubsub.publisher","members":["user:app@example.com"]}`, http.StatusOK)
	set(delegate, delegation+`,{"role":"roles/pubsub.admin","members":["user:app@example.com"]}`, http.StatusForbidden)
	set(delegate, "", http.StatusForbidden)
	set(delegate, delegation, http.StatusOK)
}
