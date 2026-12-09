package gcp

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/local"
)

func newEnvCmd(configPath *string) *cobra.Command {
	var unset bool
	cmd := &cobra.Command{
		Use:   "env",
		Short: "Print the variables that point client libraries and gcloud at gcp-local",
		Long: `Print shell commands that point Google's client libraries and gcloud at the
running gcp-local:

  eval "$(stackyard gcp env)"

The *_EMULATOR_HOST variables cover the libraries that read them. gcloud gets
gcp-local's endpoints (every API it serves but Cloud Run, which gcloud calls
through an older API), the default project, and a placeholder access token, so
it never sends your own credentials.
eval "$(stackyard gcp env --unset)" undoes it.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			cfg, err := gcplocal.LoadConfig(*configPath)
			if err != nil {
				return err
			}
			rs, err := readRunState()
			if err != nil {
				return fmt.Errorf("read %s: %w", runStatePath(), err)
			}
			if !rs.running() {
				fmt.Fprintln(cmd.ErrOrStderr(), "gcp-local isn't running. Start it with `stackyard gcp start`.")
				return exitCode(statusNotRunning)
			}
			vars, err := gcplocal.EnvVars(cfg, &rs.RunState)
			if err != nil {
				return err
			}
			if unset {
				for _, v := range vars {
					fmt.Fprintf(out, "unset %s\n", v[0])
				}
				return nil
			}
			for _, w := range envWarnings(&rs.RunState, os.Getenv) {
				fmt.Fprintln(cmd.ErrOrStderr(), w)
			}
			if err := gcplocal.WriteGcloudToken(); err != nil {
				return err
			}
			for _, v := range vars {
				fmt.Fprintf(out, "export %s=%s\n", v[0], shellQuote(v[1]))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&unset, "unset", false, "print the commands that remove the variables")
	return cmd
}

// envWarnings say which emulator variables the environment already sets to
// something other than gcp-local's address.
func envWarnings(rs *local.RunState, getenv func(string) string) []string {
	var out []string
	for _, c := range gcplocal.EmulatorConflicts(rs, getenv) {
		if c.Want == "" {
			out = append(out, fmt.Sprintf("Warning: %s is set to %s, but gcp-local isn't serving %s. Clients that read it go there instead. Unset it with `unset %s`.", c.Variable, c.Value, c.Service, c.Variable))
		} else {
			out = append(out, fmt.Sprintf("Warning: %s is set to %s, not gcp-local's %s. The export below replaces it in the shell you eval this in; a client started from another shell still uses the old value.", c.Variable, c.Value, c.Want))
		}
	}
	return out
}

// shellQuote quotes a value for a POSIX shell.
func shellQuote(v string) string {
	return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'"
}
