package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/6cclab/stackyard/pkg/console"
	"github.com/6cclab/stackyard/pkg/local"
)

// defaultConsolePort is where stackyard's console listens: one address for
// every cloud's console. gcp-local holds 9000 to 9199, github-local 9900.
const defaultConsolePort = 9500

// envConsolePort moves it.
const envConsolePort = "STACKYARD_CONSOLE_PORT"

func consolePort() (int, error) {
	v := os.Getenv(envConsolePort)
	if v == "" {
		return defaultConsolePort, nil
	}
	port, err := strconv.Atoi(v)
	if err != nil || port < 0 || port > 65535 {
		return 0, fmt.Errorf("%s=%q isn't a port", envConsolePort, v)
	}
	return port, nil
}

// listenConsole binds the console's port, or says how to pick another.
func listenConsole() (net.Listener, error) {
	port, err := consolePort()
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("localhost", strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("can't serve the console on port %d (%w). Set %s to another port", port, err, envConsolePort)
	}
	return ln, nil
}

func consoleURL(ln net.Listener) string {
	return fmt.Sprintf("http://localhost:%d/", ln.Addr().(*net.TCPAddr).Port)
}

// serveConsole serves stackyard's console on ln until stop is called.
func serveConsole(ln net.Listener) (stop func()) {
	srv := &http.Server{Handler: &console.Front{}, ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), local.ShutdownTimeout)
		defer cancel()
		srv.Shutdown(ctx)
	}
}

func newConsoleCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "console",
		Short: "Serve every cloud's console on one address, in the foreground",
		Long: `Serve every running cloud's console on one address, http://localhost:9500/
(` + envConsolePort + ` moves it). ` + "`stackyard start`" + ` does this already; run it
when you start clouds by name, like ` + "`stackyard aws start`" + `.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ln, err := listenConsole()
			if err != nil {
				return err
			}
			stop := serveConsole(ln)
			defer stop()
			fmt.Fprintf(cmd.OutOrStdout(), "Console: %s    Press Ctrl+C to stop.\n", consoleURL(ln))
			signals := make(chan os.Signal, 1)
			signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
			defer signal.Stop(signals)
			<-signals
			return nil
		},
	}
}

// printConsoleStatus says where the console is, when it answers.
func printConsoleStatus(ctx context.Context, out io.Writer) {
	port, err := consolePort()
	if err != nil {
		return
	}
	base := fmt.Sprintf("http://localhost:%d", port)
	if h, ok := console.ProbeHealth(ctx, base+console.FrontHealthPath); ok && h.Service == console.FrontService {
		fmt.Fprintf(out, "Console: %s/\n", base)
	}
}
