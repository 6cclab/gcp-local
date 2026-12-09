package aws

// `stackyard aws mcp`: the Model Context Protocol server both binaries serve
// (pkg/agent), for aws-local and gcp-local. It reaches gcp-local's reset and
// snapshots only while gcp-local runs: the files need gcp-local's own code.

import (
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/6cclab/stackyard/pkg/agent"
	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

func newMCPCmd(configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "mcp",
		Short: "Serve aws-local and gcp-local to coding agents over the Model Context Protocol (stdio)",
		Long: `Run a Model Context Protocol server on standard input and output, for both
aws-local and gcp-local. An agent (Claude Code, Cursor and others) can then
check which of them run, list accounts and projects and what they hold, read
logs and the outbox (SES and SNS email, SMS, Cognito codes), reset an account
or a project, and get the environment variables that point clients at either
one. "stackyard gcp mcp" serves the same tools.

A running aws-local also serves these tools over HTTP, at
http://localhost:4566/_aws-local/mcp (start prints the address). Register
one of the two with your agent once:

  claude mcp add --transport http local-stack http://localhost:4566/_aws-local/mcp
  claude mcp add local-stack -- stackyard aws mcp

aws-local resets only while it's stopped.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return newMCPServer(*configPath, gcplocal.DefaultConfigPath()).Run(cmd.Context(), &mcp.StdioTransport{})
		},
	}
}

// mcpPath is where a running aws-local serves the same tools over HTTP, on
// the edge beside the console.
const mcpPath = awslocal.ConsolePrefix + "mcp"

// withMCP serves the MCP tools at mcpPath and the console everywhere else
// under its prefix.
func withMCP(console http.Handler, configPath string) http.Handler {
	tools := agent.HTTPHandler(newMCPServer(configPath, gcplocal.DefaultConfigPath()))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == mcpPath {
			tools.ServeHTTP(w, r)
			return
		}
		console.ServeHTTP(w, r)
	})
}

// newMCPServer serves both clouds; gcp-local's operations need it running.
func newMCPServer(awsConfig, gcpConfig string) *mcp.Server {
	return agent.New(&agent.GCP{ConfigPath: gcpConfig}, &agent.AWS{ConfigPath: awsConfig})
}
