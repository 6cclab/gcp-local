package console

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"gcp-local/pkg/containers"
	"gcp-local/pkg/gcplocal"
	"gcp-local/pkg/iac"
)

func TestTerraformState(t *testing.T) {
	home := t.TempDir()
	cfg := filepath.Join(t.TempDir(), "cfg")
	gone := filepath.Join(t.TempDir(), "gone")
	bad := filepath.Join(t.TempDir(), "bad")
	for _, d := range []string{cfg, bad} {
		os.MkdirAll(d, 0o755)
	}
	state := `{"version":4,"resources":[
	 {"mode":"managed","type":"google_pubsub_topic","name":"orders","instances":[{"attributes":{"id":"projects/p/topics/orders","name":"orders","labels":{"a":"b"},"message_retention_duration":"600s"}}]},
	 {"mode":"managed","type":"google_cloud_run_v2_service","name":"api","instances":[{"attributes":{"id":"projects/p/locations/l/services/api","template":[{"containers":[{"image":"img","env":[{"name":"MODE","value":"prod","value_source":[]},{"name":"TOKEN","value":"s3cret"}]}]}],"labels":{"team":"x","key":"s3cret-label"},"ingress":null},"sensitive_attributes":[[{"type":"get_attr","value":"template"},{"type":"index","value":{"value":0,"type":"number"}},{"type":"get_attr","value":"containers"},{"type":"index","value":{"value":0,"type":"number"}},{"type":"get_attr","value":"env"},{"type":"index","value":{"value":1,"type":"number"}},{"type":"get_attr","value":"value"}],[{"type":"get_attr","value":"labels"},{"type":"index","value":{"value":"key","type":"string"}}]]}]},
	 {"mode":"data","type":"google_project","name":"this","instances":[{"attributes":{"id":"p"}}]},
	 {"module":"module.db","mode":"managed","type":"google_sql_user","name":"app","instances":[{"index_key":"eu","attributes":{"id":"app","name":"app","password":"hunter2"},"sensitive_attributes":[[{"type":"get_attr","value":"password"}]]}]},
	 {"mode":"managed","type":"google_secret_manager_secret_version","name":"v","instances":[{"index_key":0,"attributes":{"id":"projects/p/secrets/s/versions/1","secret_data":"x"},"sensitive_attributes":[{"path":[{"type":"get_attr","value":"secret_data"}]}]}]}
	]}`
	os.WriteFile(filepath.Join(cfg, iac.StateFile), []byte(state), 0o644)
	os.WriteFile(filepath.Join(bad, iac.StateFile), []byte(`{"version":3}`), 0o644)
	for _, d := range []string{cfg, gone, bad, cfg} { // recorded once each, however often it runs
		if err := RecordTerraformDir(home, d); err != nil {
			t.Fatal(err)
		}
	}
	if dirs := readTerraformDirs(home); len(dirs) != 3 {
		t.Errorf("recorded dirs: %v", dirs)
	}
	rs, errs := ReadTerraform(home)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "state format 3 isn't supported") {
		t.Errorf("errors: %v", errs) // the directory without state is skipped
	}
	got := map[string]TerraformResource{}
	for _, r := range rs {
		got[r.Address] = r
	}
	if len(got) != 4 {
		t.Fatalf("resources: %+v", rs)
	}
	topic := got["google_pubsub_topic.orders"]
	if labels, _ := topic.Attributes["labels"].(map[string]any); topic.Attributes["id"] != "projects/p/topics/orders" || topic.Attributes["message_retention_duration"] != "600s" || labels["a"] != "b" {
		t.Errorf("topic: %+v", topic) // maps come through
	}
	// Nested blocks come through; a sensitive value is removed at its depth
	// (a list element becomes null, a map key goes), and the rest stays.
	api := got["google_cloud_run_v2_service.api"]
	data, _ := json.Marshal(api.Attributes)
	want := `{"id":"projects/p/locations/l/services/api","labels":{"team":"x"},"template":[{"containers":[{"env":[{"name":"MODE","value":"prod","value_source":[]},{"name":"TOKEN"}],"image":"img"}]}]}`
	if string(data) != want {
		t.Errorf("nested attributes:\n got %s\nwant %s", data, want)
	}
	if u, ok := got[`module.db.google_sql_user.app["eu"]`]; !ok || u.Attributes["password"] != nil || u.Attributes["name"] != "app" {
		t.Errorf("sensitive attribute, old path format: %+v", got)
	}
	if v, ok := got["google_secret_manager_secret_version.v[0]"]; !ok || v.Attributes["secret_data"] != nil {
		t.Errorf("sensitive attribute, new path format: %+v", got)
	}
}

func TestTildePath(t *testing.T) {
	home, _ := os.UserHomeDir()
	if got := tildePath(filepath.Join(home, "projects", "app")); got != filepath.Join("~", "projects", "app") {
		t.Errorf("in home: %s", got)
	}
	if got := tildePath("/opt/app"); got != "/opt/app" {
		t.Errorf("outside home: %s", got)
	}
}

func TestMetrics(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a"), make([]byte, 1000), 0o644)
	os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, "sub", "b"), make([]byte, 500), 0o644)
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	fail := false
	m := NewMetrics(dir, func(context.Context) ([]containers.Stat, error) {
		if fail {
			return nil, errors.New("docker isn't running")
		}
		return []containers.Stat{{Name: "a", MemoryMB: 100}, {Name: "b", MemoryMB: 50.5}}, nil
	}, func() time.Time { return now })

	ctx, cancel := context.WithCancel(context.Background())
	tick := make(chan time.Time)
	done := make(chan struct{})
	go func() { m.Run(ctx, tick); close(done) }()
	tick <- now // unbuffered: returns once Run has the tick, after its first sample
	cancel()
	<-done
	r := m.Report()
	if len(r.Samples) != 2 || r.Samples[1].Containers != 2 || r.Samples[1].MemoryMB != 150.5 || r.Samples[1].StateBytes != 1500 || len(r.Containers) != 2 {
		t.Fatalf("report: %+v", r)
	}

	fail = true
	m.Sample(context.Background())
	if r := m.Report(); r.DockerError != "docker isn't running" || len(r.Containers) != 0 || r.Samples[2].StateBytes != 1500 {
		t.Errorf("without Docker: %+v", r)
	}
	for range maxSamples + 5 {
		m.Sample(context.Background())
	}
	if n := len(m.Report().Samples); n != maxSamples {
		t.Errorf("kept %d samples, want %d", n, maxSamples)
	}
}

// The proxy hands a service exactly the path, query, method and body the
// app sent, with escaped segments kept escaped (an object named "a/b").
func TestProxy(t *testing.T) {
	var got struct{ method, path, raw, query, body, host string }
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.method, got.path, got.raw, got.query, got.body, got.host = r.Method, r.URL.Path, r.URL.EscapedPath(), r.URL.RawQuery, string(b), r.Host
		w.Header().Set("X-Local-Stack-Function-Status", "500")
		w.WriteHeader(201)
	}))
	defer svc.Close()
	c := &Console{URLs: map[string]string{"storage": svc.URL}}
	req := httptest.NewRequest("POST", "/_gcp-local/api/v1/proxy/storage/storage/v1/b/bk/o/a%2Fb.txt?alt=media&x=1", strings.NewReader("hi"))
	rec := httptest.NewRecorder()
	c.ServeHTTP(rec, req)
	if rec.Code != 201 || rec.Header().Get("X-Local-Stack-Function-Status") != "500" {
		t.Errorf("answer: %d %v", rec.Code, rec.Header())
	}
	if got.method != "POST" || got.path != "/storage/v1/b/bk/o/a/b.txt" || got.raw != "/storage/v1/b/bk/o/a%2Fb.txt" || got.query != "alt=media&x=1" || got.body != "hi" || got.host != strings.TrimPrefix(svc.URL, "http://") {
		t.Errorf("the service got %+v", got)
	}
	rec = httptest.NewRecorder()
	c.ServeHTTP(rec, httptest.NewRequest("GET", "/_gcp-local/api/v1/proxy/redis/v1/x", nil))
	if rec.Code != 404 || !strings.Contains(rec.Body.String(), `"message":"redis isn't running."`) {
		t.Errorf("a service that isn't running: %d %s", rec.Code, rec.Body)
	}
}

func TestConsoleAPI(t *testing.T) {
	dir := t.TempDir()
	db, err := gcplocal.OpenProjectDB(dir, "proj-b")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(gcplocal.Health{Service: "storage", Status: "ok", PID: 4242})
	}))
	defer healthy.Close()
	c := &Console{StateDir: dir, DefaultProject: "my-project", Home: t.TempDir(), URLs: map[string]string{"storage": healthy.URL, "pubsub": "http://127.0.0.1:1"},
		UI: fstest.MapFS{"index.html": {Data: []byte("<div id=root>")}, "assets/app-1a2b.js": {Data: []byte("js")}}}
	h := c.Mount(http.NotFoundHandler())

	code, body := get(t, h, "GET", "/_gcp-local/api/v1/services")
	if code != 200 || !strings.Contains(body, `{"name":"storage","url":"`+healthy.URL+`","status":"ok","pid":4242}`) || !strings.Contains(body, `{"name":"pubsub","url":"http://127.0.0.1:1","status":"not responding"}`) {
		t.Errorf("services: %d %s", code, body)
	}
	if strings.Index(body, "storage") > strings.Index(body, "pubsub") {
		t.Errorf("services out of port order: %s", body)
	}
	if code, body := get(t, h, "GET", "/_gcp-local/api/v1/projects"); code != 200 || strings.TrimSpace(body) != `{"default":"my-project","projects":["my-project","proj-b"]}` {
		t.Errorf("projects: %d %s", code, body)
	}
	if code, body := get(t, h, "GET", "/_gcp-local/api/v1/catalog"); code != 200 || !strings.Contains(body, `"name": "pubsub"`) {
		t.Errorf("catalog: %d", code)
	}
	if code, body := get(t, h, "GET", "/_gcp-local/api/v1/terraform"); code != 200 || strings.TrimSpace(body) != `{"errors":[],"resources":[]}` {
		t.Errorf("terraform with nothing recorded: %d %s", code, body)
	}
	if code, body := get(t, h, "GET", "/_gcp-local/api/v1/metrics"); code != 200 || !strings.Contains(body, `"samples":null`) {
		t.Errorf("metrics without a sampler: %d %s", code, body)
	}
	if code, body := get(t, h, "GET", "/_gcp-local/api/v1/nope"); code != 404 || !strings.Contains(body, `"code":404`) {
		t.Errorf("unknown endpoint: %d %s", code, body)
	}

	// The app: its files, and its page for every route it handles itself.
	if code, _ := get(t, h, "GET", "/"); code != http.StatusFound {
		t.Errorf("/ should redirect to the console: %d", code)
	}
	for _, path := range []string{"/_gcp-local/", "/_gcp-local/projects/my-project/pubsub/projects.topics/orders"} {
		if code, body := get(t, h, "GET", path); code != 200 || body != "<div id=root>" {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/_gcp-local/assets/app-1a2b.js", nil))
	if rec.Body.String() != "js" || !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Errorf("asset: %s %v", rec.Body, rec.Header())
	}
	if code, _ := get(t, h, "GET", "/storage/v1/b"); code != 404 {
		t.Errorf("other paths go on: %d", code)
	}
}

// The embedded build has the app's page.
func TestEmbeddedUI(t *testing.T) {
	data, err := fs.ReadFile(embeddedUI(), "index.html")
	if err != nil || !strings.Contains(string(data), `<div id="root">`) {
		t.Errorf("embedded index.html: %v %.100s", err, data)
	}
}

func TestLocations(t *testing.T) {
	sum := Summary{}
	sum.Services.Rows = []serviceRow{{ID: "web", Location: "europe-west1"}}
	sum.Buckets.Rows = []bucketRow{{Name: "b", Location: "US-CENTRAL1"}, {Name: "c", Location: "EU"}}
	sum.Subs.Rows = []subRow{{Name: "projects/p/subscriptions/s", Push: "http://x/projects/p/locations/asia-east1/triggers/t"}, {Push: "projects/other/locations/us-east1/x"}}
	if got := Locations("p", sum); strings.Join(got, ",") != "asia-east1,europe-west1,us-central1" {
		t.Errorf("locations: %v", got)
	}
}
