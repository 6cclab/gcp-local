package firebaseauth

// Against the real emulator in Docker: runs only with
// STACKYARD_DOCKER_TESTS=1. The first run installs firebase-tools.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/6cclab/stackyard/pkg/containers"
)

func TestDockerEmulator(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	dir := t.TempDir()
	newProject(t, dir, defaultProject)
	// One install serves every run. It's under the user's cache, which Docker
	// runtimes in a VM (Colima, Docker Desktop) share, unlike the temp dir.
	userCache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(userCache, "gcp-local-auth-test")

	start := func() (*Service, *httptest.Server) {
		svc, err := Open(dir, Options{Runtime: &containers.Docker{}, DefaultProject: defaultProject, CacheDir: cache})
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(svc.Handler())
		return svc, srv
	}
	call := func(srv *httptest.Server, path, body string, owner bool) map[string]any {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if owner {
			req.Header.Set("Authorization", "Bearer owner")
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		json.NewDecoder(res.Body).Decode(&out)
		return out
	}

	svc, srv := start()
	up := call(srv, "/identitytoolkit.googleapis.com/v1/accounts:signUp?key=fake", `{"email":"a@example.com","password":"secret1","returnSecureToken":true}`, false)
	if up["localId"] == nil || up["idToken"] == nil {
		t.Fatalf("sign up: %v", up)
	}
	other := call(srv, "/identitytoolkit.googleapis.com/v1/projects/other-project/accounts", `{"email":"b@example.com","password":"secret2"}`, true)
	if other["localId"] == nil {
		t.Fatalf("Admin create in another project: %v", other)
	}
	srv.Close()
	svc.Close()

	// A new emulator gets the accounts back.
	svc, srv = start()
	defer svc.Close()
	defer srv.Close()
	in := call(srv, "/identitytoolkit.googleapis.com/v1/accounts:signInWithPassword?key=fake", `{"email":"a@example.com","password":"secret1","returnSecureToken":true}`, false)
	if in["localId"] != up["localId"] {
		t.Fatalf("sign in after a restart: %v", in)
	}
	wrong := call(srv, "/identitytoolkit.googleapis.com/v1/accounts:signInWithPassword?key=fake", `{"email":"a@example.com","password":"nope","returnSecureToken":true}`, false)
	if e, _ := wrong["error"].(map[string]any); e == nil || e["message"] != "INVALID_PASSWORD" {
		t.Fatalf("wrong password: %v", wrong)
	}
	lookup := call(srv, "/identitytoolkit.googleapis.com/v1/projects/other-project/accounts:lookup", `{"localId":["`+other["localId"].(string)+`"]}`, true)
	if users, _ := lookup["users"].([]any); len(users) != 1 {
		t.Fatalf("the other project's account after a restart: %v", lookup)
	}
}
