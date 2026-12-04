package artifactregistry

import (
	"strings"
	"testing"
)

func TestParseRegistryPath(t *testing.T) {
	d := "sha256:" + strings.Repeat("a", 64)
	for _, c := range []struct {
		path string
		want registryPath
		ok   bool
	}{
		{"/v2/my-project/docker/app/manifests/latest", registryPath{"my-project", "docker", "app", "manifests", "latest"}, true},
		{"/v2/my-project/docker/team/api/manifests/" + d, registryPath{"my-project", "docker", "team/api", "manifests", d}, true},
		{"/v2/my-project/docker/app/blobs/" + d, registryPath{"my-project", "docker", "app", "blobs", d}, true},
		{"/v2/my-project/docker/app/blobs/uploads/", registryPath{"my-project", "docker", "app", "uploads", ""}, true},
		{"/v2/my-project/docker/app/blobs/uploads/0f8e", registryPath{"my-project", "docker", "app", "uploads", "0f8e"}, true},
		{"/v2/my-project/docker/app/tags/list", registryPath{"my-project", "docker", "app", "tags", ""}, true},
		// An image named like a route keyword still parses by the last one.
		{"/v2/my-project/docker/blobs/manifests/v1", registryPath{"my-project", "docker", "blobs", "manifests", "v1"}, true},
		{"/v2/my-project/docker/manifests/latest", registryPath{}, false}, // no image
		{"/v2/my-project/docker/App/manifests/latest", registryPath{}, false},
		{"/v2/My-Project/docker/app/manifests/latest", registryPath{}, false},
		{"/v2/my-project/docker/app/other", registryPath{}, false},
	} {
		got, ok := parseRegistryPath(c.path)
		if ok != c.ok || got != c.want {
			t.Errorf("%s: %+v %v, want %+v %v", c.path, got, ok, c.want, c.ok)
		}
	}
}

func TestParseManifest(t *testing.T) {
	d := "sha256:" + strings.Repeat("b", 64)
	image := `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"digest":"` + d + `","size":10},"layers":[{"digest":"` + d + `","size":5}]}`
	m, mt, err := parseManifest([]byte(image), "")
	if err != nil || mt != ociManifest || len(m.blobs()) != 2 {
		t.Fatalf("image: %v %s %v", m, mt, err)
	}
	// The Content-Type it's pushed with wins, parameters aside.
	if _, mt, _ := parseManifest([]byte(image), dockerManifest+"; charset=utf-8"); mt != dockerManifest {
		t.Errorf("content type: %s", mt)
	}
	index := `{"schemaVersion":2,"manifests":[{"digest":"` + d + `","size":100}]}`
	if m, mt, err := parseManifest([]byte(index), ""); err != nil || mt != ociIndex || !isIndex(mt) || len(m.blobs()) != 0 {
		t.Errorf("index: %v %s %v", m, mt, err)
	}
	for _, bad := range []struct{ body, ct string }{
		{`not json`, ""},
		{`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`, ""}, // no config
		{`{"schemaVersion":2,"config":{"digest":"` + d + `"},"layers":[{"digest":"md5:x"}]}`, ""},
		{`{"schemaVersion":1}`, "application/vnd.docker.distribution.manifest.v1+prettyjws"},
	} {
		if _, _, err := parseManifest([]byte(bad.body), bad.ct); err == nil {
			t.Errorf("accepted %s", bad.body)
		}
	}
}

func TestNames(t *testing.T) {
	if got := LocalImage("europe-west1-docker.pkg.dev/my-project/docker/app:v1", "localhost:9012"); got != "localhost:9012/my-project/docker/app:v1" {
		t.Errorf("Artifact Registry image: %s", got)
	}
	if got := LocalImage("us-docker.pkg.dev/my-project/docker/team/api@sha256:abc", "localhost:9012"); got != "localhost:9012/my-project/docker/team/api@sha256:abc" {
		t.Errorf("multi-region: %s", got)
	}
	for _, other := range []string{"nginx:1.27", "gcr.io/my-project/app", "ghcr.io/x/y:1", "europe-west1-npm.pkg.dev/p/r/x"} {
		if got := LocalImage(other, "localhost:9012"); got != other {
			t.Errorf("%s mapped to %s", other, got)
		}
	}
	if packageID("team/api") != "team%2Fapi" {
		t.Error("package ID")
	}
	for _, in := range []string{"team%2Fapi", "team/api"} {
		if got, err := imageOf(in); err != nil || got != "team/api" {
			t.Errorf("imageOf(%s): %s %v", in, got, err)
		}
	}
	d := "sha256:" + strings.Repeat("c", 64)
	if img, dig, err := splitDockerImage("team%2Fapi@" + d); err != nil || img != "team/api" || dig != d {
		t.Errorf("docker image: %s %s %v", img, dig, err)
	}
	if _, _, err := splitDockerImage("api:latest"); err == nil {
		t.Error("accepted a tag as a Docker image name")
	}
}
