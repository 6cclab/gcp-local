package main

import (
	"errors"
	"fmt"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"local-stack/pkg/localstack"
)

// stopWait is how long `stop` waits for local-stack to exit: the server
// shutdown timeout plus time to close state.
const stopWait = localstack.ShutdownTimeout + 5*time.Second

func newStopCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop a running local-stack",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			rs, err := readRunState()
			if err != nil {
				return fmt.Errorf("read %s: %w", runStatePath(), err)
			}
			if rs == nil {
				fmt.Fprintln(out, "local-stack isn't running.")
				return nil
			}
			if !rs.running() {
				// Don't signal the pid: the OS may have given it to another process.
				removeRunState()
				fmt.Fprintf(out, "local-stack isn't running. Removed the leftover %s.\n", runStatePath())
				return nil
			}

			if err := syscall.Kill(rs.PID, syscall.SIGTERM); err != nil {
				return fmt.Errorf("signal pid %d: %w", rs.PID, err)
			}
			// Waiting on another process is real time; poll until it's gone.
			deadline := time.Now().Add(stopWait)
			for stopping(rs.PID) {
				if time.Now().After(deadline) {
					return fmt.Errorf("local-stack (pid %d) is still running after %s. Check its terminal, or end it with `kill -9 %d`", rs.PID, stopWait, rs.PID)
				}
				time.Sleep(50 * time.Millisecond)
			}
			fmt.Fprintf(out, "Stopped local-stack (pid %d).\n", rs.PID)
			return nil
		},
	}
}

// stopping reports whether local-stack is still shutting down: its process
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
