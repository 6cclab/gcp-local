package main

import (
	"github.com/spf13/cobra"

	"local-stack/pkg/localstack"
)

func newRootCmd() *cobra.Command {
	var configPath string
	root := &cobra.Command{
		Use:   "local-stack",
		Short: "Local emulators for Google Cloud services",
		Long: `local-stack runs local emulators for Google Cloud services.
Point the official client libraries at it instead of Google Cloud, for example
with STORAGE_EMULATOR_HOST=localhost:9001 for Cloud Storage.`,
		SilenceUsage:  true,
		SilenceErrors: true, // main prints errors, except a wrapped tool's exit status
	}
	root.PersistentFlags().StringVar(&configPath, "config", localstack.DefaultConfigPath(), "path to the config file")

	root.AddCommand(
		newStartCmd(&configPath),
		newStopCmd(),
		newStatusCmd(&configPath),
		newEnvCmd(&configPath),
		newPullCmd(),
		newConfigCmd(&configPath),
		newResetCmd(&configPath),
		newSnapshotCmd(&configPath),
		newMCPCmd(&configPath),
		newTerraformCmd("terraform", "Terraform"),
		newTerraformCmd("tofu", "OpenTofu"),
	)
	return root
}
