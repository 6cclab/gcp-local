package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// With aws-local stopped, env still points clients at this machine: an eval
// that set nothing would send the next AWS command to AWS.
func TestEnvWhenStopped(t *testing.T) {
	bin := binary(t)
	env := append(os.Environ(), "AWS_LOCAL_HOME="+t.TempDir(), "AWS_LOCAL_PORT=45999")
	run := func(args ...string) (stdout, stderr string, status int) {
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		err := cmd.Run()
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			status = exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return out.String(), errOut.String(), status
	}

	stdout, stderr, status := run("env")
	if status != statusNotRunning {
		t.Errorf("exit status = %d, want %d", status, statusNotRunning)
	}
	for _, want := range []string{"unset AWS_PROFILE", "export AWS_ENDPOINT_URL='http://localhost:45999'", "export AWS_ACCESS_KEY_ID='test'"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	if !strings.Contains(stderr, "isn't running") {
		t.Errorf("stderr doesn't say aws-local is stopped:\n%s", stderr)
	}

	stdout, _, status = run("env", "--unset")
	if status != 0 || !strings.Contains(stdout, "unset AWS_ENDPOINT_URL") {
		t.Errorf("env --unset = %d:\n%s", status, stdout)
	}
}
