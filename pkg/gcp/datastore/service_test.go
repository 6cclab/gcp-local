package datastore

// These tests run the service with a fake emulator, served by the fake
// container runtime: it answers the emulator's own API (export, import) and
// a small part of Datastore's gRPC and REST API, enough for the real client
// library to pass through the proxy. The real emulator is tested by
// docker_test.go with STACKYARD_DOCKER_TESTS=1.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/datastore"
	"cloud.google.com/go/datastore/apiv1/datastorepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

// fakeEmulator keeps entities in memory and records what gcp-local asks
// of it.
type fakeEmulator struct {
	mu       sync.Mutex
	entities map[string]*datastorepb.Entity // by key, as text
	imports  []string                       // export metadata paths, in the container
	noMount  bool                           // act as if Docker didn't share the state directory
	datastorepb.UnimplementedDatastoreServer
}

func newFakeEmulator() *fakeEmulator {
	return &fakeEmulator{entities: map[string]*datastorepb.Entity{}}
}

func (f *fakeEmulator) Commit(_ context.Context, r *datastorepb.CommitRequest) (*datastorepb.CommitResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	res := &datastorepb.CommitResponse{}
	for _, m := range r.Mutations {
		if e := m.GetUpsert(); e != nil {
			f.entities[r.ProjectId+"/"+e.Key.String()] = e
		}
		res.MutationResults = append(res.MutationResults, &datastorepb.MutationResult{})
	}
	return res, nil
}

func (f *fakeEmulator) Lookup(_ context.Context, r *datastorepb.LookupRequest) (*datastorepb.LookupResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	res := &datastorepb.LookupResponse{}
	for _, k := range r.Keys {
		if e := f.entities[r.ProjectId+"/"+k.String()]; e != nil {
			res.Found = append(res.Found, &datastorepb.EntityResult{Entity: e})
		} else {
			res.Missing = append(res.Missing, &datastorepb.EntityResult{Entity: &datastorepb.Entity{Key: k}})
		}
	}
	return res, nil
}

// handler serves one fake emulator container.
func (f *fakeEmulator) handler(c containers.Container) http.Handler {
	hostState := ""
	for host, inside := range c.Mounts {
		if inside == stateMount {
			hostState = host
		}
	}
	g := grpc.NewServer()
	datastorepb.RegisterDatastoreServer(g, f)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			g.ServeHTTP(w, r)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		path := r.URL.Path
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case path == "/" && r.Method == http.MethodGet:
			io.WriteString(w, "Ok")
		case (strings.HasSuffix(path, ":export") || strings.HasSuffix(path, ":import")) && body["database"] != "projects/"+projectOf(strings.TrimPrefix(path, "/emulator/v1/"))+"/databases/":
			// As the emulator: Datastore mode names the default database with a trailing slash.
			http.Error(w, `{"error":{"message":"invalid database"}}`, http.StatusBadRequest)
		case strings.HasSuffix(path, ":export"):
			dir, _ := body["export_directory"].(string)
			name, _ := body["export_name"].(string)
			if f.noMount {
				return // written inside the container only
			}
			out := filepath.Join(hostState, strings.TrimPrefix(dir, stateMount), name)
			os.MkdirAll(out, 0o755)
			os.WriteFile(filepath.Join(out, name+".overall_export_metadata"), []byte(body["database"].(string)), 0o644)
			io.WriteString(w, "{}")
		case strings.HasSuffix(path, ":import"):
			f.imports = append(f.imports, body["export_directory"].(string))
			io.WriteString(w, "{}")
		case strings.HasSuffix(path, ":lookup"):
			io.WriteString(w, `{"missing":[{}]}`)
		case strings.HasSuffix(path, ":runQuery"): // the console's kinds
			io.WriteString(w, `{"batch":{"entityResults":[{"entity":{"key":{"path":[{"kind":"__kind__","name":"Task"}]}}},{"entity":{"key":{"path":[{"kind":"__kind__","name":"__Stat_Total__"}]}}}]}}`)
		default:
			http.Error(w, "not faked: "+r.Method+" "+path, http.StatusNotImplemented)
		}
	})
}

type env struct {
	t   *testing.T
	dir string
	svc *Service
	emu *fakeEmulator
	rt  *containerstest.Runtime
	srv *httptest.Server
}

// open starts the service on dir with a fresh fake emulator (an emulator
// keeps nothing across restarts).
func open(t *testing.T, dir string, edit ...func(*fakeEmulator)) *env {
	t.Helper()
	emu := newFakeEmulator()
	for _, e := range edit {
		e(emu)
	}
	rt := containerstest.New()
	rt.Handler = emu.handler
	svc, err := Open(dir, Options{Runtime: rt, ExportDelay: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	h, err := svc.Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	e := &env{t, dir, svc, emu, rt, srv}
	t.Cleanup(e.close)
	return e
}

func (e *env) close() {
	if e.svc != nil {
		e.svc.Close()
		e.srv.Close()
		e.svc = nil
	}
}

func (e *env) client(project string) *datastore.Client {
	e.t.Helper()
	e.t.Setenv("DATASTORE_EMULATOR_HOST", strings.TrimPrefix(e.srv.URL, "http://"))
	c, err := datastore.NewClient(context.Background(), project)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { c.Close() })
	return c
}

type task struct {
	Title string
	Done  bool
}

// Data written through gcp-local is exported, and loaded into the next
// emulator.
func TestProxyAndPersistence(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	e := open(t, dir)
	c := e.client("my-project")
	key := datastore.NameKey("Task", "t1", nil)
	if _, err := c.Put(ctx, key, &task{Title: "write tests"}); err != nil {
		t.Fatal(err)
	}
	var got task
	if err := c.Get(ctx, key, &got); err != nil || got.Title != "write tests" {
		t.Fatalf("read back: %+v %v", got, err)
	}
	// REST reaches the emulator too.
	res, err := http.Post(e.srv.URL+"/v1/projects/my-project:lookup", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Errorf("REST lookup: %d", res.StatusCode)
	}
	// A project that only reads leaves nothing to save.
	var other task
	if err := e.client("other-project").Get(ctx, datastore.NameKey("Task", "x", nil), &other); err != datastore.ErrNoSuchEntity {
		t.Errorf("missing entity: %v", err)
	}

	e.svc.exportAll(true)
	meta := e.svc.latestExport("my-project")
	if !strings.HasPrefix(meta, filepath.Join("projects", "my-project", "datastore", "export-")) {
		t.Fatalf("export: %q", meta)
	}
	if e.svc.latestExport("other-project") != "" {
		t.Error("a read exported a project")
	}
	// The emulator runs in Datastore mode, with the state directory mounted.
	e.rt.Mu.Lock()
	started := e.rt.Started
	e.rt.Mu.Unlock()
	if len(started) != 1 || !strings.Contains(strings.Join(started[0].Args, " "), "--database-mode=datastore-mode") || started[0].Mounts[dir] != stateMount {
		t.Errorf("emulator container: %+v", started)
	}
	// A second export replaces the first.
	time.Sleep(time.Microsecond) // export names are timestamps; make the next one differ
	e.svc.exportAll(false)
	entries, _ := os.ReadDir(filepath.Join(dir, "projects", "my-project", "datastore"))
	if len(entries) != 1 {
		t.Errorf("exports kept: %v", entries)
	}
	e.close()

	e = open(t, dir)
	if _, err := e.svc.wait(ctx); err != nil {
		t.Fatal(err)
	}
	want := stateMount + "/" + filepath.ToSlash(e.svc.latestExport("my-project"))
	e.emu.mu.Lock()
	imports := e.emu.imports
	e.emu.mu.Unlock()
	if len(imports) != 1 || imports[0] != want {
		t.Errorf("imports after restart: %v, want [%s]", imports, want)
	}
}

// Stopping saves what the delay hadn't yet.
func TestCloseSavesWrites(t *testing.T) {
	dir := t.TempDir()
	e := open(t, dir)
	if _, err := e.client("my-project").Put(context.Background(), datastore.NameKey("Task", "t1", nil), &task{Title: "x"}); err != nil {
		t.Fatal(err)
	}
	svc := e.svc
	e.close()
	if svc.latestExport("my-project") == "" {
		t.Error("Close didn't save the written project")
	}
}

func TestLazyStart(t *testing.T) {
	e := open(t, t.TempDir())
	sum, err := e.svc.Summary(context.Background(), "my-project")
	if err != nil || sum.State != StateNotStarted {
		t.Errorf("before any request: %+v %v", sum, err)
	}
	e.rt.Mu.Lock()
	n := len(e.rt.Started)
	e.rt.Mu.Unlock()
	if n != 0 {
		t.Errorf("containers started before a request: %d", n)
	}
	if _, err := e.client("my-project").Put(context.Background(), datastore.NameKey("Task", "t1", nil), &task{}); err != nil {
		t.Fatal(err)
	}
	sum, _ = e.svc.Summary(context.Background(), "my-project")
	if sum.State != StateRunning || strings.Join(sum.Kinds, ",") != "Task" { // __Stat_Total__ isn't the user's
		t.Errorf("summary: %+v", sum)
	}
}

func TestStartFailures(t *testing.T) {
	ctx := context.Background()
	// Docker didn't share the state directory: saying so beats losing data.
	e := open(t, t.TempDir(), func(f *fakeEmulator) { f.noMount = true })
	_, err := e.client("my-project").Put(ctx, datastore.NameKey("Task", "t1", nil), &task{})
	if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "file sharing") {
		t.Errorf("unshared folder: %v", err)
	}
	res, err := http.Post(e.srv.URL+"/v1/projects/p:lookup", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 503 || !strings.Contains(string(body), "file sharing") {
		t.Errorf("REST request while broken: %d %s", res.StatusCode, body)
	}
	if sum, _ := e.svc.Summary(ctx, "my-project"); sum.State != StateFailed || sum.Error == "" {
		t.Errorf("summary: %+v", sum)
	}

	// No container runtime at all.
	svc, err := Open(t.TempDir(), Options{ExportDelay: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	if _, err := svc.wait(ctx); err == nil || !strings.Contains(err.Error(), "no container runtime") {
		t.Errorf("no runtime: %v", err)
	}
}

func TestRequestProject(t *testing.T) {
	grpcReq := func(method string, headers map[string]string) *http.Request {
		r := httptest.NewRequest("POST", "/google.datastore.v1.Datastore/"+method, nil)
		r.ProtoMajor = 2
		r.Header.Set("Content-Type", "application/grpc")
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		return r
	}
	for _, tc := range []struct {
		name    string
		req     *http.Request
		project string
		write   bool
	}{
		{"gRPC commit by prefix", grpcReq("Commit", map[string]string{"google-cloud-resource-prefix": "projects/p-one"}), "p-one", true},
		{"gRPC lookup by params", grpcReq("Lookup", map[string]string{"x-goog-request-params": "project_id=p-two"}), "p-two", false},
		{"gRPC without a project", grpcReq("Lookup", nil), "", false},
		{"REST commit", httptest.NewRequest("POST", "/v1/projects/p-three:commit", nil), "p-three", true},
		{"REST runQuery", httptest.NewRequest("POST", "/v1/projects/p-four:runQuery", nil), "p-four", false},
		{"REST allocateIds", httptest.NewRequest("POST", "/v1/projects/p-five:allocateIds", nil), "p-five", true},
		{"emulator call", httptest.NewRequest("GET", "/", nil), "", false},
	} {
		p, w := requestProject(tc.req)
		if p != tc.project || w != tc.write {
			t.Errorf("%s: got %q write=%v, want %q write=%v", tc.name, p, w, tc.project, tc.write)
		}
	}
}
