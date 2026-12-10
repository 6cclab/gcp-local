package firebaseauth

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/6cclab/stackyard/pkg/containers"
)

const defaultProject = "my-project"

// fakeEmulator stands in for the Auth emulator's REST API: accounts and a
// config per project, and the requests it got.
type fakeEmulator struct {
	srv *httptest.Server

	mu       sync.Mutex
	users    map[string][]json.RawMessage
	config   map[string]string
	requests []seen
}

type seen struct{ method, path, auth, body string }

var projectPath = regexp.MustCompile(`/projects/([^/:]+)`)

func newFakeEmulator(t *testing.T) *fakeEmulator {
	f := &fakeEmulator{users: map[string][]json.RawMessage{}, config: map[string]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requests = append(f.requests, seen{r.Method, r.URL.Path, r.Header.Get("Authorization"), string(body)})
		project := defaultProject
		if m := projectPath.FindStringSubmatch(r.URL.Path); m != nil {
			project = m[1]
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/accounts:batchGet"):
			out := map[string]any{"kind": "identitytoolkit#DownloadAccountResponse"}
			if len(f.users[project]) > 0 {
				out["users"] = f.users[project]
			}
			json.NewEncoder(w).Encode(out)
		case strings.HasSuffix(r.URL.Path, "/accounts:batchCreate"):
			var in struct{ Users []json.RawMessage }
			json.Unmarshal(body, &in)
			f.users[project] = append(f.users[project], in.Users...)
			io.WriteString(w, `{"kind":"identitytoolkit#UploadAccountResponse","error":[]}`)
		case strings.HasSuffix(r.URL.Path, "/accounts:signUp"), strings.HasSuffix(r.URL.Path, "/projects/"+project+"/accounts") && r.Method == http.MethodPost:
			f.users[project] = append(f.users[project], json.RawMessage(body))
			io.WriteString(w, `{"localId":"x"}`)
		case strings.HasPrefix(r.URL.Path, "/emulator/v1/projects/") && strings.HasSuffix(r.URL.Path, "/accounts") && r.Method == http.MethodDelete:
			delete(f.users, project)
			io.WriteString(w, `{}`)
		case strings.HasSuffix(r.URL.Path, "/config") && r.Method == http.MethodPatch:
			f.config[project] = string(body)
			io.WriteString(w, string(body))
		case strings.HasSuffix(r.URL.Path, "/config"):
			c, ok := f.config[project]
			if !ok {
				c = `{"signIn":{"allowDuplicateEmails":false}}`
			}
			io.WriteString(w, c)
		default:
			io.WriteString(w, `{"authEmulator":{"ready":true}}`)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeEmulator) addr() string { return strings.TrimPrefix(f.srv.URL, "http://") }

func (f *fakeEmulator) find(method, suffix string) (seen, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.requests {
		if r.method == method && strings.HasSuffix(r.path, suffix) {
			return r, true
		}
	}
	return seen{}, false
}

// stubRuntime only stops containers.
type stubRuntime struct{ containers.Runtime }

func (stubRuntime) Stop(context.Context, string) error               { return nil }
func (stubRuntime) StopAll(context.Context, map[string]string) error { return nil }

// openAt opens a service whose emulator is already running at addr.
func openAt(t *testing.T, dir, addr string, opts Options) *Service {
	t.Helper()
	opts.Runtime = stubRuntime{}
	opts.DefaultProject = defaultProject
	opts.CacheDir = t.TempDir()
	s, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	s.startOnce.Do(func() {})
	s.addr = addr
	close(s.ready)
	return s
}

func newProject(t *testing.T, dir, project string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "projects", project), 0o755); err != nil {
		t.Fatal(err)
	}
}

func post(t *testing.T, h http.Handler, method, path, body string) int {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec.Code
}

func TestProjectOf(t *testing.T) {
	s := openAt(t, t.TempDir(), "unused", Options{})
	defer s.Close()
	for path, want := range map[string]string{
		"/identitytoolkit.googleapis.com/v1/accounts:signUp?key=k":           defaultProject, // the client SDKs name no project
		"/securetoken.googleapis.com/v1/token":                               defaultProject,
		"/identitytoolkit.googleapis.com/v1/projects/other-project/accounts": "other-project",
		"/identitytoolkit.googleapis.com/v1/projects/p2/accounts:batchGet":   "p2",
		"/emulator/v1/projects/p3/config":                                    "p3",
		"/identitytoolkit.googleapis.com/v2/projects/p4/tenants":             "p4",
	} {
		if got := s.projectOf(httptest.NewRequest(http.MethodGet, path, nil)); got != want {
			t.Errorf("%s: %s, want %s", path, got, want)
		}
	}
}

// Writes through the port are saved per project, in the files `firebase
// emulators:export` writes, and an emptied project loses its accounts file.
func TestSavesAccountsByProject(t *testing.T) {
	dir := t.TempDir()
	newProject(t, dir, defaultProject)
	newProject(t, dir, "other-project")
	f := newFakeEmulator(t)
	s := openAt(t, dir, f.addr(), Options{SaveDelay: time.Hour})
	h := s.Handler()

	if code := post(t, h, http.MethodPost, "/identitytoolkit.googleapis.com/v1/accounts:signUp?key=k", `{"email":"a@example.com"}`); code != 200 {
		t.Fatalf("sign up: %d", code)
	}
	if code := post(t, h, http.MethodPost, "/identitytoolkit.googleapis.com/v1/projects/other-project/accounts", `{"email":"b@example.com"}`); code != 200 {
		t.Fatalf("create: %d", code)
	}
	s.Close()

	for project, email := range map[string]string{defaultProject: "a@example.com", "other-project": "b@example.com"} {
		accounts, err := os.ReadFile(filepath.Join(dir, "projects", project, "auth", "accounts.json"))
		if err != nil || !strings.Contains(string(accounts), email) {
			t.Errorf("%s accounts: %s %v", project, accounts, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "projects", project, "auth", "config.json")); err != nil {
			t.Errorf("%s config: %v", project, err)
		}
	}
	if r, ok := f.find(http.MethodGet, "/projects/other-project/accounts:batchGet"); !ok || r.auth != "Bearer owner" {
		t.Errorf("export as the owner: %+v", r)
	}

	// A cleared project's accounts file goes.
	s2 := openAt(t, dir, f.addr(), Options{SaveDelay: time.Hour})
	if code := post(t, s2.Handler(), http.MethodDelete, "/emulator/v1/projects/other-project/accounts", ""); code != 200 {
		t.Fatalf("clear: %d", code)
	}
	s2.Close()
	if _, err := os.Stat(filepath.Join(dir, "projects", "other-project", "auth", "accounts.json")); !os.IsNotExist(err) {
		t.Errorf("a project with no accounts kept its file: %v", err)
	}
}

func TestLoadsSavedAccounts(t *testing.T) {
	dir := t.TempDir()
	newProject(t, dir, "other-project")
	authDir := filepath.Join(dir, "projects", "other-project", "auth")
	os.MkdirAll(authDir, 0o755)
	os.WriteFile(filepath.Join(authDir, "accounts.json"), []byte(`{"users":[{"localId":"u1","email":"b@example.com"}]}`), 0o644)
	os.WriteFile(filepath.Join(authDir, "config.json"), []byte(`{"signIn":{"allowDuplicateEmails":true}}`), 0o644)
	f := newFakeEmulator(t)
	s := openAt(t, dir, f.addr(), Options{SaveDelay: time.Hour})

	s.loadAll(f.addr())

	create, ok := f.find(http.MethodPost, "/identitytoolkit.googleapis.com/v1/projects/other-project/accounts:batchCreate")
	if !ok || create.auth != "Bearer owner" || !strings.Contains(create.body, "u1") {
		t.Errorf("accounts load: %+v", create)
	}
	if config, ok := f.find(http.MethodPatch, "/emulator/v1/projects/other-project/config"); !ok || !strings.Contains(config.body, `"allowDuplicateEmails":true`) {
		t.Errorf("config load: %+v", config)
	}
	s.Close()
}

func TestSavesAfterDelay(t *testing.T) {
	now := time.Unix(1700000000, 0)
	s := openAt(t, t.TempDir(), newFakeEmulator(t).addr(), Options{SaveDelay: 5 * time.Second, Now: func() time.Time { return now }})
	defer s.Close()
	s.touch("p1", false)
	s.touch("p2", true)
	if due := s.due(); len(due) != 0 {
		t.Fatalf("due at once: %v", due)
	}
	now = now.Add(5 * time.Second)
	if due := s.due(); len(due) != 1 || due[0] != "p2" {
		t.Fatalf("due after the delay: %v", due)
	}
	if due := s.due(); len(due) != 0 {
		t.Fatalf("due twice: %v", due)
	}
}

// installRuntime installs by writing the CLI's entry point, and counts runs.
type installRuntime struct {
	containers.Runtime
	runs []containers.Container
}

func (r *installRuntime) Run(_ context.Context, c containers.Container, _ io.Writer) (int, error) {
	r.runs = append(r.runs, c)
	for host := range c.Mounts {
		cli := filepath.Join(host, "node_modules", "firebase-tools", "lib", "bin", "firebase.js")
		os.MkdirAll(filepath.Dir(cli), 0o755)
		os.WriteFile(cli, nil, 0o644)
	}
	return 0, nil
}

func TestEnsureTools(t *testing.T) {
	cache := t.TempDir()
	rt := &installRuntime{}
	dir, err := ensureTools(t.Context(), rt, cache, DefaultImage, "install")
	if err != nil {
		t.Fatal(err)
	}
	if len(rt.runs) != 1 || !strings.Contains(strings.Join(rt.runs[0].Command, " "), "npm ci --prefix /firebase-tools --ignore-scripts") {
		t.Fatalf("install: %+v", rt.runs)
	}
	lock, _ := os.ReadFile(filepath.Join(dir, "package-lock.json"))
	embedded, _ := npmFiles.ReadFile("npm/package-lock.json")
	if !bytes.Equal(lock, embedded) {
		t.Error("the install doesn't use the embedded lockfile")
	}

	// Installed: nothing to do.
	if _, err := ensureTools(t.Context(), rt, cache, DefaultImage, "install"); err != nil || len(rt.runs) != 1 {
		t.Fatalf("second ensure: %v, %d runs", err, len(rt.runs))
	}
	// An install from another lockfile is redone.
	os.WriteFile(filepath.Join(dir, installedMarker), []byte("other"), 0o644)
	if _, err := ensureTools(t.Context(), rt, cache, DefaultImage, "install"); err != nil || len(rt.runs) != 2 {
		t.Fatalf("stale install: %v, %d runs", err, len(rt.runs))
	}
}

func TestLockfilePinsTheRelease(t *testing.T) {
	var lock struct {
		Packages map[string]struct {
			Version, Resolved, Integrity string
		}
	}
	data, _ := npmFiles.ReadFile("npm/package-lock.json")
	if err := json.Unmarshal(data, &lock); err != nil {
		t.Fatal(err)
	}
	if v := lock.Packages["node_modules/firebase-tools"].Version; v != ToolsVersion {
		t.Fatalf("the lockfile pins firebase-tools %s, not %s", v, ToolsVersion)
	}
	for name, p := range lock.Packages {
		if name == "" {
			continue
		}
		if !strings.HasPrefix(p.Resolved, "https://registry.npmjs.org/") || !strings.HasPrefix(p.Integrity, "sha512-") {
			t.Errorf("%s: resolved %q, integrity %q", name, p.Resolved, p.Integrity)
		}
	}
}
