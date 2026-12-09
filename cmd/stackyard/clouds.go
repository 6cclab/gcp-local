package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/github/githublocal"
	"github.com/6cclab/stackyard/pkg/local"
)

// exitCode ends the command with a status and no message.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e exitCode) ExitCode() int { return int(e) }

// statusNotRunning is status's exit code when a cloud it shows isn't
// running (the LSB code, as each cloud's own status uses).
const statusNotRunning = 3

// runStatePaths are where each cloud records that it's running.
var runStatePaths = map[string]func() string{
	"gcp":    gcplocal.RunStatePath,
	"aws":    awslocal.RunStatePath,
	"github": githublocal.RunStatePath,
}

// inUse lists the clouds stop and status act on: the ones turned on, and
// any other with a run state (started by name, or left behind), in the
// console's order.
func inUse(cfg local.StackyardConfig, hasRunState func(cloud string) bool) []string {
	var out []string
	for _, c := range local.Clouds {
		if cfg.On(c) || hasRunState(c) {
			out = append(out, c)
		}
	}
	return out
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func cloudsInUse() ([]string, error) {
	cfg, err := local.ReadStackyardConfig()
	if err != nil {
		return nil, err
	}
	return inUse(cfg, func(c string) bool { return fileExists(runStatePaths[c]()) }), nil
}

// runCloud runs `stackyard <cloud> <args>` in this process.
func runCloud(cmd *cobra.Command, cloud string, args ...string) error {
	sub := cloudCommand(cloud)
	sub.SetArgs(args)
	sub.SetOut(cmd.OutOrStdout())
	sub.SetErr(cmd.ErrOrStderr())
	sub.SetContext(cmd.Context())
	return sub.Execute()
}

func newStopCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop every running cloud",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			clouds, err := cloudsInUse()
			if err != nil {
				return err
			}
			var errs []error
			for _, c := range clouds {
				if err := runCloud(cmd, c, "stop"); err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", c, err))
				}
			}
			return errors.Join(errs...)
		},
	}
}

func newStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show each cloud that's turned on or running",
		Long: `Show each cloud that's turned on or running. Exits 3 when one of them isn't
running, so scripts can wait for them.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			clouds, err := cloudsInUse()
			if err != nil {
				return err
			}
			code := 0
			for _, c := range clouds {
				err := runCloud(cmd, c, "status")
				var coded interface{ ExitCode() int }
				switch {
				case err == nil:
				case errors.As(err, &coded) && coded.ExitCode() == statusNotRunning:
					code = statusNotRunning
				default:
					return fmt.Errorf("%s: %w", c, err)
				}
			}
			printConsoleStatus(cmd.Context(), cmd.OutOrStdout())
			if code != 0 {
				return exitCode(code)
			}
			return nil
		},
	}
}

func newConfigCmd() *cobra.Command {
	show := func(out io.Writer, cfg local.StackyardConfig) {
		fmt.Fprintf(out, "clouds: %s\n", strings.Join(cfg.Clouds, ","))
	}
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Show or set which clouds are turned on",
		Long: `Show or set which clouds are turned on: the ones ` + "`stackyard start`" + ` starts and
the console lists. Only gcp is on until you change it. Settings for one cloud
are under its name, like ` + "`stackyard gcp config`" + `.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := local.ReadStackyardConfig()
			if err != nil {
				return err
			}
			show(cmd.OutOrStdout(), cfg)
			return nil
		},
	}
	cmd.AddCommand(&cobra.Command{
		Use:     "clouds LIST",
		Short:   "Turn on the clouds in LIST (gcp, aws, github) and turn off the rest",
		Example: "  stackyard config clouds gcp,aws",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			clouds, err := local.ParseClouds(args[0])
			if err != nil {
				return err
			}
			cfg := local.StackyardConfig{Clouds: clouds}
			if err := local.WriteStackyardConfig(cfg); err != nil {
				return err
			}
			show(cmd.OutOrStdout(), cfg)
			return nil
		},
	})
	return cmd
}

func newStartCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "start",
		Short: "Start the clouds that are turned on, in the foreground",
		Long: `Start the clouds that are turned on (only gcp until ` + "`stackyard config clouds`" + `
changes it), each as its own process, in the foreground, and serve every
cloud's console on one address, http://localhost:9500/ (` + envConsolePort + `
moves it). Ctrl+C stops them. To start one cloud with its own options, use
` + "`stackyard <cloud> start`" + `.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := local.ReadStackyardConfig()
			if err != nil {
				return err
			}
			if len(cfg.Clouds) == 0 {
				return errors.New("no clouds are turned on: run `stackyard config clouds gcp`")
			}
			self, err := os.Executable()
			if err != nil {
				return err
			}
			// The console's port first: if it's taken, nothing has started.
			ln, err := listenConsole()
			if err != nil {
				return err
			}
			stop := serveConsole(ln)
			defer stop()
			fmt.Fprintf(cmd.OutOrStdout(), "Console: %s    every cloud's console, on one address\n\n", consoleURL(ln))
			return startClouds(self, cfg.Clouds, cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
}

// startClouds runs `self <cloud> start` for each cloud and waits. With more
// than one, each line of output starts with its cloud's name. Each child is
// in its own process group, so a Ctrl+C reaches only this process, which
// passes it on once: a second interrupt would make a cloud skip its
// shutdown. When one cloud exits, the others are stopped too.
func startClouds(self string, clouds []string, stdout, stderr io.Writer) error {
	if len(clouds) == 0 {
		return errors.New("no clouds are turned on: run `stackyard config clouds gcp`")
	}
	var mu sync.Mutex
	children := make([]*exec.Cmd, len(clouds))
	var flushers []func()
	for i, c := range clouds {
		child := exec.Command(self, c, "start")
		child.Stdin = nil
		child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if len(clouds) == 1 {
			child.Stdout, child.Stderr = stdout, stderr
		} else {
			o := &prefixWriter{prefix: fmt.Sprintf("%-6s | ", c), w: stdout, mu: &mu}
			e := &prefixWriter{prefix: fmt.Sprintf("%-6s | ", c), w: stderr, mu: &mu}
			child.Stdout, child.Stderr = o, e
			flushers = append(flushers, o.flush, e.flush)
		}
		children[i] = child
	}

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)

	type result struct {
		i   int
		err error
	}
	done := make(chan result, len(children))
	started := 0
	var firstErr error
	for i, child := range children {
		if err := child.Start(); err != nil {
			firstErr = fmt.Errorf("%s: %w", clouds[i], err)
			break
		}
		started++
		go func() { done <- result{i, child.Wait()} }()
	}
	exited := make([]bool, len(children))
	stopAll := func(sig os.Signal) {
		for i, child := range children[:started] {
			if !exited[i] {
				child.Process.Signal(sig)
			}
		}
	}
	if firstErr != nil {
		stopAll(syscall.SIGTERM)
	}

	stopping := firstErr != nil
	for remaining := started; remaining > 0; {
		select {
		case sig := <-signals:
			if !stopping {
				stopping = true
				stopAll(sig)
			}
		case r := <-done:
			remaining--
			exited[r.i] = true
			if r.err != nil && firstErr == nil && !stopping {
				firstErr = fmt.Errorf("%s stopped: %w", clouds[r.i], r.err)
			}
			if !stopping && remaining > 0 {
				stopping = true
				stopAll(syscall.SIGTERM)
			}
		}
	}
	for _, f := range flushers {
		f()
	}
	return firstErr
}

// prefixWriter writes each line with prefix in front, whole lines at a
// time, so two clouds' output doesn't interleave mid-line.
type prefixWriter struct {
	prefix string
	w      io.Writer
	mu     *sync.Mutex
	buf    bytes.Buffer
}

func (p *prefixWriter) Write(b []byte) (int, error) {
	p.buf.Write(b)
	for {
		line, err := p.buf.ReadBytes('\n')
		if err != nil { // no newline yet: keep the partial line
			p.buf.Reset()
			p.buf.Write(line)
			return len(b), nil
		}
		p.mu.Lock()
		_, werr := fmt.Fprintf(p.w, "%s%s", p.prefix, line)
		p.mu.Unlock()
		if werr != nil {
			return len(b), werr
		}
	}
}

func (p *prefixWriter) flush() {
	if p.buf.Len() == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	fmt.Fprintf(p.w, "%s%s\n", p.prefix, p.buf.String())
	p.buf.Reset()
}
