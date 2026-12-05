package iac

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
)

// Target returns the subcommand and the config directory (from -chdir, else
// the current directory) of a Terraform command line.
func Target(args []string) (subcommand, dir string) {
	dir = "."
	for _, a := range args {
		if d, ok := strings.CutPrefix(a, "-chdir="); ok {
			dir = d
			continue
		}
		if !strings.HasPrefix(a, "-") {
			return a, dir
		}
	}
	return "", dir
}

// Run runs a Terraform child process to the end and returns its exit status
// (0 on success). err is set only when it couldn't run at all. Ctrl+C
// reaches the child directly (same process group), and the caller stays
// alive to clean up once it exits; a SIGTERM sent to the caller alone is
// passed on.
func Run(child *exec.Cmd) (status int, err error) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	if err := child.Start(); err != nil {
		return 0, err
	}
	go func() {
		for sig := range signals {
			if sig == syscall.SIGTERM {
				child.Process.Signal(sig)
			}
		}
	}()
	var exitErr *exec.ExitError
	if err := child.Wait(); errors.As(err, &exitErr) {
		return exitErr.ExitCode(), nil
	} else if err != nil {
		return 0, err
	}
	return 0, nil
}
