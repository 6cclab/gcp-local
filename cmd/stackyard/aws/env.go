package aws

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

func newEnvCmd(configPath *string) *cobra.Command {
	var unset bool
	cmd := &cobra.Command{
		Use:   "env",
		Short: "Print the variables that point the AWS SDKs and CLI at aws-local",
		Long: `Print shell commands that point the AWS SDKs, the AWS CLI and Terraform's
AWS provider at aws-local:

  eval "$(stackyard aws env)"

AWS_ENDPOINT_URL sends every service to aws-local. The access key is a
placeholder, so your own credentials are never sent, and AWS_PROFILE is unset
so a profile in ~/.aws doesn't replace it.

When aws-local isn't running, env still prints the commands, for the port in
the config, and exits with status 3. Clients then fail to connect rather than
reach AWS.

eval "$(stackyard aws env --unset)" undoes it.`,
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
			// Stopped, the variables still point at this machine: an eval
			// that set nothing would leave the next AWS command going to AWS.
			url, up := cfg.EndpointURL(), running(rs)
			if up {
				url = rs.URL(edgeName)
			}
			vars, err := awslocal.EnvVars(cfg, url)
			if err != nil {
				return err
			}
			if cfg.Enabled("route53") || unset {
				vars = append(vars, [2]string{awslocal.EnvDNSPort, dnsPortFor(cfg, rs, up)})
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
			if !up {
				fmt.Fprintf(cmd.ErrOrStderr(), "aws-local isn't running, so AWS calls to %s will fail until you start it with `stackyard aws start`.\n", url)
				return exitCode(statusNotRunning)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&unset, "unset", false, "print the commands that remove the variables")
	return cmd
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
				return fmt.Errorf("aws-local is running (pid %d). Stop it with `stackyard aws stop`, then reset", rs.PID)
			}
			targets, what, err := awslocal.ResetTargets(cfg.StateDir, account)
			if err != nil {
				return err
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
			msg, err := awslocal.Reset(cfg.StateDir, account)
			if err != nil {
				return err
			}
			fmt.Fprintln(out, msg)
			return nil
		},
	}
	cmd.Flags().StringVar(&account, "account", "", "delete only this account's state")
	cmd.Flags().BoolVar(&yes, "yes", false, "confirm the deletion")
	return cmd
}
