package github

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/6cclab/stackyard/pkg/console"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/github/actions"
	"github.com/6cclab/stackyard/pkg/github/githublocal"
	"github.com/6cclab/stackyard/pkg/local"
)

// runnersService is the run state's name for the listener runner
// containers call.
const runnersService = "runners"

// apiPath is where github-local's own API is served.
const apiPath = githublocal.ConsolePrefix + "api/v1/"

// runnerLabel marks the containers github-local runs runners in.
const runnerLabel = "github-local.kind"

func newStartCmd(configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "start",
		Short: "Start github-local in the foreground",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runStart(cmd, *configPath)
		},
	}
}

func runStart(cmd *cobra.Command, configPath string) error {
	out := cmd.OutOrStdout()
	cfg, err := githublocal.LoadConfig(configPath)
	if err != nil {
		return err
	}
	if rs, err := readRunState(); err == nil && running(rs) {
		return fmt.Errorf("github-local is already running (pid %d). Stop it with `stackyard github stop`", rs.PID)
	}
	// The run state goes last, after the runners have stopped: stop takes
	// its removal to mean github-local has stopped.
	ownsRunState := false
	defer func() {
		if ownsRunState {
			os.Remove(githublocal.RunStatePath())
		}
	}()

	ctx := cmd.Context()
	docker := &containers.Docker{}
	if err := docker.Available(ctx); err != nil {
		return fmt.Errorf("github-local runs each job in a Docker container, and Docker isn't reachable: %w", err)
	}
	labels := map[string]string{containers.LabelState: local.StateKey(cfg.StateDir), runnerLabel: "runner"}
	// Runners left over from a github-local that didn't stop cleanly.
	if err := docker.StopAll(ctx, labels); err != nil {
		fmt.Fprintf(out, "Couldn't remove runner containers from an earlier run: %v\n", err)
	}
	host, err := containers.HostForContainers(ctx, docker, runtime.GOOS)
	if err != nil {
		return fmt.Errorf("find the address containers reach this machine on: %w", err)
	}

	var svc *actions.Service
	var runners http.Handler
	sm := local.NewServerManager(githublocal.HealthPath)
	// The console (the same app gcp-local and aws-local serve) and its API:
	// the Actions API, and the list of clouds for the cloud menu.
	var api http.Handler
	clouds := &console.Clouds{Self: "github", SelfScopes: func() (any, error) {
		return map[string]any{"repositories": svc.Repositories()}, nil
	}}
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest, isAPI := strings.CutPrefix(r.URL.Path, apiPath)
		switch {
		case !isAPI:
			console.ServeUI(w, r, nil, githublocal.ConsolePrefix)
		case rest == "clouds":
			clouds.ServeHTTP(w, r)
		case rest == "services":
			// The console's top bar shows that this process answers.
			console.WriteJSON(w, []console.ServiceHealth{{Name: githublocal.ServerService, URL: "http://" + r.Host, Status: "ok", PID: os.Getpid()}})
		default:
			http.StripPrefix(strings.TrimSuffix(apiPath, "/"), api).ServeHTTP(w, r)
		}
	})
	sm.Register(githublocal.ServerService, cfg.Addr(), console.Mount(githublocal.ConsolePrefix, app, http.NotFoundHandler(), nil, true))
	sm.Register(runnersService, net.JoinHostPort(host, "0"), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		runners.ServeHTTP(w, r)
	}))
	if err := sm.Listen(); err != nil {
		return fmt.Errorf("%w\nAnother program is using port %d. Stop it, or set \"port\" in %s or %s", err, cfg.Port, configPath, githublocal.EnvPort)
	}
	_, port, _ := net.SplitHostPort(sm.Addr(githublocal.ServerService))
	url := "http://" + net.JoinHostPort(cfg.Listen, port)
	_, runnerPort, _ := net.SplitHostPort(sm.Addr(runnersService))
	runnerURL := "http://host.docker.internal:" + runnerPort

	svc = actions.New(actions.Options{
		Runtime: docker, BaseURL: runnerURL, Image: cfg.Image, Labels: labels,
		ActionCacheDir: filepath.Join(cfg.StateDir, "actions"),
		RunsDir:        filepath.Join(cfg.StateDir, "runs"),
	})
	defer svc.Close()
	runners = svc.RunnerHandler()
	api = svc.APIHandler()

	rs := local.RunState{PID: os.Getpid(), Services: []local.RunningService{
		{Name: githublocal.ServerService, URL: url},
		{Name: runnersService, URL: "http://" + sm.Addr(runnersService)},
	}}
	if err := local.WriteRunState(githublocal.RunStatePath(), rs); err != nil {
		return fmt.Errorf("write %s: %w", githublocal.RunStatePath(), err)
	}
	ownsRunState = true

	fmt.Fprintf(out, "github-local is running (pid %d). Press Ctrl+C to stop.\n\n", rs.PID)
	fmt.Fprintf(out, "  Console  %s%s\n", url, githublocal.ConsolePrefix)
	fmt.Fprintf(out, "  API      %s%s\n", url, apiPath)
	fmt.Fprintf(out, "  Runners  %s (from containers)\n", runnerURL)
	fmt.Fprintf(out, "  Image    %s\n", githublocal.RunnerImage)
	fmt.Fprintf(out, "\nTo run a repository's workflows, run `stackyard github run` in it.\n")
	fmt.Fprintf(out, "State: %s\n", cfg.StateDir)

	sigCtx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := sm.Serve(sigCtx); err != nil {
		return err
	}
	fmt.Fprintln(out, "Stopped.")
	return nil
}

// httpClient is the CLI's client for github-local's API. Following a run
// streams for as long as the run takes, so there's no overall timeout.
var httpClient = &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 30 * time.Second}}
