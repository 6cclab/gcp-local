package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"gcp-local/pkg/aws/awslocal"
	"gcp-local/pkg/gcplocal"
)

func newEnvCmd(configPath *string) *cobra.Command {
	var unset bool
	cmd := &cobra.Command{
		Use:   "env",
		Short: "Print the variables that point the AWS SDKs and CLI at aws-local",
		Long: `Print shell commands that point the AWS SDKs, the AWS CLI and Terraform's
AWS provider at the running aws-local:

  eval "$(aws-local env)"

AWS_ENDPOINT_URL sends every service to aws-local. The access key is a
placeholder, so your own credentials are never sent, and AWS_PROFILE is unset
so a profile in ~/.aws doesn't replace it.
eval "$(aws-local env --unset)" undoes it.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			cfg, err := awslocal.LoadConfig(*configPath)
			if err != nil {
				return err
			}
			rs, err := readRunState()
			if err != nil {
				return fmt.Errorf("read %s: %w", awslocal.RunStatePath(), err)
			}
			if !running(rs) {
				fmt.Fprintln(cmd.ErrOrStderr(), "aws-local isn't running. Start it with `aws-local start`.")
				return exitCode(statusNotRunning)
			}
			vars, err := envVars(cfg, rs)
			if err != nil {
				return err
			}
			if unset {
				for _, v := range vars {
					fmt.Fprintf(out, "unset %s\n", v[0])
				}
				return nil
			}
			for _, w := range envWarnings(os.Getenv) {
				fmt.Fprintln(cmd.ErrOrStderr(), w)
			}
			fmt.Fprintln(out, "unset AWS_PROFILE")
			for _, v := range vars {
				fmt.Fprintf(out, "export %s=%s\n", v[0], shellQuote(v[1]))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&unset, "unset", false, "print the commands that remove the variables")
	return cmd
}

// envVars are the variables `aws-local env` sets. It refuses a run state
// that would send clients anywhere but this machine.
func envVars(cfg *awslocal.Config, rs *gcplocal.RunState) ([][2]string, error) {
	url := rs.URL(edgeName)
	if !gcplocal.IsLocalURL(url) {
		return nil, fmt.Errorf("The run state (%s) puts aws-local at %q, which isn't on this machine. Refusing to set up clients: they could reach AWS. Stop aws-local and start it again, and check \"listen\" in the config file", awslocal.RunStatePath(), url)
	}
	return [][2]string{
		{"AWS_ENDPOINT_URL", url},
		{"AWS_ACCESS_KEY_ID", "test"},
		{"AWS_SECRET_ACCESS_KEY", "test"},
		{"AWS_REGION", cfg.DefaultRegion},
		{"AWS_DEFAULT_REGION", cfg.DefaultRegion},
		// The CLI and SDKs would otherwise look for real credentials and
		// regions in IMDS when nothing else is set.
		{"AWS_EC2_METADATA_DISABLED", "true"},
	}, nil
}

// envWarnings point out variables that send some clients elsewhere: a
// per-service endpoint wins over AWS_ENDPOINT_URL.
func envWarnings(getenv func(string) string) []string {
	var out []string
	for _, kv := range os.Environ() {
		name, value, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "AWS_ENDPOINT_URL_") && value != "" {
			out = append(out, fmt.Sprintf("Warning: %s is set to %s. Clients for that service go there, not to aws-local. Unset it with `unset %s`.", name, getenv(name), name))
		}
	}
	if getenv("AWS_IGNORE_CONFIGURED_ENDPOINT_URLS") != "" {
		out = append(out, "Warning: AWS_IGNORE_CONFIGURED_ENDPOINT_URLS is set, so clients ignore AWS_ENDPOINT_URL and go to AWS. Unset it with `unset AWS_IGNORE_CONFIGURED_ENDPOINT_URLS`.")
	}
	return out
}

func shellQuote(v string) string {
	return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'"
}

func newResetCmd(configPath *string) *cobra.Command {
	var account string
	var yes bool
	cmd := &cobra.Command{
		Use:   "reset",
		Short: "Delete aws-local's state for one account or all accounts",
		Long: `Delete every resource aws-local has stored, for one account (--account)
or all of them. Resetting every account also deletes the access keys STS and
IAM issued. The config file is kept. This can't be undone. Stop aws-local first.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			cfg, err := awslocal.LoadConfig(*configPath)
			if err != nil {
				return err
			}
			if rs, err := readRunState(); err == nil && running(rs) {
				return fmt.Errorf("aws-local is running (pid %d). Stop it with `aws-local stop`, then reset", rs.PID)
			}
			targets := []string{awslocal.AccountsDir(cfg.StateDir), awslocal.GlobalDir(cfg.StateDir)}
			what := "every account"
			if account != "" {
				if !awslocal.ValidAccount(account) {
					return fmt.Errorf("%q isn't a 12-digit account ID", account)
				}
				targets, what = []string{awslocal.AccountDir(cfg.StateDir, account)}, "account "+account
			}
			var present []string
			for _, t := range targets {
				if _, err := os.Stat(t); err == nil {
					present = append(present, t)
				}
			}
			if len(present) == 0 {
				fmt.Fprintf(out, "Nothing to delete: %s has no stored state.\n", what)
				return nil
			}
			if !yes {
				return fmt.Errorf("This deletes the state of %s in %s. Run it again with --yes to go ahead", what, filepath.Clean(cfg.StateDir))
			}
			for _, t := range present {
				if err := os.RemoveAll(t); err != nil {
					return err
				}
			}
			fmt.Fprintf(out, "Deleted the state of %s.\n", what)
			return nil
		},
	}
	cmd.Flags().StringVar(&account, "account", "", "delete only this account's state")
	cmd.Flags().BoolVar(&yes, "yes", false, "don't ask; delete")
	return cmd
}
