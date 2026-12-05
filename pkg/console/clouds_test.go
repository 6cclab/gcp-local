package console

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"gcp-local/pkg/gcplocal"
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
// endpoint answers with the recorded pid.
func TestClouds(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(gcplocal.Health{Service: "edge", Status: "ok", PID: 77})
	}))
	defer up.Close()
	state := func(rs *gcplocal.RunState) func() (*gcplocal.RunState, error) {
		return func() (*gcplocal.RunState, error) { return rs, nil }
	}
	run := func(other func() (*gcplocal.RunState, error)) []Cloud {
		known := []Cloud{
			{Name: "gcp", Title: "GCP", Command: "gcp-local start", Prefix: "/_gcp-local/", state: state(nil), service: "gateway", health: "/health"},
			{Name: "aws", Title: "AWS", Command: "aws-local start", Prefix: "/_aws-local/", state: other, service: "edge", health: "/health"},
		}
		return (&Clouds{Self: "gcp", known: known}).List(context.Background(), "http", "localhost:9000")
	}
	rs := &gcplocal.RunState{PID: 77, Services: []gcplocal.RunningService{{Name: "edge", URL: up.URL}}}

	got := run(state(rs))
	if g, a := got[0], got[1]; !g.Current || !g.Running || g.URL != "http://localhost:9000/_gcp-local/" || a.Current || !a.Running || a.URL != up.URL+"/_aws-local/" || a.Command != "aws-local start" {
		t.Errorf("both running: %+v", got)
	}
	stale := &gcplocal.RunState{PID: 78, Services: rs.Services} // another process has the port, or the pid was reused
	for name, other := range map[string]func() (*gcplocal.RunState, error){
		"no run state":  state(nil),
		"a stale pid":   state(stale),
		"unreadable":    func() (*gcplocal.RunState, error) { return nil, errors.New("unreadable") },
		"nothing there": state(&gcplocal.RunState{PID: 77, Services: []gcplocal.RunningService{{Name: "edge", URL: "http://127.0.0.1:1"}}}),
	} {
		if a := run(other)[1]; a.Running || a.URL != "" || a.Command != "aws-local start" {
			t.Errorf("%s: %+v", name, a)
		}
	}
}
