package gcp

// Helpers for the end-to-end tests, which run the real binary. Waiting on
// another process is real time; the deadlines are backstops, not assertions.

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	buildOnce sync.Once
	builtBin  string
	buildErr  error
)

// binary builds gcp-local once per test run.
func binary(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("builds and runs the binary")
	}
	buildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "gcp-local-bin-")
		if err != nil {
			buildErr = err
			return
		}
		builtBin, buildErr = buildCloud(dir)
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	return builtBin
}

// buildCloud builds the stackyard binary into dir and writes next to it a
// wrapper named after this cloud's old command, so tests run
// `<wrapper> start` for `stackyard gcp start`. The wrapper execs, so
// signals and the pid are stackyard's own.
func buildCloud(dir string) (string, error) {
	bin := filepath.Join(dir, "stackyard")
	if out, err := exec.Command("go", "build", "-o", bin, "..").CombinedOutput(); err != nil {
		return "", fmt.Errorf("%w\n%s", err, out)
	}
	wrapper := filepath.Join(dir, "gcp-local")
	script := "#!/bin/sh\nexec '" + bin + "' gcp \"$@\"\n"
	return wrapper, os.WriteFile(wrapper, []byte(script), 0o755)
}

// testPortBase gives each test its own ports, and each concurrent run of the
// suite its own range: set TEST_PORT_OFFSET to 1, 2, … for extra copies.
func testPortBase(slot int) int {
	offset, _ := strconv.Atoi(os.Getenv("TEST_PORT_OFFSET"))
	// 200 ports a stack: its services from base, its load balancers from
	// base+100 (lbPortOffset).
	// Use the range below 20000 for offsets that would exceed port 65535.
	if offset >= 45 && offset < 55 {
		return 10000 + (offset-45)*1000 + slot*200
	}
	return 20000 + offset*1000 + slot*200
}

// stack is a gcp-local home and port range for one test.
type stack struct {
	t      *testing.T
	bin    string
	home   string
	base   int
	env    []string
	out    syncBuffer // start's output, written by os/exec while tests read it
	exited chan error
}

// syncBuffer is a bytes.Buffer safe for one writer and concurrent readers.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newStack(t *testing.T, slot int) *stack {
	s := &stack{t: t, bin: binary(t), home: t.TempDir(), base: testPortBase(slot)}
	s.env = append(os.Environ(),
		"GCP_LOCAL_HOME="+s.home,
		"GCP_LOCAL_PORT_BASE="+strconv.Itoa(s.base),
		"GCP_LOCAL_DEFAULT_PROJECT=",
		"GCP_LOCAL_SQL_CONNECTOR_PORT=0",
		"GCP_LOCAL_ALLOYDB_CONNECTOR_PORT=0",
	)
	return s
}

func (s *stack) runIn(dir string, args ...string) (string, error) {
	cmd := exec.Command(s.bin, args...)
	cmd.Env, cmd.Dir = s.env, dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (s *stack) runErr(args ...string) (string, error) { return s.runIn("", args...) }

func (s *stack) run(args ...string) string {
	s.t.Helper()
	out, err := s.runErr(args...)
	if err != nil {
		s.t.Fatalf("gcp-local %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// start runs `stackyard gcp start` in the background and waits until status
// reports it running.
func (s *stack) start() {
	s.t.Helper()
	server := s.launch()
	s.exited = make(chan error, 1)
	go func() { s.exited <- server.Wait() }()
	s.waitRunning()
}

// startUnreaped is start for a parent that hasn't waited on its child, as a
// script does that runs `stop` first: once start exits, it stays a zombie
// until the caller's Wait.
func (s *stack) startUnreaped() *exec.Cmd {
	s.t.Helper()
	server := s.launch()
	s.exited = nil // nothing waits on it, so an early exit shows only as the deadline
	s.waitRunning()
	return server
}

func (s *stack) launch() *exec.Cmd {
	s.t.Helper()
	server := exec.Command(s.bin, "start")
	server.Env = s.env
	server.Stdout, server.Stderr = &s.out, &s.out
	if err := server.Start(); err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { server.Process.Kill() })
	return server
}

func (s *stack) waitRunning() {
	s.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for out, _ := s.runErr("status"); !strings.Contains(out, "is running"); out, _ = s.runErr("status") {
		select {
		case err := <-s.exited:
			s.t.Fatalf("start exited early: %v\n%s", err, s.out.String())
		default:
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("not running after 30s\n%s", s.out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// stop runs `stackyard gcp stop` and waits for `start` to exit cleanly.
func (s *stack) stop() {
	s.t.Helper()
	if out := s.run("stop"); !strings.Contains(out, "Stopped gcp-local") {
		s.t.Errorf("stop: %s", out)
	}
	select {
	case err := <-s.exited:
		if err != nil {
			s.t.Errorf("start exited with %v\n%s", err, s.out.String())
		}
	case <-time.After(30 * time.Second):
		s.t.Fatal("start still running after stop returned")
	}
}
