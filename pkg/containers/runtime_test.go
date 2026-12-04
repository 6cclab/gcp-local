package containers

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestContainerArgs(t *testing.T) {
	got := strings.Join(containerArgs(Container{Image: "app:1", Env: map[string]string{"B": "2", "A": "1"}, Labels: map[string]string{"k": "v"},
		Command: []string{"/bin/task", "--fast"}, Args: []string{"x"}, User: "1000:1000"}), " ")
	want := "--add-host host.docker.internal:host-gateway --user 1000:1000 --label k=v -e A=1 -e B=2 --entrypoint /bin/task app:1 --fast x"
	if got != want {
		t.Errorf("args:\n%s\nwant\n%s", got, want)
	}
}

// fakeDocker writes a docker command that runs containers as the test
// says: the image name is the exit code, "block" waits until the container
// is removed, and "broken" fails as docker itself does.
func fakeDocker(t *testing.T) (*Docker, string) {
	dir := t.TempDir()
	script := `#!/bin/sh
dir="` + dir + `"
case "$1" in
rm) touch "$dir/removed-$3"; exit 0 ;;
run)
  for last; do :; done
  case "$last" in
  block) echo started > "$dir/started"; while [ ! -e "$dir/removed-job" ]; do :; done; exit 137 ;;
  broken) echo "Unable to find image" >&2; exit 125 ;;
  *) echo "output of $last"; exit "$last" ;;
  esac ;;
esac
`
	bin := filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &Docker{Binary: bin}, dir
}

func TestDockerRun(t *testing.T) {
	d, dir := fakeDocker(t)
	ctx := context.Background()
	for _, code := range []string{"0", "3"} {
		var log bytes.Buffer
		got, err := d.Run(ctx, Container{Name: "job", Image: "img", Args: []string{code}}, &log)
		if err != nil || strings.TrimSpace(log.String()) != "output of "+code || got != map[string]int{"0": 0, "3": 3}[code] {
			t.Errorf("exit %s: %d %v %q", code, got, err, log.String())
		}
	}
	if _, err := d.Run(ctx, Container{Name: "job", Image: "img", Args: []string{"broken"}}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "Unable to find image") {
		t.Errorf("docker failure: %v", err)
	}

	// Cancelled, the container is removed and Run returns once it's gone.
	os.Remove(filepath.Join(dir, "removed-job"))
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		_, err := d.Run(ctx, Container{Name: "job", Image: "img", Args: []string{"block"}}, &bytes.Buffer{})
		done <- err
	}()
	deadline := time.Now().Add(30 * time.Second) // backstop
	for {
		if _, err := os.Stat(filepath.Join(dir, "started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the container never started")
		}
	}
	cancel()
	if err := <-done; err != context.Canceled {
		t.Errorf("cancelled run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "removed-job")); err != nil {
		t.Error("the container wasn't removed")
	}
}
