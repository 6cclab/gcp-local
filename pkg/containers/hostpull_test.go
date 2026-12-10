package containers

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

func TestLoopbackTag(t *testing.T) {
	for image, want := range map[string]bool{
		"localhost:11013/p/repo/api:latest":                    true,
		"localhost:11013/p/repo/api":                           true, // latest
		"127.0.0.1:5000/app:v1":                                true,
		"[::1]:5000/app:v1":                                    true,
		"us-central1-docker.pkg.dev/p/r/i:tag":                 false,
		"busybox:stable":                                       false,
		"10.0.0.5:5000/app:v1":                                 false,
		"localhost:5000/app@sha256:" + strings.Repeat("a", 64): false, // docker load restores tags only
	} {
		if _, got := loopbackTag(image); got != want {
			t.Errorf("loopbackTag(%q) = %v, want %v", image, got, want)
		}
	}
}

// An image on a registry on this machine's loopback is fetched here, for the
// daemon's platform, and piped into docker load: a daemon in a VM can't reach
// the registry itself.
func TestPullLoadsALoopbackImageFromTheHost(t *testing.T) {
	reg := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	defer reg.Close()
	ref := strings.TrimPrefix(reg.URL, "http://") + "/p/repo/api:latest"
	tag, err := name.NewTag(ref, name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	// An index with an amd64 and an arm64 image: the daemon's (arm64) is the one loaded.
	amd, arm := platformImage(t, "amd64"), platformImage(t, "arm64")
	index := mutate.AppendManifests(mutate.IndexMediaType(emptyIndex(t), "application/vnd.oci.image.index.v1+json"),
		mutate.IndexAddendum{Add: amd, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}}},
		mutate.IndexAddendum{Add: arm, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "arm64"}}},
	)
	if err := remote.WriteIndex(tag, index); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	script := `#!/bin/sh
case "$1" in
info) echo 29.0.0 ;;
image) exit 1 ;;
version) echo linux/arm64 ;;
load) cat > "` + dir + `/loaded.tar"; echo "Loaded image: $ref" ;;
pull) echo "pull must not run" >&2; exit 1 ;;
esac
`
	bin := filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d := &Docker{Binary: bin}
	var out bytes.Buffer
	if err := d.Pull(context.Background(), ref, &out); err != nil {
		t.Fatalf("Pull: %v\n%s", err, out.String())
	}

	loaded, err := tarball.ImageFromPath(filepath.Join(dir, "loaded.tar"), &tag)
	if err != nil {
		t.Fatalf("docker load didn't get an image tagged %s: %v", tag, err)
	}
	got, _ := loaded.Digest()
	want, _ := arm.Digest()
	if got != want {
		t.Errorf("loaded image %s, want the arm64 one %s", got, want)
	}
}

func platformImage(t *testing.T, arch string) v1.Image {
	t.Helper()
	img, err := random.Image(64, 1)
	if err != nil {
		t.Fatal(err)
	}
	cf, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	cf = cf.DeepCopy()
	cf.OS, cf.Architecture = "linux", arch
	img, err = mutate.ConfigFile(img, cf)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func emptyIndex(t *testing.T) v1.ImageIndex {
	t.Helper()
	idx, err := random.Index(0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return idx
}
