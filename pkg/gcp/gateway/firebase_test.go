package gateway

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http/httptest"
	"testing"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// The Firebase Management calls firebase-tools makes to deploy functions.
func TestFirebaseProject(t *testing.T) {
	g := New(t.TempDir())
	t.Cleanup(func() { g.Close() })
	g.Mount("firebase", g.FirebaseHandler())
	g.Mount("firebase_extensions", g.FirebaseExtensionsHandler())

	code, p := get(t, g, "GET", "/firebase/v1beta1/projects/my-project")
	if code != 200 || p["projectId"] != "my-project" || p["projectNumber"] != gcplocal.ProjectNumber("my-project") ||
		p["resources"].(map[string]any)["storageBucket"] != "my-project.firebasestorage.app" {
		t.Errorf("project: %d %v", code, p)
	}
	code, c := get(t, g, "GET", "/firebase/v1beta1/projects/my-project/adminSdkConfig")
	if code != 200 || c["projectId"] != "my-project" || c["storageBucket"] != "my-project.firebasestorage.app" || c["databaseURL"] != nil {
		t.Errorf("adminSdkConfig: %d %v", code, c)
	}
	if code, _ := get(t, g, "GET", "/firebase/v1beta1/projects/123456789012/adminSdkConfig"); code != 403 {
		t.Errorf("unknown project: %d", code)
	}
	if code, _ := get(t, g, "POST", "/firebase/v1beta1/projects/my-project:addFirebase"); code != 501 {
		t.Errorf("not emulated: %d", code)
	}

	// No extensions are installed, and installing one isn't emulated.
	if code, body := get(t, g, "GET", "/firebase_extensions/v1beta/projects/my-project/instances?pageSize=100&pageToken="); code != 200 || len(body) != 0 {
		t.Errorf("extensions: %d %v", code, body)
	}
	if code, _ := get(t, g, "POST", "/firebase_extensions/v1beta/projects/my-project/instances"); code != 400 {
		t.Errorf("install: %d", code)
	}
}

// firebase-tools refreshes its sign-in with a multipart form; the access
// token it gets back is the refresh token.
func TestRefreshToken(t *testing.T) {
	h := RefreshHandler()
	form := func(fields map[string]string) (*bytes.Buffer, string) {
		var b bytes.Buffer
		w := multipart.NewWriter(&b)
		for k, v := range fields {
			w.WriteField(k, v)
		}
		w.Close()
		return &b, w.FormDataContentType()
	}
	body, ct := form(map[string]string{"grant_type": "refresh_token", "refresh_token": "gcp-local", "scope": "openid"})
	req := httptest.NewRequest("POST", "/oauth2/v3/token", body)
	req.Header.Set("Content-Type", ct)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var tok map[string]any
	json.Unmarshal(rec.Body.Bytes(), &tok)
	if rec.Code != 200 || tok["access_token"] != "gcp-local" || tok["expires_in"] != float64(3600) || tok["token_type"] != "Bearer" {
		t.Errorf("%d %v", rec.Code, tok)
	}

	body, ct = form(map[string]string{"grant_type": "authorization_code", "code": "x"})
	req = httptest.NewRequest("POST", "/oauth2/v3/token", body)
	req.Header.Set("Content-Type", ct)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Errorf("other grant: %d %s", rec.Code, rec.Body)
	}
}
