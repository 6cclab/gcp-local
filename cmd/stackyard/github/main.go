// Package github is `stackyard github`: github-local's commands, which run GitHub
// Actions workflows on this machine: it stands in for GitHub's Actions
// service, and GitHub's own runner, in Docker, runs each job.
package github

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/6cclab/stackyard/pkg/github/githublocal"
)

// exitCode ends the command with a status and no message: the command has
// already said what happened.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// ExitCode is the status stackyard exits with.
func (e exitCode) ExitCode() int { return int(e) }

// Command is `stackyard github` and everything under it.
func Command() *cobra.Command { return newRootCmd() }

// statusNotRunning is the exit code when github-local isn't running (the
// LSB code for "program is not running"; 1 stays for errors).
const statusNotRunning = 3

func newRootCmd() *cobra.Command {
	var configPath string
	root := &cobra.Command{
		Use:   "github",
		Short: "Run GitHub Actions workflows on this machine",
		Long: `github-local runs a repository's GitHub Actions workflows on this machine.
It stands in for GitHub's Actions service, and GitHub's own runner, in
Docker, runs each job.

  stackyard github start            # in one terminal
  stackyard github run              # in a repository: runs its push workflows`,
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
