package main

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"gcp-local/pkg/aws/awslocal"
	awsiac "gcp-local/pkg/aws/iac"
	"gcp-local/pkg/console"
	"gcp-local/pkg/iac"
	"gcp-local/pkg/local"
)

// terraformDataDir keeps aws-local's `init` (backend, providers) apart from
// the real one in .terraform, so switching between the two needs no -reconfigure.
const terraformDataDir = ".terraform-aws-local"

func newTerraformCmd(binary, display string) *cobra.Command {
	return &cobra.Command{
		Use:   binary + " [ARGS...]",
		Short: "Run " + display + " against aws-local",
		Long: `Runs ` + display + ` with the AWS provider pointed at aws-local, without
editing your configuration. For the length of the command it adds
` + awsiac.OverrideFile + `, which:

  - keeps state in ` + awsiac.StateFile + ` (never your real backend)
  - signs with a placeholder key and sends every AWS API call to aws-local;
    services aws-local doesn't emulate yet answer "not emulated"

Calls to any other host are blocked, except during init, which downloads
providers and modules. ` + display + `'s own files for local runs go in
` + terraformDataDir + `/. Run "aws-local ` + binary + ` init" once first.

For ` + display + `'s own help, run "` + binary + ` -help", or add -help after a
command: "aws-local ` + binary + ` plan -help".`,
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if iac.HelpOnly(args) {
				return cmd.Help()
			}
			return runTerraform(cmd, binary, display, args)
		},
	}
}

func runTerraform(cmd *cobra.Command, binary, display string, args []string) error {
	bin, err := exec.LookPath(binary)
	if err != nil {
		return fmt.Errorf("%s isn't installed, or isn't on your PATH", display)
	}
	subcommand, dir := iac.Target(args)
	isInit := subcommand == "init"

	rs, err := readRunState()
	if err != nil {
		return err
	}
	up := running(rs)
	if !up && !isInit {
		return errors.New("aws-local isn't running. Start it with `aws-local start`, then run this again")
	}
	edgeURL := ""
	if up {
		edgeURL = rs.URL(edgeName)
		if !local.IsLocalURL(edgeURL) {
			return fmt.Errorf("the run state puts aws-local at %q, which isn't on this machine. Stop aws-local and start it again", edgeURL)
		}
	}
	// The console reads this configuration's state to mark what Terraform manages.
	if err := console.RecordTerraformDir(awslocal.Home(), dir); err != nil {
		return err
	}

	overridePath := filepath.Join(dir, awsiac.OverrideFile)
	if existing, err := os.ReadFile(overridePath); err == nil && !bytes.HasPrefix(existing, []byte(awsiac.Header)) {
		return fmt.Errorf("%s already exists and wasn't written by aws-local. Rename it, then run this again", overridePath)
	}
	defer os.Remove(overridePath)

	env := append(os.Environ(), "TF_DATA_DIR="+terraformDataDir, "CHECKPOINT_DISABLE=1")
	// The local backend has to be in place before anything else runs, so even
	// `init` never touches the real backend.
	if err := os.WriteFile(overridePath, awsiac.Override(false), 0o644); err != nil {
		return err
	}

	if !isInit {
		var stderr bytes.Buffer
		schema := exec.Command(bin, "providers", "schema", "-json")
		schema.Dir, schema.Env, schema.Stderr = dir, env, &stderr
		out, err := schema.Output()
		if err != nil {
			return fmt.Errorf("couldn't read the provider schema. Run `aws-local %s init` first.\n%s", binary, strings.TrimSpace(stderr.String()))
		}
		if err := console.RecordTerraformSchema(dir, terraformDataDir, out); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "Couldn't save the provider schema the console uses for drift (%v). The console may show differences that aren't drift.\n", err)
		}
		usesAWS, err := awsiac.UsesAWS(out)
		if err != nil {
			return err
		}
		if err := os.WriteFile(overridePath, awsiac.Override(usesAWS), 0o644); err != nil {
			return err
		}
		configPath, _ := cmd.Flags().GetString("config")
		cfg, err := awslocal.LoadConfig(configPath)
		if err != nil {
			return err
		}
		vars, err := awslocal.EnvVars(cfg, rs.URL(edgeName))
		if err != nil {
			return err
		}
		for _, v := range vars {
			// The config's own region wins; these only fill a gap.
			if (v[0] == "AWS_REGION" || v[0] == "AWS_DEFAULT_REGION") && os.Getenv(v[0]) != "" {
				continue
			}
			env = append(env, v[0]+"="+v[1])
		}
		env = append(env, "AWS_PROFILE=")
		env = append(env, proxyEnv(edgeURL)...)
	}

	child := exec.Command(bin, args...)
	child.Stdin, child.Stdout, child.Stderr, child.Env = os.Stdin, cmd.OutOrStdout(), cmd.ErrOrStderr(), env
	status, err := iac.Run(child)
	if err != nil {
		return err
	}
	if status != 0 {
		return exitCode(status)
	}
	return nil
}

// proxyEnv routes every call that isn't to aws-local through the edge, which
// refuses it. Go never proxies loopback addresses, and NO_PROXY covers the
// edge's configured host, so aws-local itself stays reachable.
func proxyEnv(edgeURL string) []string {
	noProxy := []string{"localhost", "127.0.0.1", "::1"}
	if u, err := url.Parse(edgeURL); err == nil {
		noProxy = append(noProxy, u.Hostname())
	}
	np := strings.Join(noProxy, ",")
	return []string{
		"HTTPS_PROXY=" + edgeURL, "https_proxy=" + edgeURL,
		"HTTP_PROXY=" + edgeURL, "http_proxy=" + edgeURL,
		"NO_PROXY=" + np, "no_proxy=" + np,
	}
}
