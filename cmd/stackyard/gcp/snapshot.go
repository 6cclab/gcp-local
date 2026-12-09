package gcp

import (
	"fmt"
	"os"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/snapshot"
)

func newSnapshotCmd(configPath *string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "snapshot",
		Short: "Save and restore a project's state, to reset a test suite to a known point",
		Long: `Save a project's whole state under a name, and put it back later. A snapshot
holds the project's database, its Cloud Storage objects and the data of the
emulators (Spanner, Bigtable, Firestore, Datastore, BigQuery, Cloud SQL,
Memorystore). It doesn't hold function images or the Docker images of the
emulators. Snapshots are kept in the snapshots folder of gcp-local's home.

While gcp-local runs, save and restore stop every service for a moment, so
all of them flush to disk, do the copy, and start again on the same ports.
Clients see their connections drop, so a test suite calls them between tests,
not during one. With gcp-local stopped, they only copy files.`,
	}
	cmd.AddCommand(newSnapshotSaveCmd(configPath), newSnapshotRestoreCmd(configPath), newSnapshotListCmd(), newSnapshotDeleteCmd())
	return cmd
}

func newSnapshotSaveCmd(configPath *string) *cobra.Command {
	var project string
	cmd := &cobra.Command{
		Use:   "save NAME",
		Short: "Save a project's state as a snapshot",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := gcplocal.LoadConfig(*configPath)
			if err != nil {
				return err
			}
			if project == "" {
				project = cfg.DefaultProject
			}
			start := time.Now()
			res, err := runStackOp(cmd.Context(), cfg, opRequest{Kind: opSave, Project: project, Name: args[0]})
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Saved snapshot %s of project %s (%s, %s).\n", res.Snapshot.Name, res.Snapshot.Project, sizeText(res.Snapshot), took(start))
			return nil
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "the project to save (default: the default project)")
	return cmd
}

func newSnapshotRestoreCmd(configPath *string) *cobra.Command {
	var project string
	var yes bool
	cmd := &cobra.Command{
		Use:   "restore NAME",
		Short: "Put a project's state back to a snapshot",
		Long: `Replace a project's state with the snapshot's. The project is the snapshot's
own; --project only checks it. Anything stored since the snapshot is lost.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := gcplocal.LoadConfig(*configPath)
			if err != nil {
				return err
			}
			info, err := snapshot.Read(gcplocal.Home(), args[0])
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if !yes && isTerminal(os.Stdin) {
				fmt.Fprintf(out, "Replace all state of project %s with snapshot %s? Anything stored since is lost. [y/N] ", info.Project, info.Name)
				if !confirmed(cmd.InOrStdin()) {
					fmt.Fprintln(out, "Nothing restored.")
					return nil
				}
			}
			start := time.Now()
			res, err := runStackOp(cmd.Context(), cfg, opRequest{Kind: opRestore, Project: project, Name: args[0]})
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "Restored project %s from snapshot %s (%s, %s).\n", res.Snapshot.Project, res.Snapshot.Name, sizeText(res.Snapshot), took(start))
			return nil
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "fail unless the snapshot is of this project")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "don't ask for confirmation")
	return cmd
}

func newSnapshotListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the snapshots",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			list, err := snapshot.List(gcplocal.Home())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(list) == 0 {
				fmt.Fprintln(out, "No snapshots. Save one with `stackyard gcp snapshot save NAME`.")
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "NAME\tPROJECT\tSIZE\tSAVED")
			for _, s := range list {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", s.Name, s.Project, byteText(s.Bytes), s.Created.Local().Format("2006-01-02 15:04"))
			}
			return tw.Flush()
		},
	}
}

func newSnapshotDeleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "delete NAME",
		Short: "Delete a snapshot",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := snapshot.Delete(gcplocal.Home(), args[0]); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Deleted snapshot %s.\n", args[0])
			return nil
		},
	}
}

func sizeText(i *snapshot.Info) string {
	files := "files"
	if i.Files == 1 {
		files = "file"
	}
	return fmt.Sprintf("%d %s, %s", i.Files, files, byteText(i.Bytes))
}

func byteText(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

func took(start time.Time) string {
	return fmt.Sprintf("took %.1fs", time.Since(start).Seconds())
}
