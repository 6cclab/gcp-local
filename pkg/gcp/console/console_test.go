package console

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/local"
)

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
		json.NewEncoder(w).Encode(local.Health{Service: "storage", Status: "ok", PID: 4242})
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
func TestLocations(t *testing.T) {
	sum := Summary{}
	sum.Services.Rows = []serviceRow{{ID: "web", Location: "europe-west1"}}
	sum.Buckets.Rows = []bucketRow{{Name: "b", Location: "US-CENTRAL1"}, {Name: "c", Location: "EU"}}
	sum.Subs.Rows = []subRow{{Name: "projects/p/subscriptions/s", Push: "http://x/projects/p/locations/asia-east1/triggers/t"}, {Push: "projects/other/locations/us-east1/x"}}
	if got := Locations("p", sum); strings.Join(got, ",") != "asia-east1,europe-west1,us-central1" {
		t.Errorf("locations: %v", got)
	}
}
