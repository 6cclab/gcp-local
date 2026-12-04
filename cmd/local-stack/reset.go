package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"local-stack/pkg/containers"
	"local-stack/pkg/functions"
	"local-stack/pkg/localstack"
)

func newResetCmd(configPath *string) *cobra.Command {
	var project string
	var yes bool
	cmd := &cobra.Command{
		Use:   "reset",
		Short: "Delete emulator state for one project or all projects",
		Long: `Delete emulator state: every bucket, object and other resource local-stack
has stored, for one project (--project) or all projects, and the Docker images
their functions were built into. Containers left running by a local-stack that
was killed are removed too. The config file is kept. This can't be undone.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			cfg, err := localstack.LoadConfig(*configPath)
			if err != nil {
				return err
			}
			if rs, err := readRunState(); err == nil && rs.running() {
				return fmt.Errorf("local-stack is running (pid %d). Stop it with `local-stack stop`, then reset", rs.PID)
			}

			target, what := localstack.ProjectsDir(cfg.StateDir), "every project"
			if project != "" {
				if err := localstack.ValidateProjectID(project); err != nil {
					return err
				}
				target, what = localstack.ProjectDir(cfg.StateDir, project), "project "+project
			}
			if _, err := os.Stat(target); os.IsNotExist(err) {
				// No state is left that could use them.
				if removed := removeFunctionImages(cmd.Context(), cfg.StateDir, project); removed > 0 {
					fmt.Fprintf(out, "Removed %s left from earlier deploys.\n", images(removed))
					return nil
				}
				if project != "" {
					fmt.Fprintf(out, "Nothing to delete: project %s has no stored state.\n", project)
				} else {
					fmt.Fprintln(out, "Nothing to delete: no project has stored state.")
				}
				return nil
			}

			if !yes && isTerminal(os.Stdin) {
				fmt.Fprintf(out, "Delete all state for %s in %s? This can't be undone. [y/N] ", what, target)
				if !confirmed(cmd.InOrStdin()) {
					fmt.Fprintln(out, "Nothing deleted.")
					return nil
				}
			}
			if err := os.RemoveAll(target); err != nil {
				return err
			}
			fmt.Fprintf(out, "Deleted all state for %s (%s).\n", what, target)
			if removed := removeFunctionImages(cmd.Context(), cfg.StateDir, project); removed > 0 {
				fmt.Fprintf(out, "Removed %s.\n", images(removed))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "delete only this project's state")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "don't ask for confirmation")
	return cmd
}

// isTerminal reports whether f is an interactive terminal. A mode check isn't
// enough: /dev/null is a character device too.
func isTerminal(f *os.File) bool {
	return term.IsTerminal(int(f.Fd()))
}

func confirmed(in io.Reader) bool {
	line, _ := bufio.NewReader(in).ReadString('\n')
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}

// removeFunctionImages deletes the Docker images functions were built into,
// and the containers a stack that was killed left running (local-stack isn't
// running, so none is in use). Without Docker there are none, so failures
// are ignored.
func removeFunctionImages(ctx context.Context, stateDir, project string) int {
	d := &containers.Docker{}
	if ctx == nil {
		ctx = context.Background()
	}
	if d.Available(ctx) != nil {
		return 0
	}
	d.StopAll(ctx, map[string]string{containers.LabelState: localstack.StateKey(stateDir)})
	if project == "" {
		// Every project's Cloud SQL sockets; a one-project reset leaves
		// the others'.
		d.RemoveVolume(ctx, containers.CloudSQLVolume(localstack.StateKey(stateDir)))
	}
	n, _ := functions.RemoveImages(ctx, d, stateDir, project)
	return n
}

func images(n int) string {
	if n == 1 {
		return "1 function image"
	}
	return fmt.Sprintf("%d function images", n)
}
