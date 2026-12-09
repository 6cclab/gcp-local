package gcp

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

func firebaseStack(t *testing.T, slot int) (string, *stack) {
	t.Helper()
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("builds functions in Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	for _, tool := range []string{"firebase", "npm"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s isn't installed", tool)
		}
	}
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("../../../examples/gcp/firebase")); err != nil {
		t.Fatal(err)
	}
	npm := exec.Command("npm", "install", "--no-audit", "--no-fund")
	npm.Dir = filepath.Join(dir, "functions")
	if out, err := npm.CombinedOutput(); err != nil {
		t.Fatalf("npm install: %v\n%s", err, out)
	}

	s := newStack(t, slot)
	s.start()
	t.Cleanup(s.stop)
	return dir, s
}

// TestFirebaseDeploy deploys Hosting, rules, indexes and both function generations.
func TestFirebaseDeploy(t *testing.T) {
	dir, s := firebaseStack(t, 3)
	url := func(offset int, path string) string { return fmt.Sprintf("http://localhost:%d%s", s.base+offset, path) }
	post := func(u, body string) {
		t.Helper()
		req, err := http.NewRequest("POST", u, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer owner")
		res, err := http.DefaultClient.Do(req)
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
		req, err := http.NewRequest("GET", u, nil)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(req.URL.Hostname(), ".web.app.localhost") {
			// Some system resolvers only special-case the bare localhost name.
			req.Host = req.URL.Host
			req.URL.Host = "localhost:" + req.URL.Port()
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return string(b)
	}
	s.env = append(s.env, "FIREBASE_CLI_EXPERIMENTS=legacyRuntimeConfigCommands")
	firebase := func(args ...string) string {
		t.Helper()
		out, err := s.runIn(dir, append(append([]string{"firebase"}, args...), "--project", "my-project", "--non-interactive", "--debug")...)
		if err != nil {
			t.Fatalf("firebase %v: %v\n%s", args, err, out)
		}
		return out
	}
	deploy := func(targets string) {
		t.Helper()
		if out := firebase("deploy", "--only", targets); !strings.Contains(out, "Deploy complete!") {
			t.Fatalf("deploy did not complete:\n%s", out)
		}
	}

	// onUser needs the database, as on Google Cloud.
	post(url(7, "/v1/projects/my-project/databases?databaseId=(default)"), `{"locationId":"europe-west1","type":"FIRESTORE_NATIVE"}`)
	firebase("functions:config:set", "example.greeting=hello from config")
	if got := firebase("functions:config:get"); !strings.Contains(got, "hello from config") {
		t.Fatalf("Runtime Config: %s", got)
	}
	deploy("firestore:rules,firestore:indexes,storage,database,hosting,functions:hello,functions:legacy")
	host := fmt.Sprintf("http://my-project.web.app.localhost:%d", s.base)
	if got := get(host + "/"); !strings.Contains(got, "Firebase Hosting on gcp-local") {
		t.Errorf("Hosting: %q", got)
	}
	if got := get(host + "/api/hello?name=hosting"); got != "hello hosting" {
		t.Errorf("gen 2 rewrite: %q", got)
	}
	if got := get(host + "/api/legacy"); got != "legacy hello from config" {
		t.Errorf("gen 1 rewrite: %q", got)
	}
	documents := url(7, "/v1/projects/my-project/databases/(default)/documents/users")
	res, err := http.Post(documents+"?documentId=denied", "application/json", strings.NewReader(`{"fields":{"name":{"stringValue":"Denied"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("unauthenticated Firestore write: %d %s", res.StatusCode, b)
	}
	if got := get(url(7, "/v1/projects/my-project/databases/(default)/collectionGroups/users/indexes")); !strings.Contains(got, "created") {
		t.Errorf("deployed index: %s", got)
	}
	if got := get(url(7, "/v1/projects/my-project/databases/(default)/collectionGroups/users/fields/notes")); !strings.Contains(got, `"indexConfig"`) {
		t.Errorf("deployed field override: %s", got)
	}
	if got := get(url(0, "/firebaserules/v1/projects/my-project/releases/firebase.storage/my-project.firebasestorage.app")); !strings.Contains(got, `"rulesetName"`) {
		t.Errorf("deployed storage rules: %s", got)
	}
	if got := get(url(0, "/firebase_database_rules/.settings/rules.json?ns=my-project")); !strings.Contains(got, `".write":false`) {
		t.Errorf("deployed Realtime Database rules: %s", got)
	}
	if got := get(url(3, "/my-project/europe-west1/hello?name=you")); got != "hello you" {
		t.Errorf("hello: %q", got)
	}

	firebase("ext:install", "example/ping@1.0.0")
	if got := firebase("ext:list"); !strings.Contains(got, "example/ping") {
		t.Errorf("installed extension: %s", got)
	}
}

// TestFirebaseDeployEvents checks delivery to the example's second-generation event functions.
func TestFirebaseDeployEvents(t *testing.T) {
	dir, s := firebaseStack(t, 1)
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
		out, err := s.runIn(dir, "firebase", "deploy", "--only", "functions:hello,functions:onOrder,functions:nightly,functions:onUser", "--project", "my-project", "--non-interactive")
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
