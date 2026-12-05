package main

// Snapshots through the real binary: save and restore while the stack runs
// (it stops its services, copies, and starts again in the same process) and
// while it doesn't. The copying is tested in pkg/gcp/snapshot, the request rules
// below it, and the loopback check in TestLoopbackHost.

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// bucketExists asks Cloud Storage, through its port, for a bucket.
func bucketExists(t *testing.T, s *stack, name string) bool {
	t.Helper()
	code, _ := httpGet(t, fmt.Sprintf("http://localhost:%d/storage/v1/b/%s", s.base+1, name))
	return code == http.StatusOK
}

func makeBucket(t *testing.T, s *stack, name string) {
	t.Helper()
	url := fmt.Sprintf("http://localhost:%d/storage/v1/b?project=test-project", s.base+1)
	res, err := http.Post(url, "application/json", strings.NewReader(`{"name":"`+name+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("create bucket %s: %d", name, res.StatusCode)
	}
}

func deleteBucket(t *testing.T, s *stack, name string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodDelete, fmt.Sprintf("http://localhost:%d/storage/v1/b/%s", s.base+1, name), nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("delete bucket %s: %d", name, res.StatusCode)
	}
}

func TestSnapshotWhileRunning(t *testing.T) {
	s := newStack(t, 1)
	s.run("config", "test-project")
	s.start()

	makeBucket(t, s, "kept")
	if out := s.run("snapshot", "save", "base"); !strings.Contains(out, "Saved snapshot base of project test-project") {
		t.Fatalf("save: %s", out)
	}
	if out := s.run("snapshot", "list"); !strings.Contains(out, "base") || !strings.Contains(out, "test-project") {
		t.Errorf("list: %s", out)
	}

	// The project moves on.
	makeBucket(t, s, "added-later")
	deleteBucket(t, s, "kept")
	if bucketExists(t, s, "kept") || !bucketExists(t, s, "added-later") {
		t.Fatal("setup: the buckets aren't as expected before the restore")
	}

	started := time.Now()
	out := s.run("snapshot", "restore", "base")
	t.Logf("live restore: %s (%s)", strings.TrimSpace(out), time.Since(started).Round(time.Millisecond))
	if !strings.Contains(out, "Restored project test-project from snapshot base") {
		t.Fatalf("restore: %s", out)
	}
	// The services read the restored state: the restart made them reload.
	if !bucketExists(t, s, "kept") {
		t.Error("the bucket saved in the snapshot is missing after the restore")
	}
	if bucketExists(t, s, "added-later") {
		t.Error("a bucket made after the snapshot survived the restore")
	}
	if !strings.Contains(s.out.String(), "Stopped to restore snapshot base. Starting again.") {
		t.Errorf("start's output:\n%s", s.out.String())
	}

	// A second restore of the same snapshot works the same.
	if out := s.run("snapshot", "restore", "base"); !strings.Contains(out, "Restored") {
		t.Errorf("second restore: %s", out)
	}

	// Mistakes are refused before the stack stops: its output shows one restart per restore.
	restarts := strings.Count(s.out.String(), "Starting again.")
	for _, tc := range []struct{ args, want string }{
		{"restore nope", "Snapshot nope not found"},
		{"restore base --project other-project", "is of project test-project, not other-project"},
		{"save Bad_Name", "isn't a valid snapshot name"},
		{"save base --project empty-project", "Project empty-project has no stored state"},
	} {
		out, err := s.runErr(append([]string{"snapshot"}, strings.Fields(tc.args)...)...)
		if err == nil || !strings.Contains(out, tc.want) {
			t.Errorf("snapshot %s: err = %v, out = %s", tc.args, err, out)
		}
	}
	if got := strings.Count(s.out.String(), "Starting again."); got != restarts {
		t.Errorf("a refused request restarted the stack (%d restarts, was %d)", got, restarts)
	}

	s.stop()
}

// reset goes through the running stack, as snapshot restore does: one
// project, or every project when none is named.
func TestResetWhileRunning(t *testing.T) {
	s := newStack(t, 1)
	s.run("config", "test-project")
	s.start()

	makeBucket(t, s, "doomed")
	out := s.run("reset", "--project", "test-project", "--yes")
	if !strings.Contains(out, "Deleted all state for project test-project") {
		t.Fatalf("reset: %s", out)
	}
	if bucketExists(t, s, "doomed") {
		t.Error("the bucket survived a reset of its project")
	}
	if !strings.Contains(s.out.String(), "Stopped to reset project test-project. Starting again.") {
		t.Errorf("start's output:\n%s", s.out.String())
	}

	// A mistake is refused before the stack stops.
	restarts := strings.Count(s.out.String(), "Starting again.")
	if out, err := s.runErr("reset", "--project", "Bad_Project", "--yes"); err == nil {
		t.Errorf("invalid project: %s", out)
	}
	if out := s.run("reset", "--project", "no-state", "--yes"); !strings.Contains(out, "Project no-state has no stored state") {
		t.Errorf("project without state: %s", out)
	}
	if got := strings.Count(s.out.String(), "Starting again."); got != restarts {
		t.Errorf("a no-op reset restarted the stack (%d restarts, was %d)", got, restarts)
	}

	// No project named: every project.
	makeBucket(t, s, "doomed-too")
	if out := s.run("reset", "--yes"); !strings.Contains(out, "Deleted all state for every project") {
		t.Fatalf("reset all: %s", out)
	}
	if bucketExists(t, s, "doomed-too") {
		t.Error("the bucket survived a reset of every project")
	}
	s.stop()
}

func TestSnapshotWhileStopped(t *testing.T) {
	s := newStack(t, 1)
	s.run("config", "test-project")
	s.start()
	makeBucket(t, s, "kept")
	s.stop()

	s.run("snapshot", "save", "base")
	s.run("reset", "--project", "test-project", "--yes")
	if out := s.run("snapshot", "restore", "base", "--yes"); !strings.Contains(out, "Restored project test-project") {
		t.Fatalf("restore: %s", out)
	}
	s.start()
	if !bucketExists(t, s, "kept") {
		t.Error("the restored bucket is missing after a start")
	}
	s.stop()

	if out := s.run("snapshot", "delete", "base"); !strings.Contains(out, "Deleted snapshot base.") {
		t.Errorf("delete: %s", out)
	}
	if out := s.run("snapshot", "list"); !strings.Contains(out, "No snapshots") {
		t.Errorf("list after delete: %s", out)
	}
}

// A page in a browser can't ask the stack to delete state: the admin API
// takes only JSON from localhost.
func TestAdminAPIRefusesWebPages(t *testing.T) {
	s := newStack(t, 1)
	s.run("config", "test-project")
	s.start()
	defer s.stop()
	url := fmt.Sprintf("http://localhost:%d/_gcp-local/admin/ops", s.base)

	for name, tc := range map[string]struct {
		host, contentType string
		want              int
	}{
		"rebinding host":       {"evil.example.com", "application/json", http.StatusForbidden},
		"form content type":    {"", "application/x-www-form-urlencoded", http.StatusUnsupportedMediaType},
		"plain text (no CORS)": {"", "text/plain", http.StatusUnsupportedMediaType},
	} {
		req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"kind":"reset","project":"test-project"}`))
		req.Header.Set("Content-Type", tc.contentType)
		if tc.host != "" {
			req.Host = tc.host
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != tc.want {
			t.Errorf("%s: status %d, want %d", name, res.StatusCode, tc.want)
		}
	}
}

func TestLoopbackHost(t *testing.T) {
	for _, h := range []string{"localhost", "localhost:9000", "127.0.0.1:9000", "[::1]:9000", "LOCALHOST:1"} {
		if !loopbackHost(h) {
			t.Errorf("%s refused", h)
		}
	}
	for _, h := range []string{"", "evil.example.com", "evil.example.com:9000", "localhost.evil.com", "10.0.0.5:9000", "127.0.0.1.evil.com"} {
		if loopbackHost(h) {
			t.Errorf("%s accepted", h)
		}
	}
}
