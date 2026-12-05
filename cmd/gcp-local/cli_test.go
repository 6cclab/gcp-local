package main

// One end-to-end flow through the real binary: config, start, status, a
// request, stop, reset. The rules behind each command are tested in
// pkg/gcp/gcplocal and pkg/gcp/storage.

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

	// env points client libraries and gcloud at the stack. gcloud lists the
	// bucket, sending a placeholder token rather than anyone's credentials.
	env := s.run("env")
	for _, want := range []string{
		"export STORAGE_EMULATOR_HOST='http://localhost:" + strconv.Itoa(s.base+1) + "'",
		"export CLOUDSDK_CORE_PROJECT='test-project'",
		"export CLOUDSDK_AUTH_ACCESS_TOKEN_FILE='" + filepath.Join(s.home, "gcloud-token") + "'",
		"export CLOUDSDK_API_ENDPOINT_OVERRIDES_STORAGE='http://localhost:" + strconv.Itoa(s.base+1) + "/storage/v1/'",
	} {
		if !strings.Contains(env, want) {
			t.Errorf("env lacks %s:\n%s", want, env)
		}
	}
	if _, err := exec.LookPath("gcloud"); err == nil {
		gcloud := exec.Command("sh", "-c", `eval "$1" && gcloud storage ls`, "sh", env)
		gcloud.Env = append(os.Environ(), "CLOUDSDK_CONFIG="+t.TempDir(), "CLOUDSDK_CORE_DISABLE_PROMPTS=1")
		if out, err := gcloud.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "gs://cli-bucket/" {
			t.Errorf("gcloud storage ls: %v\n%s", err, out)
		}
	} else {
		t.Log("gcloud isn't installed; env's output wasn't tried with it")
	}
	if out := s.run("env", "--unset"); !strings.Contains(out, "unset STORAGE_EMULATOR_HOST\n") || !strings.Contains(out, "unset CLOUDSDK_API_ENDPOINT_OVERRIDES_STORAGE\n") {
		t.Errorf("env --unset:\n%s", out)
	}

	if out, err := s.runErr("start"); err == nil || !strings.Contains(out, "already running") {
		t.Errorf("second start: %v %s", err, out)
	}
	if out, err := s.runErr("reset", "--project", "Bad_Project", "--yes"); err == nil {
		t.Errorf("reset of an invalid project while running: %s", out) // reset while running is in TestResetWhileRunning
	}

	s.stop()
	if !strings.Contains(s.out.String(), "export STORAGE_EMULATOR_HOST=http://localhost:"+strconv.Itoa(s.base+1)) ||
		!strings.Contains(s.out.String(), "export PUBSUB_EMULATOR_HOST=localhost:"+strconv.Itoa(s.base+2)) ||
		!strings.Contains(s.out.String(), "Stopped.") {
		t.Errorf("start output:\n%s", s.out.String())
	}
	if _, err := os.Stat(filepath.Join(s.home, "gcp-local.pid")); !os.IsNotExist(err) {
		t.Errorf("run state file left behind: %v", err)
	}
	if out, err := s.runErr("env"); !errors.As(err, &exit) || exit.ExitCode() != statusNotRunning || !strings.Contains(out, "isn't running") {
		t.Errorf("env when stopped: %v %s", err, out)
	}
	if out := s.run("stop"); !strings.Contains(out, "isn't running") {
		t.Errorf("stop when stopped: %s", out)
	}

	// A start its parent hasn't reaped is a zombie once it exits, and a
	// zombie still answers kill(pid, 0). stop sees it stopped all the same.
	server := s.startUnreaped()
	if out, err := s.runErr("stop"); err != nil || !strings.Contains(out, "Stopped gcp-local") {
		t.Errorf("stop with start unreaped: %v %s", err, out)
	}
	if err := server.Wait(); err != nil {
		t.Errorf("start exited with %v", err)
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
