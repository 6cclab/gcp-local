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

	"gcp-local/pkg/console"
	"gcp-local/pkg/gcp/gcplocal"
	"gcp-local/pkg/gcp/iamcheck"
	"gcp-local/pkg/iac"
)

// terraformDataDir keeps gcp-local's `init` (backend, providers) apart from
// the real one in .terraform, so switching between the two needs no -reconfigure.
const terraformDataDir = ".terraform-gcp-local"

// envTerraformToken is the access token `gcp-local terraform` sends when IAM
// is enforced, to run Terraform as someone other than gcp-local itself
// (GCP_LOCAL_TERRAFORM_TOKEN=gcp-local:serviceAccount:deployer@my-project.iam.gserviceaccount.com).
const envTerraformToken = "GCP_LOCAL_TERRAFORM_TOKEN"

// overrideHeader starts every override gcp-local writes, so a file of the
// same name written by someone else is never overwritten.
const overrideHeader = "# Written by gcp-local"

// exitCode carries a child process's exit status up to main without printing
// an error: Terraform already said what went wrong.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

func newTerraformCmd(binary, display string) *cobra.Command {
	return &cobra.Command{
		Use:   binary + " [ARGS...]",
		Short: "Run " + display + " against gcp-local",
		Long: `Runs ` + display + ` with the Google provider pointed at gcp-local, without
editing your configuration. For the length of the command it adds
` + iac.OverrideFile + `, which:

  - keeps state in ` + iac.StateFile + ` (never your real backend)
  - sends every Google API call to gcp-local; APIs gcp-local doesn't
    emulate yet answer "not emulated"

Calls to any other host are blocked, except during init, which downloads
providers and modules. ` + display + `'s own files for local runs
go in ` + terraformDataDir + `/. Run "gcp-local ` + binary + ` init" once first.

For ` + display + `'s own help, run "` + binary + ` -help", or add -help after a
command: "gcp-local ` + binary + ` plan -help".`,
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
	if !rs.running() && !isInit {
		return errors.New("gcp-local isn't running. Start it with `gcp-local start`, then run this again")
	}

	// The console reads this configuration's state to mark what Terraform
	// manages.
	if err := console.RecordTerraformDir(gcplocal.Home(), dir); err != nil {
		return err
	}

	configPath, _ := cmd.Flags().GetString("config")
	cfg, err := gcplocal.LoadConfig(configPath)
	if err != nil {
		return err
	}
	token := "gcp-local"
	if cfg.IAM.Enforce {
		// Terraform runs as the project's owner unless told to be someone else.
		token = iamcheck.AdminToken
		if v := os.Getenv(envTerraformToken); v != "" {
			token = v
		}
	}

	overridePath := filepath.Join(dir, iac.OverrideFile)
	if existing, err := os.ReadFile(overridePath); err == nil && !bytes.HasPrefix(existing, []byte(overrideHeader)) {
		return fmt.Errorf("%s already exists and wasn't written by gcp-local. Rename it, then run this again", overridePath)
	}
	defer os.Remove(overridePath)

	env := append(os.Environ(), "TF_DATA_DIR="+terraformDataDir, "CHECKPOINT_DISABLE=1")

	// The local backend has to be in place before anything else runs, so even
	// `init` never touches the real backend.
	var services map[string]string
	if rs != nil {
		services = rs.serviceURLs()
	}
	if err := os.WriteFile(overridePath, iac.OverrideToken(nil, services, token), 0o644); err != nil {
		return err
	}

	if !isInit {
		var stderr bytes.Buffer
		schema := exec.Command(bin, "providers", "schema", "-json")
		schema.Dir, schema.Env, schema.Stderr = dir, env, &stderr
		out, err := schema.Output()
		if err != nil {
			return fmt.Errorf("couldn't read the provider schema. Run `gcp-local %s init` first.\n%s", binary, strings.TrimSpace(stderr.String()))
		}
		if err := console.RecordTerraformSchema(dir, terraformDataDir, out); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "Couldn't save the provider schema the console uses for drift (%v). The console may show differences that aren't drift.\n", err)
		}
		providers, err := iac.GoogleProviders(out)
		if err != nil {
			return err
		}
		if err := os.WriteFile(overridePath, iac.OverrideToken(providers, services, token), 0o644); err != nil {
			return err
		}
		for _, p := range providers {
			fmt.Fprintf(cmd.ErrOrStderr(), "gcp-local: provider %q sends %d of %d Google APIs to local services; the rest answer \"not emulated\".\n",
				p.LocalName, iac.EmulatedCount(p, services), len(p.EndpointSettings))
		}
		env = append(env, rs.emulatorEnv()...)
		if endpoint := iac.SQLAdminAPIEndpoint(services); endpoint != "" {
			env = append(env, "CSQL_PROXY_SQLADMIN_API_ENDPOINT="+endpoint)
		}
		env = append(env, proxyEnv(rs)...)
	}

	return runChild(cmd, bin, args, env)
}

// runChild runs a tool to completion with env, wired to the terminal, and
// returns its exit status as an exitCode. iac.Run handles the signals:
// Ctrl+C reaches the child directly (same process group), so the caller
// stays alive to clean up once it exits; a SIGTERM sent to gcp-local alone
// is passed on.
func runChild(cmd *cobra.Command, bin string, args, env []string) error {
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

// proxyEnv routes every call that isn't to gcp-local through the gateway,
// which refuses it. Go never proxies loopback addresses, and NO_PROXY covers
// gcp-local's configured hosts, so gcp-local itself stays reachable.
func proxyEnv(rs *runState) []string {
	gateway := rs.serviceURLs()["gateway"]
	noProxy := []string{"localhost", "127.0.0.1", "::1"}
	for _, s := range rs.Services {
		if u, err := url.Parse(s.URL); err == nil {
			noProxy = append(noProxy, u.Hostname())
		}
	}
	np := strings.Join(noProxy, ",")
	return []string{
		"HTTPS_PROXY=" + gateway, "https_proxy=" + gateway,
		"HTTP_PROXY=" + gateway, "http_proxy=" + gateway,
		"NO_PROXY=" + np, "no_proxy=" + np,
	}
}
