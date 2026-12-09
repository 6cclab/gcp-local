package console

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"gcp-local/pkg/local"
)

// Both consoles serve the app's files under /_console/, and their own
// pages under their prefix; / goes to the console only where asked.
func TestMount(t *testing.T) {
	ui := fstest.MapFS{"index.html": {Data: []byte("<div id=root>")}, "assets/app-1a2b.js": {Data: []byte("js")}}
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "app "+r.URL.Path) })
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "next "+r.URL.Path) })
	for _, root := range []bool{true, false} {
		h := Mount("/_x-local/", app, next, ui, root)
		do := func(path string) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
			return rec
		}
		if got := do("/_x-local/api/v1/x").Body.String(); got != "app /_x-local/api/v1/x" {
			t.Errorf("the console's own paths: %q", got)
		}
		asset := do("/_console/assets/app-1a2b.js")
		if asset.Body.String() != "js" || !strings.Contains(asset.Header().Get("Cache-Control"), "immutable") {
			t.Errorf("asset: %q %v", asset.Body, asset.Header())
		}
		if got := do("/_console/").Body.String(); got != "<div id=root>" {
			t.Errorf("the page: %q", got)
		}
		rec := do("/")
		if root && rec.Code != http.StatusFound || !root && rec.Body.String() != "next /" {
			t.Errorf("/ with root=%v: %d %q", root, rec.Code, rec.Body)
		}
	}
}

// The picker lists both clouds: this one as running at the address the
// request used, the other by its run state, and only when its health
// endpoint answers with the recorded pid. A cloud that isn't running and
// isn't installed is left out.
func TestClouds(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_aws-local/api/v1/accounts" {
			w.Write([]byte(`{"accounts":["000000000000"],"defaultAccount":"000000000000","defaultRegion":"us-east-1"}`))
			return
		}
		json.NewEncoder(w).Encode(local.Health{Service: "edge", Status: "ok", PID: 77})
	}))
	defer up.Close()
	state := func(rs *local.RunState) func() (*local.RunState, error) {
		return func() (*local.RunState, error) { return rs, nil }
	}
	run := func(other func() (*local.RunState, error), installed ...string) []Cloud {
		known := []Cloud{
			{Name: "gcp", Title: "GCP", Command: "gcp-local start", Prefix: "/_gcp-local/", scopes: "projects", state: state(nil), service: "gateway", health: "/health"},
			{Name: "aws", Title: "AWS", Command: "aws-local start", Prefix: "/_aws-local/", scopes: "accounts", state: other, service: "edge", health: "/health"},
		}
		self := func() (any, error) {
			return map[string]any{"projects": []string{"my-project"}, "default": "my-project"}, nil
		}
		onPath := func(command string) bool { return slices.Contains(installed, command) }
		return (&Clouds{Self: "gcp", SelfScopes: self, known: known, installed: onPath}).List(context.Background(), "http", "localhost:9000")
	}
	rs := &local.RunState{PID: 77, Services: []local.RunningService{{Name: "edge", URL: up.URL}}}

	got := run(state(rs))
	if g, a := got[0], got[1]; !g.Current || !g.Running || g.URL != "http://localhost:9000/_gcp-local/" || a.Current || !a.Running || a.URL != up.URL+"/_aws-local/" || a.Command != "aws-local start" {
		t.Errorf("both running: %+v", got)
	}
	// Each running cloud says where its console can open: this one from its
	// own state, the other from its console's API.
	if g, a := string(got[0].Scopes), string(got[1].Scopes); g != `{"default":"my-project","projects":["my-project"]}` || a != `{"accounts":["000000000000"],"defaultAccount":"000000000000","defaultRegion":"us-east-1"}` {
		t.Errorf("scopes: gcp %s, aws %s", g, a)
	}
	stale := &local.RunState{PID: 78, Services: rs.Services} // another process has the port, or the pid was reused
	for name, other := range map[string]func() (*local.RunState, error){
		"no run state":  state(nil),
		"a stale pid":   state(stale),
		"unreadable":    func() (*local.RunState, error) { return nil, errors.New("unreadable") },
		"nothing there": state(&local.RunState{PID: 77, Services: []local.RunningService{{Name: "edge", URL: "http://127.0.0.1:1"}}}),
	} {
		if a := run(other, "aws-local")[1]; a.Running || a.URL != "" || a.Command != "aws-local start" || a.Scopes != nil {
			t.Errorf("%s: %+v", name, a)
		}
		// Not running and not installed: only this cloud is listed, since
		// "aws-local start" wouldn't work.
		if got := run(other); len(got) != 1 || got[0].Name != "gcp" {
			t.Errorf("%s, aws-local not installed: %+v", name, got)
		}
	}
	// Running but not on PATH (started from a build directory): listed.
	if got := run(state(rs)); len(got) != 2 || !got[1].Running {
		t.Errorf("running, not on PATH: %+v", got)
	}
}
