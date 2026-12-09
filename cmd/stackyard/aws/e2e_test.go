package aws

// Helpers for the end-to-end tests, which build and run the real binary.
// Waiting on another process is real time; the deadlines are backstops,
// not assertions.

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/6cclab/stackyard/pkg/local"
)

var (
	buildOnce sync.Once
	builtBin  string
	buildErr  error
)

// buildCloud builds the stackyard binary into dir and writes next to it a
// wrapper named after this cloud's old command, so tests run
// `<wrapper> start` for `stackyard aws start`. The wrapper execs, so
// signals and the pid are stackyard's own.
func buildCloud(dir string) (string, error) {
	bin := filepath.Join(dir, "stackyard")
	if out, err := exec.Command("go", "build", "-o", bin, "..").CombinedOutput(); err != nil {
		return "", fmt.Errorf("%w\n%s", err, out)
	}
	wrapper := filepath.Join(dir, "aws-local")
	script := "#!/bin/sh\nexec '" + bin + "' aws \"$@\"\n"
	return wrapper, os.WriteFile(wrapper, []byte(script), 0o755)
}

// binary builds aws-local once per test run.
func binary(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("builds and runs the binary")
	}
	buildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "aws-local-bin-")
		if err != nil {
			buildErr = err
			return
		}
		builtBin, buildErr = buildCloud(dir)
	})
	if buildErr != nil {
		t.Fatalf("build aws-local: %v", buildErr)
	}
	return builtBin
}

// instance is a running aws-local with its own home, on a free port.
type instance struct {
	bin  string
	home string
	url  string
	env  []string
}

// startInstance starts aws-local and waits until its run state names a
// healthy edge. It stops at the end of the test.
func startInstance(t *testing.T, overrides ...string) *instance {
	t.Helper()
	bin := binary(t)
	home := t.TempDir()
	env := append(os.Environ(), "AWS_LOCAL_HOME="+home, "AWS_LOCAL_PORT=0", "AWS_LOCAL_DNS_PORT=0")
	cmd := exec.Command(bin, "start")
	env = append(env, overrides...)
	cmd.Env = env
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		cmd.Process.Signal(os.Interrupt)
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			cmd.Process.Kill()
			t.Errorf("aws-local didn't stop; output:\n%s", out.String())
		}
	})
	inst := &instance{bin: bin, home: home, env: env}
	deadline := time.Now().Add(30 * time.Second)
	for {
		rs, _ := local.ReadRunState(filepath.Join(home, "aws-local.pid"))
		if running(rs) {
			inst.url = rs.URL(edgeName)
			return inst
		}
		select {
		case <-done:
			t.Fatalf("aws-local exited:\n%s", out.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("aws-local didn't start:\n%s", out.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// run runs an aws-local command against the instance.
func (i *instance) run(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(i.bin, args...)
	cmd.Dir, cmd.Env = dir, i.env
	start := time.Now()
	out, err := cmd.CombinedOutput()
	if len(args) > 1 && (args[0] == "terraform" || args[0] == "tofu") {
		// Where an acceptance example's time goes, in the CI log.
		t.Logf("%s %s: %.1fs", args[0], args[1], time.Since(start).Seconds())
	}
	return string(out), err
}
