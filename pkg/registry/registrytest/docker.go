// Package registrytest provides Docker fixtures for registry integration tests.
package registrytest

import (
	"archive/tar"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Docker uses an isolated login config, with the current Docker daemon. It
// imports a scratch image so the test can run without a public registry.
func Docker(t testing.TB) *DockerClient {
	t.Helper()
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	env := os.Environ()
	if os.Getenv("DOCKER_HOST") == "" {
		out, err := exec.CommandContext(t.Context(), "docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}").CombinedOutput()
		if err != nil {
			t.Fatalf("docker context inspect: %v\n%s", err, out)
		}
		env = append(env, "DOCKER_HOST="+strings.TrimSpace(string(out)))
	}
	config := t.TempDir()
	// An auth entry keeps Docker from auto-selecting the host credential helper.
	if err := os.WriteFile(filepath.Join(config, "config.json"), []byte(`{"auths":{"localhost":{}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	env = append(env, "DOCKER_CONFIG="+config, "DOCKER_CONTEXT=")
	d := &DockerClient{t: t, env: env}
	d.Run(nil, "info", "--format", "{{.ServerVersion}}")
	return d
}

type DockerClient struct {
	t   testing.TB
	env []string
}

func (d *DockerClient) Run(input []byte, args ...string) string {
	d.t.Helper()
	cmd := exec.CommandContext(d.t.Context(), "docker", args...)
	cmd.Env = d.env
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		d.t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func (d *DockerClient) Import(ref string) {
	d.t.Helper()
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	data := []byte("scratch image for the registry integration test\n")
	if err := writer.WriteHeader(&tar.Header{Name: "fixture.txt", Mode: 0444, Size: int64(len(data))}); err != nil {
		d.t.Fatal(err)
	}
	if _, err := writer.Write(data); err != nil {
		d.t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		d.t.Fatal(err)
	}
	d.Run(archive.Bytes(), "import", "-", ref)
	d.t.Cleanup(func() {
		// t.Context is canceled before cleanup.
		cmd := exec.Command("docker", "image", "rm", ref)
		cmd.Env = d.env
		if out, err := cmd.CombinedOutput(); err != nil && !strings.Contains(string(out), "No such image") {
			d.t.Errorf("docker image rm %s: %v\n%s", ref, err, out)
		}
	})
}
