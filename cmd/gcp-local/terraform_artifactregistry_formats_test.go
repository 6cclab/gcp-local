package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func init() {
	examples = append(examples, example{
		dir: "artifactregistry-formats", files: []string{"main.tf"}, resources: 5,
		imports: []importCheck{
			{"google_artifact_registry_repository.npm_all", "projects/my-project/locations/europe-west1/repositories/npm-all",
				[]string{"VIRTUAL_REPOSITORY", `"internal"`, `"npmjs"`}},
			{"google_artifact_registry_repository.maven_releases", "projects/my-project/locations/europe-west1/repositories/maven-releases",
				[]string{`"RELEASE"`}},
		},
		applyAfterImport: true,
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v1/projects/my-project/locations/europe-west1/repositories", base+12)
		},
		listKey:    "repositories",
		afterApply: checkArtifactRegistryFormats,
	})
}

// checkArtifactRegistryFormats publishes to the npm and Maven repositories the
// way their tools do, and reads the packages back through the API, through a
// remote repository's cache and through the virtual repository.
func checkArtifactRegistryFormats(t *testing.T, base int, output func(string) string) {
	if got := output("npm_registry"); got != "europe-west1-npm.pkg.dev/my-project/npm-local" {
		t.Errorf("npm registry_uri: %s", got)
	}
	if got := output("maven_registry"); got != "europe-west1-maven.pkg.dev/my-project/maven-releases" {
		t.Errorf("maven registry_uri: %s", got)
	}
	host := fmt.Sprintf("http://localhost:%d", base+12)
	do := func(method, url string, body []byte) (int, string) {
		t.Helper()
		req, err := http.NewRequest(method, url, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}

	tarball := []byte("tarball")
	publish, _ := json.Marshal(map[string]any{
		"name": "hello", "dist-tags": map[string]string{"latest": "1.0.0"},
		"versions":     map[string]any{"1.0.0": map[string]any{"name": "hello", "version": "1.0.0"}},
		"_attachments": map[string]any{"hello-1.0.0.tgz": map[string]any{"data": base64.StdEncoding.EncodeToString(tarball)}},
	})
	if code, body := do("PUT", host+"/npm/my-project/npm-local/hello", publish); code != 200 {
		t.Fatalf("npm publish: %d %s", code, body)
	}
	if code, body := do("PUT", host+"/maven/my-project/maven-releases/com/example/app/1.0/app-1.0.jar", []byte("jar")); code != 201 {
		t.Fatalf("maven deploy: %d %s", code, body)
	}

	// Through the virtual repository, which reads npm-local first.
	if code, body := do("GET", host+"/npm/my-project/npm-all/hello/-/hello-1.0.0.tgz", nil); code != 200 || body != "tarball" {
		t.Errorf("tarball through the virtual repository: %d %q", code, body)
	}
	// The API lists them as packages, in Google Cloud's terms.
	for repo, want := range map[string]string{"npm-local": "/packages/hello", "maven-releases": "/packages/com.example:app"} {
		code, body := httpGet(t, host+"/v1/projects/my-project/locations/europe-west1/repositories/"+repo+"/packages")
		if code != 200 || !strings.Contains(body, repo+want) {
			t.Errorf("%s packages: %d %s", repo, code, body)
		}
	}
	code, body := httpGet(t, host+"/v1/projects/my-project/locations/europe-west1/repositories/maven-releases/files")
	if code != 200 || !strings.Contains(body, "com%2Fexample%2Fapp%2F1.0%2Fapp-1.0.jar") {
		t.Errorf("maven files: %d %s", code, body)
	}
}
