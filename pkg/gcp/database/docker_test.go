package database

// Against the real emulator in Docker: runs only with
// STACKYARD_DOCKER_TESTS=1. The first run downloads the emulator jar.

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/6cclab/stackyard/pkg/containers"
)

func TestDockerEmulator(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	dir := t.TempDir()
	newProject(t, dir, "my-project")
	const ns = "my-project"
	rules := []byte(`{"rules":{".read":true,".write":false}}`)

	start := func() (*Service, *httptest.Server) {
		svc, err := Open(dir, Options{
			Runtime: &containers.Docker{}, DefaultProject: "my-project", ExportDelay: time.Hour,
			// One download serves every run of the tests.
			CacheDir: filepath.Join(os.TempDir(), "gcp-local-database-test-cache"),
			Instances: func() []Instance {
				return []Instance{{Project: "my-project", Name: ns, Rules: rules}}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(svc.Handler())
		return svc, srv
	}
	svc, srv := start()
	defer func() { svc.Close(); srv.Close() }()

	owner := func(method, path, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer owner")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, strings.TrimSpace(string(b))
	}
	// Starting waits for the jar, the image and the emulator.
	if code, body := owner("PUT", "/msgs/m1.json?ns="+ns, `{"text":"hello"}`); code != 200 {
		t.Fatalf("write: %d %s", code, body)
	}
	if code, body := owner("GET", "/msgs/m1/text.json?ns="+ns, ""); code != 200 || body != `"hello"` {
		t.Fatalf("read: %d %s", code, body)
	}
	// The database can also be named by the Host.
	req, _ := http.NewRequest("GET", srv.URL+"/msgs/m1/text.json", nil)
	req.Host = ns + ".localhost"
	if res, err := http.DefaultClient.Do(req); err != nil {
		t.Fatal(err)
	} else {
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || strings.TrimSpace(string(b)) != `"hello"` {
			t.Errorf("read by Host: %d %s", res.StatusCode, b)
		}
	}

	// Rules from Instances apply: clients can read, and can't write, without
	// being the owner.
	if code, _ := owner("GET", "/msgs.json?ns="+ns, ""); code != 200 {
		t.Fatal("owner read failed")
	}
	req, _ = http.NewRequest("PUT", srv.URL+"/msgs/m2.json?ns="+ns, strings.NewReader(`{"text":"denied"}`))
	if res, err := http.DefaultClient.Do(req); err != nil {
		t.Fatal(err)
	} else {
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Errorf("a write the rules deny got %d", res.StatusCode)
		}
	}
	// Rules set while it runs apply too.
	open := []byte(`{"rules":{".read":true,".write":true}}`)
	if err := svc.SetRules(ns, open); err != nil {
		t.Fatal(err)
	}
	req, _ = http.NewRequest("PUT", srv.URL+"/msgs/m3.json?ns="+ns, strings.NewReader(`{"text":"allowed"}`))
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 200 {
		t.Fatalf("a write the new rules allow: %v %v", res, err)
	} else {
		res.Body.Close()
	}
	if err := svc.SetRules(ns, rules); err != nil {
		t.Fatal(err)
	}

	// Server-sent events: the initial value, then a change.
	sse, _ := http.NewRequest("GET", srv.URL+"/msgs.json?ns="+ns, nil)
	sse.Header.Set("Accept", "text/event-stream")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute) // backstop
	defer cancel()
	res, err := http.DefaultClient.Do(sse.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	lines := bufio.NewScanner(res.Body)
	waitFor := func(what string) {
		t.Helper()
		for lines.Scan() {
			if strings.Contains(lines.Text(), what) {
				return
			}
		}
		t.Fatalf("the stream ended before %q: %v", what, lines.Err())
	}
	waitFor(`"m1"`) // the first put holds what's there
	if code, body := owner("PUT", "/msgs/m4.json?ns="+ns, `{"text":"streamed"}`); code != 200 {
		t.Fatalf("write: %d %s", code, body)
	}
	waitFor("streamed")

	// The WebSocket the SDKs use: listen to a path, then see a write.
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/.ws?v=5&ns="+ns, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	if err := ws.WriteMessage(websocket.TextMessage, []byte(`{"t":"d","d":{"r":1,"a":"q","b":{"p":"/live","h":""}}}`)); err != nil {
		t.Fatal(err)
	}
	// Wait for the listen to be acknowledged, so the write comes after it.
	readUntil := func(what string) {
		t.Helper()
		for {
			ws.SetReadDeadline(time.Now().Add(2 * time.Minute)) // backstop
			_, msg, err := ws.ReadMessage()
			if err != nil {
				t.Fatalf("the socket ended before %q: %v", what, err)
			}
			if strings.Contains(string(msg), what) {
				return
			}
		}
	}
	readUntil(`"r":1`)
	if code, body := owner("PUT", "/live/x.json?ns="+ns, `"over-the-socket"`); code != 200 {
		t.Fatalf("write: %d %s", code, body)
	}
	readUntil("over-the-socket")
	ws.Close()

	// Restart: the data comes back, and so do the rules.
	svc.Close()
	srv.Close()
	svc, srv = start()
	if code, body := owner("GET", "/msgs/m1/text.json?ns="+ns, ""); code != 200 || body != `"hello"` {
		t.Fatalf("after restart: %d %s", code, body)
	}
	if code, body := owner("GET", "/msgs/m4/text.json?ns="+ns, ""); code != 200 || body != `"streamed"` {
		t.Fatalf("after restart: %d %s", code, body)
	}
	req, _ = http.NewRequest("PUT", srv.URL+"/msgs/m5.json?ns="+ns, strings.NewReader(`1`))
	if res, err := http.DefaultClient.Do(req); err != nil {
		t.Fatal(err)
	} else {
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Errorf("after restart a write the rules deny got %d", res.StatusCode)
		}
	}
}
