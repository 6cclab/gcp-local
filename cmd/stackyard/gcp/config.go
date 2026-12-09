package gcp

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

func newConfigCmd(configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "config [PROJECT]",
		Short: "Show or set the default project",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			if len(args) == 0 {
				cfg, err := gcplocal.LoadConfig(*configPath)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "Default project: %s\n", cfg.DefaultProject)
				return nil
			}

			project := args[0]
			if err := gcplocal.ValidateProjectID(project); err != nil {
				return err
			}
			// LoadFile, not LoadConfig: environment overrides must not be saved.
			cfg, err := gcplocal.LoadFile(*configPath)
			if err != nil {
				return err
			}
			cfg.DefaultProject = project
			if err := cfg.Save(*configPath); err != nil {
				return fmt.Errorf("save %s: %w", *configPath, err)
			}
			fmt.Fprintf(out, "Default project is now %s.\n", project)
			return nil
		},
	}
}
