// Command aws-local runs local emulators for AWS services behind one port.
package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"gcp-local/pkg/aws/awslocal"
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

// statusNotRunning is the exit code when aws-local isn't running (the LSB
// code for "program is not running"; 1 stays for errors).
const statusNotRunning = 3

func newRootCmd() *cobra.Command {
	var configPath string
	root := &cobra.Command{
		Version: local.Version,
		Use:     "aws-local",
		Short:   "Local emulators for AWS services",
		Long: `aws-local runs local emulators for AWS services, all on one port.
Point the AWS SDKs, the AWS CLI and Terraform at it with
AWS_ENDPOINT_URL=http://localhost:4566, or eval "$(aws-local env)".`,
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
