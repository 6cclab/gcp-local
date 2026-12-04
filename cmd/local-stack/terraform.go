package main

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"local-stack/pkg/console"
	"local-stack/pkg/iac"
	"local-stack/pkg/localstack"
)

// terraformDataDir keeps local-stack's `init` (backend, providers) apart from
// the real one in .terraform, so switching between the two needs no -reconfigure.
const terraformDataDir = ".terraform-local-stack"

// overrideHeader starts every override local-stack writes, so a file of the
// same name written by someone else is never overwritten.
const overrideHeader = "# Written by local-stack"

// exitCode carries a child process's exit status up to main without printing
// an error: Terraform already said what went wrong.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

func newTerraformCmd(binary, display string) *cobra.Command {
	return &cobra.Command{
		Use:   binary + " [ARGS...]",
		Short: "Run " + display + " against local-stack",
		Long: `Runs ` + display + ` with the Google provider pointed at local-stack, without
editing your configuration. For the length of the command it adds
` + iac.OverrideFile + `, which:

  - keeps state in ` + iac.StateFile + ` (never your real backend)
  - sends every Google API call to local-stack; APIs local-stack doesn't
    emulate yet answer "not emulated"

Calls to any other host are blocked, except during init, which downloads
providers and modules. ` + display + `'s own files for local runs
go in ` + terraformDataDir + `/. Run "local-stack ` + binary + ` init" once first.`,
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTerraform(cmd, binary, display, args)
		},
	}
}

func runTerraform(cmd *cobra.Command, binary, display string, args []string) error {
	bin, err := exec.LookPath(binary)
	if err != nil {
		return fmt.Errorf("%s isn't installed, or isn't on your PATH", display)
	}
	subcommand, dir := terraformTarget(args)
	isInit := subcommand == "init"

	rs, err := readRunState()
	if err != nil {
		return err
	}
	if !rs.running() && !isInit {
		return errors.New("local-stack isn't running. Start it with `local-stack start`, then run this again")
	}

	// The console reads this configuration's state to mark what Terraform
	// manages.
	if err := console.RecordTerraformDir(localstack.Home(), dir); err != nil {
		return err
	}

	overridePath := filepath.Join(dir, iac.OverrideFile)
	if existing, err := os.ReadFile(overridePath); err == nil && !bytes.HasPrefix(existing, []byte(overrideHeader)) {
		return fmt.Errorf("%s already exists and wasn't written by local-stack. Rename it, then run this again", overridePath)
	}
	defer os.Remove(overridePath)

	env := append(os.Environ(), "TF_DATA_DIR="+terraformDataDir, "CHECKPOINT_DISABLE=1")

	// The local backend has to be in place before anything else runs, so even
	// `init` never touches the real backend.
	var services map[string]string
	if rs != nil {
		services = rs.serviceURLs()
	}
	if err := os.WriteFile(overridePath, iac.Override(nil, services), 0o644); err != nil {
		return err
	}

	if !isInit {
		var stderr bytes.Buffer
		schema := exec.Command(bin, "providers", "schema", "-json")
		schema.Dir, schema.Env, schema.Stderr = dir, env, &stderr
		out, err := schema.Output()
		if err != nil {
			return fmt.Errorf("couldn't read the provider schema. Run `local-stack %s init` first.\n%s", binary, strings.TrimSpace(stderr.String()))
		}
		providers, err := iac.GoogleProviders(out)
		if err != nil {
			return err
		}
		if err := os.WriteFile(overridePath, iac.Override(providers, services), 0o644); err != nil {
			return err
		}
		for _, p := range providers {
			fmt.Fprintf(cmd.ErrOrStderr(), "local-stack: provider %q sends %d of %d Google APIs to local services; the rest answer \"not emulated\".\n",
				p.LocalName, iac.EmulatedCount(p, services), len(p.EndpointSettings))
		}
		env = append(env, rs.emulatorEnv()...)
		env = append(env, proxyEnv(rs)...)
	}

	child := exec.Command(bin, args...)
	child.Stdin, child.Stdout, child.Stderr, child.Env = os.Stdin, cmd.OutOrStdout(), cmd.ErrOrStderr(), env

	// Ctrl+C reaches the child directly (same process group); stay alive to
	// remove the override once it exits. Pass on a SIGTERM sent to us alone.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	if err := child.Start(); err != nil {
		return err
	}
	go func() {
		for sig := range signals {
			if sig == syscall.SIGTERM {
				child.Process.Signal(sig)
			}
		}
	}()

	var exitErr *exec.ExitError
	if err := child.Wait(); errors.As(err, &exitErr) {
		return exitCode(exitErr.ExitCode())
	} else if err != nil {
		return err
	}
	return nil
}

// terraformTarget returns the subcommand and the config directory (from
// -chdir, else the current directory) of a Terraform command line.
func terraformTarget(args []string) (subcommand, dir string) {
	dir = "."
	for _, a := range args {
		if d, ok := strings.CutPrefix(a, "-chdir="); ok {
			dir = d
			continue
		}
		if !strings.HasPrefix(a, "-") {
			return a, dir
		}
	}
	return "", dir
}

// proxyEnv routes every call that isn't to local-stack through the gateway,
// which refuses it. Go never proxies loopback addresses, and NO_PROXY covers
// local-stack's configured hosts, so local-stack itself stays reachable.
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
