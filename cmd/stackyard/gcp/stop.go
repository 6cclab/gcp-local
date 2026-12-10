package gcp

import (
	"errors"
	"fmt"
	"io"
	"syscall"
	"time"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/local"

	"github.com/spf13/cobra"
)

// stopWait is how long `stop` waits for gcp-local to exit: the server
// shutdown timeout plus time to close state.
const stopWait = local.ShutdownTimeout + 5*time.Second

func newStopCmd(configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop a running gcp-local",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			rs, err := readRunState()
			if err != nil {
				return fmt.Errorf("read %s: %w", runStatePath(), err)
			}
			if rs == nil {
				fmt.Fprintln(out, "gcp-local isn't running.")
				return stopLeftovers(cmd, *configPath, out)
			}
			if !rs.running() {
				// Don't signal the pid: the OS may have given it to another process.
				removeRunState()
				fmt.Fprintf(out, "gcp-local isn't running. Removed the leftover %s.\n", runStatePath())
				return stopLeftovers(cmd, *configPath, out)
			}

			if err := syscall.Kill(rs.PID, syscall.SIGTERM); err != nil {
				return fmt.Errorf("signal pid %d: %w", rs.PID, err)
			}
			// Waiting on another process is real time; poll until it's gone.
			deadline := time.Now().Add(stopWait)
			for stopping(rs.PID) {
				if time.Now().After(deadline) {
					return fmt.Errorf("gcp-local (pid %d) is still running after %s. Check its terminal, or end it with `kill -9 %d`", rs.PID, stopWait, rs.PID)
				}
				time.Sleep(50 * time.Millisecond)
			}
			fmt.Fprintf(out, "Stopped gcp-local (pid %d).\n", rs.PID)
			return nil
		},
	}
}

// stopping reports whether gcp-local is still shutting down: its process
// exists and its run state file still names it. start removes the file as
// its last step, so a removed file means stopped even while the process is
// a zombie its parent hasn't reaped yet (kill(pid, 0) succeeds on those).
func stopping(pid int) bool {
	if !processAlive(pid) {
		return false
	}
	rs, err := readRunState()
	return err != nil || (rs != nil && rs.PID == pid)
}

func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// stopLeftovers removes the containers a gcp-local that was killed left
// running, which nothing else would until the next start.
func stopLeftovers(cmd *cobra.Command, configPath string, out io.Writer) error {
	cfg, err := gcplocal.LoadConfig(configPath)
	if err != nil {
		return err
	}
	n, err := removeLeftovers(cmd.Context(), cfg.StateDir)
	if err != nil {
		return fmt.Errorf("remove the containers a killed gcp-local left running: %w", err)
	}
	if n > 0 {
		fmt.Fprintf(out, "Removed %d %s a killed gcp-local left running.\n", n, containersNoun(n))
	}
	return nil
}
