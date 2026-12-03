package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"local-stack/pkg/localstack"
)

func newResetCmd(configPath *string) *cobra.Command {
	var project string
	var yes bool
	cmd := &cobra.Command{
		Use:   "reset",
		Short: "Delete emulator state for one project or all projects",
		Long: `Delete emulator state: every bucket, object and other resource local-stack
has stored, for one project (--project) or all projects. The config file is kept.
This can't be undone.`,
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
