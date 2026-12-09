// Command github-local runs GitHub Actions workflows on this machine: it
// stands in for GitHub's Actions service, and GitHub's own runner, in
// Docker, runs each job.
package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"gcp-local/pkg/github/githublocal"
	"gcp-local/pkg/local"
)

func main() {
	err := newRootCmd().Execute()
	var code exitCode
	switch {
	case err == nil:
	case errors.As(err, &code):
		os.Exit(int(code))
	default:
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}

// exitCode ends the command with a status and no message: the command has
// already said what happened.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// statusNotRunning is the exit code when github-local isn't running (the
// LSB code for "program is not running"; 1 stays for errors).
const statusNotRunning = 3

func newRootCmd() *cobra.Command {
	var configPath string
	root := &cobra.Command{
		Version: local.Version,
		Use:     "github-local",
		Short:   "Run GitHub Actions workflows on this machine",
		Long: `github-local runs a repository's GitHub Actions workflows on this machine.
It stands in for GitHub's Actions service, and GitHub's own runner, in
Docker, runs each job.

  github-local start            # in one terminal
  github-local run              # in a repository: runs its push workflows`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVar(&configPath, "config", githublocal.DefaultConfigPath(), "path to the config file")
	root.AddCommand(
		newStartCmd(&configPath),
		newStopCmd(),
		newStatusCmd(&configPath),
		newRunCmd(),
	)
	return root
}
