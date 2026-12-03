package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"local-stack/pkg/localstack"
)

func newConfigCmd(configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "config [PROJECT]",
		Short: "Show or set the default project",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			if len(args) == 0 {
				cfg, err := localstack.LoadConfig(*configPath)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "Default project: %s\n", cfg.DefaultProject)
				return nil
			}

			project := args[0]
			if err := localstack.ValidateProjectID(project); err != nil {
				return err
			}
			// LoadFile, not LoadConfig: environment overrides must not be saved.
			cfg, err := localstack.LoadFile(*configPath)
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
