// Command stackyard runs cloud services on this machine, for development
// and tests: gcp-local (Google Cloud), aws-local (AWS) and github-local
// (GitHub Actions), each under its own subcommand.
package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/6cclab/stackyard/cmd/stackyard/aws"
	"github.com/6cclab/stackyard/cmd/stackyard/gcp"
	"github.com/6cclab/stackyard/cmd/stackyard/github"
	"github.com/6cclab/stackyard/pkg/local"
)

func main() {
	err := newRootCmd().Execute()
	var coded interface{ ExitCode() int }
	switch {
	case err == nil:
	case errors.As(err, &coded):
		os.Exit(coded.ExitCode()) // the command has already said what happened
	default:
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}

// cloudCommand is a fresh `stackyard <cloud>` tree.
func cloudCommand(cloud string) *cobra.Command {
	switch cloud {
	case "gcp":
		return gcp.Command()
	case "aws":
		return aws.Command()
	default:
		return github.Command()
	}
}

func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:     "stackyard",
		Version: local.Version,
		Short:   "Cloud services on your machine, for development and tests",
		Long: `stackyard runs cloud services on your machine, for development and tests:
Google Cloud (gcp), AWS (aws) and GitHub Actions workflows (github).

  stackyard start                  # the clouds turned on (gcp unless you change it),
                                   # and the console at http://localhost:9500/
  stackyard config clouds gcp,aws  # turn AWS on too
  stackyard gcp env                # each cloud's own commands are under its name`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddGroup(&cobra.Group{ID: "clouds", Title: "Clouds:"})
	for _, c := range local.Clouds {
		cmd := cloudCommand(c)
		cmd.GroupID = "clouds"
		root.AddCommand(cmd)
	}
	root.AddCommand(newStartCmd(), newStopCmd(), newStatusCmd(), newConfigCmd(), newConsoleCmd())
	return root
}
