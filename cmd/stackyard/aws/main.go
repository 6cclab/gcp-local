// Package aws is `stackyard aws`: aws-local's commands, which run local emulators
// for AWS services behind one port.
package aws

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

// exitCode ends the command with a status and no message: the command has
// already said what happened.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// ExitCode is the status stackyard exits with.
func (e exitCode) ExitCode() int { return int(e) }

// Command is `stackyard aws` and everything under it.
func Command() *cobra.Command { return newRootCmd() }

// statusNotRunning is the exit code when aws-local isn't running (the LSB
// code for "program is not running"; 1 stays for errors).
const statusNotRunning = 3

func newRootCmd() *cobra.Command {
	var configPath string
	root := &cobra.Command{
		Use:   "aws",
		Short: "Local emulators for AWS services",
		Long: `aws-local runs local emulators for AWS services, all on one port.
Point the AWS SDKs, the AWS CLI and Terraform at it with
AWS_ENDPOINT_URL=http://localhost:4566, or eval "$(stackyard aws env)".`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVar(&configPath, "config", awslocal.DefaultConfigPath(), "path to the config file")
	root.AddCommand(
		newStartCmd(&configPath),
		newStopCmd(),
		newStatusCmd(&configPath),
		newEnvCmd(&configPath),
		newResetCmd(&configPath),
		newTerraformCmd("terraform", "Terraform"),
		newTerraformCmd("tofu", "OpenTofu"),
		newMCPCmd(&configPath),
	)
	return root
}
