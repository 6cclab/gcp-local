package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestFirebaseDeploy deploys examples/gcp/firebase with the Firebase CLI through
// `gcp-local firebase`, sets each function off, and redeploys a change.
func TestFirebaseDeploy(t *testing.T) {
	if os.Getenv("GCP_LOCAL_DOCKER_TESTS") != "1" {
		t.Skip("builds functions in Docker: set GCP_LOCAL_DOCKER_TESTS=1")
	}
	for _, tool := range []string{"firebase", "npm"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s isn't installed", tool)
		}
	}
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("../../examples/gcp/firebase")); err != nil {
		t.Fatal(err)
	}
	npm := exec.Command("npm", "install", "--no-audit", "--no-fund")
	npm.Dir = filepath.Join(dir, "functions")
	if out, err := npm.CombinedOutput(); err != nil {
		t.Fatalf("npm install: %v\n%s", err, out)
	}

	s := newStack(t, 1)
	s.start()
	defer s.stop()
	url := func(offset int, path string) string { return fmt.Sprintf("http://localhost:%d%s", s.base+offset, path) }
	post := func(u, body string) {
		t.Helper()
		res, err := http.Post(u, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("POST %s: %d %s", u, res.StatusCode, b)
		}
	}
	get := func(u string) string {
		t.Helper()
		res, err := http.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return string(b)
	}
	deploy := func() {
		t.Helper()
		out, err := s.runIn(dir, "firebase", "deploy", "--only", "functions", "--project", "my-project", "--non-interactive")
		if err != nil || !strings.Contains(out, "Deploy complete!") {
			t.Fatalf("deploy: %v\n%s", err, out)
		}
	}

	// onUser needs the database, as on Google Cloud.
	post(url(7, "/v1/projects/my-project/databases?databaseId=(default)"), `{"locationId":"europe-west1","type":"FIRESTORE_NATIVE"}`)
	deploy()
	if got := get(url(3, "/my-project/europe-west1/hello?name=you")); got != "hello you" {
		t.Errorf("hello: %q", got)
	}

	post(url(2, "/v1/projects/my-project/topics/orders:publish"),
		`{"messages":[{"data":"`+base64.StdEncoding.EncodeToString([]byte(`{"id":42}`))+`"}]}`)
	post(url(7, "/v1/projects/my-project/databases/(default)/documents/users?documentId=ana"), `{"fields":{"name":{"stringValue":"Ana"}}}`)
	post(url(10, "/v1/projects/my-project/locations/europe-west1/jobs/firebase-schedule-nightly-europe-west1:run"), `{}`)
	for _, want := range []string{"order 42", "new user ana", "nightly report"} {
		waitForLog(t, url(14, "/v2/entries:list"), want)
	}

	// A change to the source is deployed as an update.
	index := filepath.Join(dir, "functions", "index.js")
	src, _ := os.ReadFile(index)
	os.WriteFile(index, []byte(strings.Replace(string(src), "`hello ${", "`hi ${", 1)), 0o644)
	deploy()
	if got := get(url(3, "/my-project/europe-west1/hello?name=you")); got != "hi you" {
		t.Errorf("after the update: %q", got)
	}
}

// waitForLog waits for a log entry whose message contains want. Delivery
// is asynchronous (a container starts on the first event), so it asks
// again until a generous backstop.
func waitForLog(t *testing.T, listURL, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for {
		res, err := http.Post(listURL, "application/json", strings.NewReader(`{"resourceNames":["projects/my-project"],"pageSize":500}`))
		if err != nil {
			t.Fatal(err)
		}
		var page struct {
			Entries []struct {
				TextPayload string         `json:"textPayload"`
				JSONPayload map[string]any `json:"jsonPayload"`
			}
		}
		json.NewDecoder(res.Body).Decode(&page)
		res.Body.Close()
		for _, e := range page.Entries {
			if msg, _ := e.JSONPayload["message"].(string); strings.Contains(msg, want) || strings.Contains(e.TextPayload, want) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no log entry with %q", want)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
