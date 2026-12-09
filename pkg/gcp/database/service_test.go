package database

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/6cclab/stackyard/pkg/containers"
)

// fakeEmulator stands in for the emulator's REST API: one JSON value per
// database, and the rules put to it.
type fakeEmulator struct {
	srv *httptest.Server

	mu       sync.Mutex
	data     map[string]string
	rules    map[string]string
	requests []seen
}

type seen struct{ method, path, ns, auth, body, query string }

func newFakeEmulator(t *testing.T) *fakeEmulator {
	f := &fakeEmulator{data: map[string]string{}, rules: map[string]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		ns := r.URL.Query().Get("ns")
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requests = append(f.requests, seen{r.Method, r.URL.Path, ns, r.Header.Get("Authorization"), string(body), r.URL.RawQuery})
		switch {
		case r.Header.Get("Upgrade") == "websocket":
			conn, rw, _ := w.(http.Hijacker).Hijack()
			rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
			rw.Flush()
			go func() { io.Copy(conn, conn); conn.Close() }() // echo
		case r.URL.Path == "/.settings/rules.json" && r.Method == "PUT":
			f.rules[ns] = string(body)
			io.WriteString(w, `{"status":"ok"}`)
		case r.URL.Path == "/.json" && r.Method == "PUT":
			f.data[ns] = string(body)
			io.WriteString(w, string(body))
		case r.URL.Path == "/.json":
			if v, ok := f.data[ns]; ok {
				io.WriteString(w, v)
			} else {
				io.WriteString(w, "null")
			}
		default:
			io.WriteString(w, `"hello"`)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeEmulator) addr() string { return strings.TrimPrefix(f.srv.URL, "http://") }

func (f *fakeEmulator) last() seen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[len(f.requests)-1]
}

// stubRuntime only stops containers.
type stubRuntime struct {
	containers.Runtime
	mu      sync.Mutex
	stopped []string
}

func (r *stubRuntime) Stop(_ context.Context, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopped = append(r.stopped, name)
	return nil
}
func (r *stubRuntime) StopAll(context.Context, map[string]string) error { return nil }

// openAt opens a service whose emulator is already running at addr.
func openAt(t *testing.T, dir, addr string, opts Options) *Service {
	t.Helper()
	if opts.Runtime == nil {
		opts.Runtime = &stubRuntime{}
	}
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

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestProjectFor(t *testing.T) {
	instances := []Instance{{Project: "proj-one", Name: "proj-one"}, {Project: "proj-one", Name: "extra"}, {Project: "proj-two", Name: "proj-two"}}
	projects := []string{"proj-one", "proj-two", "proj-three"}
	for ns, want := range map[string]string{
		"proj-one":   "proj-one",
		"extra":      "proj-one", // an instance of that project
		"proj-three": "proj-three",
		"unknown":    "fallback", // not an instance and not a project
	} {
		if got := projectFor(ns, instances, projects, "fallback"); got != want {
			t.Errorf("%s: got %s, want %s", ns, got, want)
		}
	}
}

func TestExportsDataByProject(t *testing.T) {
	dir := t.TempDir()
	newProject(t, dir, "my-project")
	newProject(t, dir, "other-project")
	f := newFakeEmulator(t)
	f.data["my-project"] = `{"a":1}`
	f.data["extra"] = `{"b":[1,2]}`
	f.data["seen-only"] = `"x"`
	s := openAt(t, dir, f.addr(), Options{DefaultProject: "my-project", Instances: func() []Instance {
		return []Instance{{Project: "my-project", Name: "my-project"}, {Project: "other-project", Name: "extra"}, {Project: "other-project", Name: "empty"}}
	}})
	defer s.Close()
	s.tracker.touch("seen-only", false)

	s.exportAll(f.addr(), nil)

	for file, want := range map[string]string{
		"projects/my-project/database/my-project.json": `{"a":1}`,
		"projects/other-project/database/extra.json":   `{"b":[1,2]}`,
		"projects/my-project/database/seen-only.json":  `"x"`, // named by no instance: the default project
	} {
		if got := readFile(t, filepath.Join(dir, file)); got != want {
			t.Errorf("%s holds %q, want %q", file, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "projects/other-project/database/empty.json")); !os.IsNotExist(err) {
		t.Errorf("a database with no data got a file: %v", err)
	}

	// Emptying a database removes its file.
	f.data["extra"] = "null"
	s.exportAll(f.addr(), []string{"extra"})
	if _, err := os.Stat(filepath.Join(dir, "projects/other-project/database/extra.json")); !os.IsNotExist(err) {
		t.Errorf("the file of an emptied database stayed: %v", err)
	}
}

func TestLoadsSavedDataOnStart(t *testing.T) {
	dir := t.TempDir()
	newProject(t, dir, "my-project")
	os.MkdirAll(filepath.Join(dir, "projects/my-project/database"), 0o755)
	os.WriteFile(filepath.Join(dir, "projects/my-project/database/my-project.json"), []byte(`{"kept":true}`), 0o644)
	os.WriteFile(filepath.Join(dir, "projects/my-project/database/Not A Name.json"), []byte(`1`), 0o644)
	f := newFakeEmulator(t)
	s := openAt(t, dir, f.addr(), Options{})
	defer s.Close()

	s.importAll(f.addr())

	if got := f.data["my-project"]; got != `{"kept":true}` {
		t.Errorf("loaded %q", got)
	}
	if len(f.data) != 1 {
		t.Errorf("loaded %v: a file that isn't a database name was sent", f.data)
	}
	if last := f.last(); last.auth != "Bearer owner" {
		t.Errorf("loading skips the rules only as the owner; sent %q", last.auth)
	}
	// What was loaded matches the file, so it isn't saved again.
	if got := s.tracker.all(); len(got) != 1 || got[0] != "my-project" {
		t.Errorf("databases known: %v", got)
	}
}

func TestHandlerNamesTheDatabaseAndSavesWrites(t *testing.T) {
	dir := t.TempDir()
	newProject(t, dir, "my-project")
	f := newFakeEmulator(t)
	c := &clock{time.Unix(1000, 0)}
	s := openAt(t, dir, f.addr(), Options{DefaultProject: "my-project", Now: c.now, ExportDelay: 5 * time.Second})
	defer s.Close()
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	do := func(method, path, host, body string) string {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if host != "" {
			req.Host = host
		}
		req.Header.Set("Authorization", "Bearer owner")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return string(b)
	}

	for _, tc := range []struct{ path, host, wantNS, wantQuery string }{
		{"/a.json?ns=by-query", "", "by-query", "ns=by-query"},
		{"/a.json?orderBy=%22$key%22&ns=by-query", "", "by-query", "orderBy=%22$key%22&ns=by-query"}, // the query is passed as it came
		{"/a.json", "by-host.localhost", "by-host", "ns=by-host"},
		{"/a.json?shallow=true", "by-host.firebaseio.com", "by-host", "shallow=true&ns=by-host"},
		{"/a.json", "", "my-project", "ns=my-project"}, // the default database
	} {
		do("GET", tc.path, tc.host, "")
		last := f.last()
		if last.ns != tc.wantNS || last.query != tc.wantQuery {
			t.Errorf("%s at %q reached the emulator as %q, want %q", tc.path, tc.host, last.query, tc.wantQuery)
		}
		if last.auth != "Bearer owner" {
			t.Errorf("Authorization was %q", last.auth)
		}
	}

	// A write is saved once the delay has passed; a read isn't a reason to.
	s.exportDue()
	if _, err := os.Stat(filepath.Join(dir, "projects/my-project/database/by-host.json")); !os.IsNotExist(err) {
		t.Fatal("saved before any write")
	}
	f.mu.Lock()
	f.data["by-host"] = `{"n":1}`
	f.mu.Unlock()
	do("PUT", "/n.json", "by-host.localhost", "1")
	c.advance(4 * time.Second)
	s.exportDue()
	if _, err := os.Stat(filepath.Join(dir, "projects/my-project/database/by-host.json")); !os.IsNotExist(err) {
		t.Fatal("saved before the delay")
	}
	c.advance(time.Second)
	s.exportDue()
	if got := readFile(t, filepath.Join(dir, "projects/my-project/database/by-host.json")); got != `{"n":1}` {
		t.Errorf("saved %q", got)
	}
}

func TestHandlerNeedsADatabaseName(t *testing.T) {
	f := newFakeEmulator(t)
	s := openAt(t, t.TempDir(), f.addr(), Options{})
	defer s.Close()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/a.json", nil))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "ns") {
		t.Errorf("got %d %s", rec.Code, rec.Body)
	}
	if len(f.requests) != 0 {
		t.Error("the request reached the emulator")
	}
}

func TestHandlerSaysWhyTheEmulatorIsDown(t *testing.T) {
	s, err := Open(t.TempDir(), Options{DefaultProject: "my-project"})
	if err != nil {
		t.Fatal(err)
	}
	s.startOnce.Do(func() {})
	s.startErr = io.ErrUnexpectedEOF
	close(s.ready)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/a.json", nil))
	if rec.Code != 503 || !strings.Contains(rec.Body.String(), "unexpected EOF") {
		t.Errorf("got %d %s", rec.Code, rec.Body)
	}
}

func TestWebSocketIsProxied(t *testing.T) {
	f := newFakeEmulator(t)
	s := openAt(t, t.TempDir(), f.addr(), Options{DefaultProject: "my-project"})
	defer s.Close()
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	io.WriteString(conn, "GET /.ws?ns=my-db&v=5 HTTP/1.1\r\nHost: localhost\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
	br := bufio.NewReader(conn)
	conn.SetDeadline(time.Now().Add(time.Minute)) // backstop
	status, err := br.ReadString('\n')
	if err != nil || !strings.Contains(status, "101") {
		t.Fatalf("status %q, err %v", status, err)
	}
	for line, _ := br.ReadString('\n'); line != "\r\n"; line, _ = br.ReadString('\n') {
	}
	io.WriteString(conn, "frame\n")
	if got, _ := br.ReadString('\n'); got != "frame\n" {
		t.Errorf("echoed %q", got)
	}
	if last := f.last(); last.ns != "my-db" {
		t.Errorf("the emulator got ns %q", last.ns)
	}
	// While it's open, the database is saved on every round.
	if got := s.tracker.due(); len(got) != 1 || got[0] != "my-db" {
		t.Errorf("due while open: %v", got)
	}
}

func TestSetRules(t *testing.T) {
	f := newFakeEmulator(t)
	s := openAt(t, t.TempDir(), f.addr(), Options{DefaultProject: "my-project"})
	defer s.Close()
	rules := []byte(`{"rules":{".read":false}}`)

	// Nothing has asked for the emulator: the rules wait for it to start.
	if err := s.SetRules("my-db", rules); err != nil || len(f.requests) != 0 {
		t.Fatalf("err %v, %d requests", err, len(f.requests))
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/a.json", nil))
	if err := s.SetRules("my-db", rules); err != nil {
		t.Fatal(err)
	}
	if got := f.rules["my-db"]; got != string(rules) {
		t.Errorf("the emulator got rules %q", got)
	}
	if last := f.last(); last.auth != "Bearer owner" || last.method != "PUT" {
		t.Errorf("sent %+v", last)
	}
}

func TestCloseSavesAndStops(t *testing.T) {
	dir := t.TempDir()
	newProject(t, dir, "my-project")
	f := newFakeEmulator(t)
	f.data["my-project"] = `{"last":"write"}`
	rt := &stubRuntime{}
	s := openAt(t, dir, f.addr(), Options{Runtime: rt, DefaultProject: "my-project", ExportDelay: time.Hour})
	s.tracker.touch("my-project", true) // written, and not yet due

	s.Close()

	if got := readFile(t, filepath.Join(dir, "projects/my-project/database/my-project.json")); got != `{"last":"write"}` {
		t.Errorf("saved %q", got)
	}
	if len(rt.stopped) != 1 || !strings.HasPrefix(rt.stopped[0], "gcp-local-database-") {
		t.Errorf("stopped %v", rt.stopped)
	}
}
