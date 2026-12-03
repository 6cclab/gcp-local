package main

// One end-to-end flow through the real binary: config, start, status, a
// request, stop, reset. The rules behind each command are tested in
// pkg/localstack and pkg/storage.

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestCLILifecycle(t *testing.T) {
	s := newStack(t, 0)

	if out := s.run("config", "test-project"); !strings.Contains(out, "Default project is now test-project.") {
		t.Errorf("config: %s", out)
	}
	out, err := s.runErr("status")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != statusNotRunning || !strings.Contains(out, "isn't running") || !strings.Contains(out, "test-project") {
		t.Errorf("status before start: %v %s", err, out)
	}

	s.start()

	storageURL := fmt.Sprintf("http://localhost:%d", s.base+1)
	res, err := http.Post(storageURL+"/storage/v1/b?project=test-project", "application/json", strings.NewReader(`{"name":"cli-bucket"}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("create bucket: %d", res.StatusCode)
	}

	if out, err := s.runErr("start"); err == nil || !strings.Contains(out, "already running") {
		t.Errorf("second start: %v %s", err, out)
	}
	if out, err := s.runErr("reset", "--yes"); err == nil || !strings.Contains(out, "Stop it with `local-stack stop`, then reset") {
		t.Errorf("reset while running: %v %s", err, out)
	}

	s.stop()
	if !strings.Contains(s.out.String(), "export STORAGE_EMULATOR_HOST=http://localhost:"+strconv.Itoa(s.base+1)) ||
		!strings.Contains(s.out.String(), "export PUBSUB_EMULATOR_HOST=localhost:"+strconv.Itoa(s.base+2)) ||
		!strings.Contains(s.out.String(), "Stopped.") {
		t.Errorf("start output:\n%s", s.out.String())
	}
	if _, err := os.Stat(filepath.Join(s.home, "local-stack.pid")); !os.IsNotExist(err) {
		t.Errorf("run state file left behind: %v", err)
	}
	if out := s.run("stop"); !strings.Contains(out, "isn't running") {
		t.Errorf("stop when stopped: %s", out)
	}

	bucketDir := filepath.Join(s.home, "projects", "test-project", "storage", "cli-bucket")
	if _, err := os.Stat(bucketDir); err != nil {
		t.Fatalf("bucket state missing before reset: %v", err)
	}
	if out := s.run("reset", "--project", "test-project"); !strings.Contains(out, "Deleted all state for project test-project") {
		t.Errorf("reset: %s", out)
	}
	if _, err := os.Stat(bucketDir); !os.IsNotExist(err) {
		t.Errorf("bucket state survived reset: %v", err)
	}
	if out := s.run("reset", "--project", "test-project"); !strings.Contains(out, "Nothing to delete") {
		t.Errorf("second reset: %s", out)
	}
}
