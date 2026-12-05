package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"gcp-local/pkg/aws/awslocal"
	awsconsole "gcp-local/pkg/aws/console"
	"gcp-local/pkg/aws/elbv2"
	"gcp-local/pkg/aws/kinesis"
	"gcp-local/pkg/aws/ses"
	"gcp-local/pkg/aws/stack"
	"gcp-local/pkg/console"
	"gcp-local/pkg/containers"
	"gcp-local/pkg/local"
)

// edgeName is the run state's one service: every AWS service is on the edge.
const edgeName = "edge"
const dnsName = "route53-dns"

func readRunState() (*local.RunState, error) {
	return local.ReadRunState(awslocal.RunStatePath())
}

var healthClient = &http.Client{Timeout: time.Second}

// running reports whether rs belongs to a live aws-local: its edge answers
// health checks with the recorded pid. A pid alone isn't enough, since the
// OS may have reused it.
func running(rs *local.RunState) bool {
	if rs == nil {
		return false
	}
	res, err := healthClient.Get(rs.URL(edgeName) + awslocal.HealthPath)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	var h local.Health
	return res.StatusCode == http.StatusOK && json.NewDecoder(res.Body).Decode(&h) == nil && h.PID == rs.PID
}

func newStartCmd(configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "start",
		Short: "Start aws-local in the foreground",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runStart(cmd, *configPath)
		},
	}
}

func runStart(cmd *cobra.Command, configPath string) error {
	out := cmd.OutOrStdout()
	cfg, err := awslocal.LoadConfig(configPath)
	if err != nil {
		return err
	}
	if rs, err := readRunState(); err == nil && running(rs) {
		return fmt.Errorf("aws-local is already running (pid %d). Stop it with `aws-local stop`", rs.PID)
	}
	// The run state goes last, after every service has closed: stop takes
	// its removal to mean aws-local has stopped. This defer runs after the
	// stack's Close, which is deferred later.
	ownsRunState := false
	defer func() {
		if ownsRunState {
			os.Remove(awslocal.RunStatePath())
		}
	}()

	st, err := stack.Open(cfg, stack.Options{})
	if err != nil {
		return err
	}
	defer st.Close()

	dnsPort, err := st.ListenDNS(cmd.Context())
	if err != nil {
		return fmt.Errorf("listen for Route 53 DNS on UDP port %d: %w (set dns_port or %s to use another port)", cfg.DNSPort, err, awslocal.EnvDNSPort)
	}

	ui := &awsconsole.Console{
		Tables: st.Tables, Outboxes: st.Outboxes(), Services: enabledServices(cfg), URL: st.Endpoint,
		StateDir: cfg.StateDir, Home: awslocal.Home(), DefaultRegion: cfg.DefaultRegion,
	}
	st.Edge.Console(ui.Handler())

	sm := local.NewServerManager(awslocal.HealthPath)
	sm.Register(edgeName, cfg.Addr(), st.Edge)
	if streams := stack.Get[*kinesis.Service](st, "kinesis"); streams != nil {
		sm.OnShutdown(edgeName, streams.EndRequests)
	}
	if err := sm.Listen(); err != nil {
		return fmt.Errorf("%w\nAnother program is using port %d. Stop it, or set \"port\" in %s or %s", err, cfg.Port, configPath, awslocal.EnvPort)
	}
	_, port, _ := net.SplitHostPort(sm.Addr(edgeName))
	url := "http://" + net.JoinHostPort(cfg.Listen, port)
	st.SetEndpoint(url)
	rs := local.RunState{PID: os.Getpid(), Services: []local.RunningService{{Name: edgeName, URL: url}}}
	smtpAddr, err := startSMTP(cfg, stack.Get[*ses.Service](st, "ses"))
	if err != nil {
		fmt.Fprintf(out, "SES won't receive mail: %v\n\n", err)
	} else if smtpAddr != "" {
		rs.Services = append(rs.Services, local.RunningService{Name: smtpName, URL: "smtp://" + smtpAddr})
	}
	if dnsPort != "" {
		rs.Services = append(rs.Services, local.RunningService{Name: dnsName, URL: "udp://" + net.JoinHostPort(cfg.Listen, dnsPort)})
	}
	if err := local.WriteRunState(awslocal.RunStatePath(), rs); err != nil {
		return fmt.Errorf("write %s: %w", awslocal.RunStatePath(), err)
	}
	ownsRunState = true

	fmt.Fprintf(out, "aws-local is running (pid %d). Press Ctrl+C to stop.\n\n", rs.PID)
	fmt.Fprintf(out, "  Endpoint  %s    export AWS_ENDPOINT_URL=%s\n", url, url)
	fmt.Fprintf(out, "  Console   %s%s\n", url, awsconsole.Prefix)
	if dnsPort != "" {
		fmt.Fprintf(out, "  DNS       %s\n", rs.URL(dnsName))
	}
	fmt.Fprintf(out, "  Services  %s\n", strings.Join(enabledServices(cfg), ", "))
	if smtpAddr != "" {
		fmt.Fprintf(out, "  SMTP      %s    SES receives mail here for verified domains with an active receipt rule set\n", smtpAddr)
	}
	fmt.Fprintf(out, "  Account   %s (or the 12-digit access key you sign with)\n", awslocal.DefaultAccount)
	fmt.Fprintf(out, "  Region    %s (or the one you sign for)\n", cfg.DefaultRegion)
	fmt.Fprintf(out, "\nState: %s\n", cfg.StateDir)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	ticksDone := make(chan struct{})
	go func() {
		defer close(ticksDone)
		st.Run(ctx)
	}()
	defer func() {
		stop()
		<-ticksDone
	}()
	// The overview's containers and state size, sampled every 15 seconds.
	docker := &containers.Docker{}
	labels := map[string]string{containers.LabelState: local.StateKey(cfg.StateDir)}
	ui.Metrics = console.NewMetrics(cfg.StateDir, func(ctx context.Context) ([]containers.Stat, error) {
		return docker.Stats(ctx, labels)
	}, time.Now)
	tick := time.NewTicker(console.SampleEvery)
	defer tick.Stop()
	go ui.Metrics.Run(ctx, tick.C)
	if err := sm.Serve(ctx); err != nil {
		return err
	}
	fmt.Fprintln(out, "Stopped.")
	return nil
}

// smtpName is the run state's name for the SMTP listener SES receives mail on.
const smtpName = "smtp"

// smtpTries is how many ports startSMTP tries from the configured one.
const smtpTries = 50

// startSMTP opens the listener SES receives mail on, and returns its
// address. It tries the configured port, then the ones after it. A port of 0
// takes any free port, and -1 starts no listener.
func startSMTP(cfg *awslocal.Config, mail *ses.Service) (string, error) {
	if cfg.SMTPPort < 0 || !cfg.Enabled("ses") {
		return "", nil
	}
	tries := smtpTries
	if cfg.SMTPPort == 0 {
		tries = 1
	}
	var err error
	for i := range tries {
		var ln net.Listener
		ln, err = net.Listen("tcp", net.JoinHostPort(cfg.Listen, strconv.Itoa(cfg.SMTPPort+i)))
		if err == nil {
			mail.ServeSMTP(ln)
			return ln.Addr().String(), nil
		}
	}
	return "", fmt.Errorf("%w\nSet \"smtp_port\" in the config to a free port, or to -1 to turn the SMTP listener off", err)
}

// enabledServices lists what the edge serves, in the order Services lists them.
func enabledServices(cfg *awslocal.Config) []string {
	var out []string
	for _, s := range stack.Services() {
		if cfg.Enabled(s) {
			out = append(out, s)
		}
	}
	return out
}

// stopWait is how long stop waits: the server shutdown timeout plus time
// to close state.
const stopWait = local.ShutdownTimeout + 5*time.Second

func newStopCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop a running aws-local",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			rs, err := readRunState()
			if err != nil {
				return fmt.Errorf("read %s: %w", awslocal.RunStatePath(), err)
			}
			if rs == nil {
				fmt.Fprintln(out, "aws-local isn't running.")
				return nil
			}
			if !running(rs) {
				os.Remove(awslocal.RunStatePath())
				fmt.Fprintf(out, "aws-local isn't running. Removed the leftover %s.\n", awslocal.RunStatePath())
				return nil
			}
			if err := syscall.Kill(rs.PID, syscall.SIGTERM); err != nil {
				return fmt.Errorf("signal pid %d: %w", rs.PID, err)
			}
			// Waiting on another process is real time; poll until it's gone.
			deadline := time.Now().Add(stopWait)
			for stopping(rs.PID) {
				if time.Now().After(deadline) {
					return fmt.Errorf("aws-local (pid %d) is still running after %s. Check its terminal, or end it with `kill -9 %d`", rs.PID, stopWait, rs.PID)
				}
				time.Sleep(50 * time.Millisecond)
			}
			fmt.Fprintf(out, "Stopped aws-local (pid %d).\n", rs.PID)
			return nil
		},
	}
}

// stopping reports whether aws-local is still shutting down: its process
// exists and the run state still names it.
func stopping(pid int) bool {
	err := syscall.Kill(pid, 0)
	if err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	rs, err := readRunState()
	return err != nil || (rs != nil && rs.PID == pid)
}

func newStatusCmd(configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show whether aws-local is running, and its settings",
		Long: `Show whether aws-local is running, and its settings. Exits with status 3
when it isn't running, so scripts can wait for it:

  until aws-local status >/dev/null; do sleep 1; done`,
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
			up := running(rs)
			if up {
				fmt.Fprintf(out, "aws-local is running (pid %d) at %s.\n\n", rs.PID, rs.URL(edgeName))
			} else {
				fmt.Fprint(out, "aws-local isn't running. Start it with `aws-local start`.\n\n")
			}
			fmt.Fprintf(out, "Services:       %s\n", strings.Join(enabledServices(cfg), ", "))
			if up {
				if addr := strings.TrimPrefix(rs.URL(smtpName), "smtp://"); addr != "" {
					fmt.Fprintf(out, "SMTP:           %s\n", addr)
				}
			}
			if cfg.Enabled("route53") {
				fmt.Fprintf(out, "DNS port:      %s (UDP)\n", dnsPortFor(cfg, rs, up))
			}
			fmt.Fprintf(out, "Default region: %s\n", cfg.DefaultRegion)
			fmt.Fprintf(out, "State:          %s\n", cfg.StateDir)
			fmt.Fprintf(out, "Config:         %s\n", *configPath)
			if !up {
				return exitCode(statusNotRunning)
			}
			if !slices.Contains(cfg.Disabled, elbv2.Name) {
				printELBEndpoints(cmd.Context(), out, rs.URL(edgeName))
			}
			return nil
		},
	}
}

func dnsPortFor(cfg *awslocal.Config, rs *local.RunState, up bool) string {
	if up {
		if _, port, err := net.SplitHostPort(strings.TrimPrefix(rs.URL(dnsName), "udp://")); err == nil {
			return port
		}
	}
	return strconv.Itoa(cfg.DNSPort)
}
