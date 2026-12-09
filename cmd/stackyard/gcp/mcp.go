package gcp

// `stackyard gcp mcp`: the Model Context Protocol server both binaries serve
// (pkg/agent), for gcp-local and aws-local. From here it can also reset a
// project or use snapshots while gcp-local is stopped, on the files.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/6cclab/stackyard/pkg/agent"
	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/stackops"
	"github.com/6cclab/stackyard/pkg/local"
)

func newMCPCmd(configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "mcp",
		Short: "Serve gcp-local and aws-local to coding agents over the Model Context Protocol (stdio)",
		Long: `Run a Model Context Protocol server on standard input and output, for both
gcp-local and aws-local. An agent (Claude Code, Cursor and others) can then
check which of them run, list projects and accounts and what they hold, read
logs and the aws-local outbox, reset a project or an account, save and
restore gcp-local snapshots, and get the environment variables that point
clients at either one. "stackyard aws mcp" serves the same tools.

A running gcp-local also serves these tools over HTTP, at
http://localhost:9099/mcp by default (port_base + 99; start prints the
address). Register one of the two with your agent once:

  claude mcp add --transport http local-stack http://localhost:9099/mcp
  claude mcp add local-stack -- stackyard gcp mcp

Resetting a gcp-local project or restoring a snapshot restarts gcp-local for
a moment; aws-local resets only while it's stopped.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return newMCPServer(*configPath, awslocal.DefaultConfigPath()).Run(cmd.Context(), &mcp.StdioTransport{})
		},
	}
}

// newMCPServer serves both clouds; gcp-local's operations work on the files
// while it's stopped.
func newMCPServer(gcpConfig, awsConfig string) *mcp.Server {
	return agent.New(&agent.GCP{ConfigPath: gcpConfig, Offline: runStackOp}, &agent.AWS{ConfigPath: awsConfig})
}

// mcpService is the run state's name for the MCP endpoint, and mcpPortOffset
// its port above port_base: below the load balancers (lbPortOffset).
const (
	mcpService    = "mcp"
	mcpPortOffset = 99
)

// serveMCP serves the MCP tools over HTTP for as long as gcp-local runs,
// across the restarts its operations make: a reset an agent asks for
// restarts the gateway, and the call waits for it on this listener. It
// returns the base URL, or "" when the port is taken (gcp-local runs on
// without it, and says so).
func serveMCP(ctx context.Context, out io.Writer, configPath string) string {
	cfg, err := gcplocal.LoadConfig(configPath)
	if err != nil {
		return "" // runStart reports the config error
	}
	port := 0
	if cfg.PortBase != 0 {
		port = cfg.PortBase + mcpPortOffset
	}
	host := cfg.Services["gateway"].Listen
	// While the stack is down for an operation, another one waits for it
	// instead of changing the files under the restart.
	restarting := func(context.Context, *gcplocal.Config, stackops.Request) (stackops.Result, error) {
		return stackops.Result{}, errors.New("gcp-local is starting or restarting. Try again in a moment.")
	}
	srv := agent.New(&agent.GCP{ConfigPath: configPath, Offline: restarting}, &agent.AWS{ConfigPath: awslocal.DefaultConfigPath()})
	sm := local.NewServerManager(gcplocal.HealthPath)
	mux := http.NewServeMux()
	mux.Handle("/mcp", agent.HTTPHandler(srv))
	sm.Register(mcpService, net.JoinHostPort(host, strconv.Itoa(port)), mux)
	if err := sm.Listen(); err != nil {
		fmt.Fprintf(out, "The MCP endpoint didn't start: %v. Agents can still run `stackyard gcp mcp`.\n\n", err)
		return ""
	}
	go sm.Serve(ctx)
	_, bound, _ := net.SplitHostPort(sm.Addr(mcpService))
	return "http://" + net.JoinHostPort(host, bound)
}
