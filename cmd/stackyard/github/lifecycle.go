package github

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/github/githublocal"
	"github.com/6cclab/stackyard/pkg/local"
)

func readRunState() (*local.RunState, error) { return githublocal.ReadRunState() }

func running(rs *local.RunState) bool { return githublocal.Running(rs) }

// stopWait is how long stop waits: the server shutdown timeout plus time to
// stop the runner containers.
const stopWait = local.ShutdownTimeout + 15*time.Second

func newStopCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop a running github-local",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			rs, err := readRunState()
			if err != nil {
				return fmt.Errorf("read %s: %w", githublocal.RunStatePath(), err)
			}
			if rs == nil {
				fmt.Fprintln(out, "github-local isn't running.")
				return nil
			}
			if !running(rs) {
				os.Remove(githublocal.RunStatePath())
				fmt.Fprintf(out, "github-local isn't running. Removed the leftover %s.\n", githublocal.RunStatePath())
				return nil
			}
			if err := syscall.Kill(rs.PID, syscall.SIGTERM); err != nil {
				return fmt.Errorf("signal pid %d: %w", rs.PID, err)
			}
			// Waiting on another process is real time; poll until it's gone.
			deadline := time.Now().Add(stopWait)
			for stopping(rs.PID) {
				if time.Now().After(deadline) {
					return fmt.Errorf("github-local (pid %d) is still running after %s. Check its terminal, or end it with `kill -9 %d`", rs.PID, stopWait, rs.PID)
				}
				time.Sleep(50 * time.Millisecond)
			}
			fmt.Fprintf(out, "Stopped github-local (pid %d).\n", rs.PID)
			return nil
		},
	}
}

// stopping reports whether github-local is still shutting down: its process
// exists and the run state still names it.
func stopping(pid int) bool {
	err := syscall.Kill(pid, 0)
	if err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	rs, err := readRunState()
	return err != nil || (rs != nil && rs.PID == pid)
}

func newStatusCmd(configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show whether github-local is running, and its settings",
		Long: `Show whether github-local is running, and its settings. Exits with status 3
when it isn't running, so scripts can wait for it:

  until stackyard github status >/dev/null; do sleep 1; done`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			cfg, err := githublocal.LoadConfig(*configPath)
			if err != nil {
				return err
			}
			rs, err := readRunState()
			if err != nil {
				return fmt.Errorf("read %s: %w", githublocal.RunStatePath(), err)
			}
			up := running(rs)
			if up {
				fmt.Fprintf(out, "github-local is running (pid %d) at %s.\n\n", rs.PID, rs.URL(githublocal.ServerService))
			} else {
				fmt.Fprint(out, "github-local isn't running. Start it with `stackyard github start`.\n\n")
			}
			fmt.Fprintf(out, "Runner image: %s\n", githublocal.RunnerImage)
			for _, label := range containers.SortedKeys(cfg.Runners) {
				fmt.Fprintf(out, "  runs-on %s: %s\n", label, cfg.Runners[label])
			}
			fmt.Fprintf(out, "State:        %s\n", cfg.StateDir)
			fmt.Fprintf(out, "Config:       %s\n", *configPath)
			if !up {
				return exitCode(statusNotRunning)
			}
			return nil
		},
	}
}
