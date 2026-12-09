package main

import (
	"github.com/spf13/cobra"

	"gcp-local/pkg/gcp/gcplocal"
	"gcp-local/pkg/local"
)

func newRootCmd() *cobra.Command {
	var configPath string
	root := &cobra.Command{
		Version: local.Version,
		Use:     "gcp-local",
		Short:   "Local emulators for Google Cloud services",
		Long: `gcp-local runs local emulators for Google Cloud services.
Point the official client libraries at it instead of Google Cloud, for example
with STORAGE_EMULATOR_HOST=localhost:9001 for Cloud Storage.`,
		SilenceUsage:  true,
		SilenceErrors: true, // main prints errors, except a wrapped tool's exit status
	}
	root.PersistentFlags().StringVar(&configPath, "config", gcplocal.DefaultConfigPath(), "path to the config file")

	root.AddCommand(
		newStartCmd(&configPath),
		newStopCmd(),
		newStatusCmd(&configPath),
		newEnvCmd(&configPath),
		newPullCmd(),
		newGKECmd(&configPath),
		newConfigCmd(&configPath),
		newResetCmd(&configPath),
		newSnapshotCmd(&configPath),
		newMCPCmd(&configPath),
		newTerraformCmd("terraform", "Terraform"),
		newTerraformCmd("tofu", "OpenTofu"),
		newFirebaseCmd(),
	)
	return root
}
