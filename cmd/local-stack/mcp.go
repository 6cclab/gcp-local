package main

// `local-stack mcp`: a Model Context Protocol server on stdio, so a coding
// agent can see and reset the local-stack running on this machine. It reads
// the stack the way the CLI does (the run state, then the gateway's console
// API and the services' own APIs), so it works against a stack started by
// anyone with the same LOCAL_STACK_HOME.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"local-stack/pkg/console"
	"local-stack/pkg/localstack"
	"local-stack/pkg/snapshot"
)

func newMCPCmd(configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "mcp",
		Short: "Serve local-stack to coding agents over the Model Context Protocol (stdio)",
		Long: `Run a Model Context Protocol server on standard input and output. An agent
(Claude Code, Cursor and others) can then check which services run, list a
project's resources, read its logs, save and restore snapshots, reset a
project, and get the environment variables that point clients at local-stack.

Register it with your agent as the command "local-stack mcp", for example:

  claude mcp add local-stack -- local-stack mcp

Start the stack yourself with "local-stack start": the server doesn't start
it. Resetting a project or restoring a snapshot restarts the running stack
for a moment (see "local-stack snapshot --help").`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return newMCPServer(*configPath).Run(cmd.Context(), &mcp.StdioTransport{})
		},
	}
}

// ---- Tool inputs ----

type noInput struct{}

type projectInput struct {
	Project string `json:"project,omitempty" jsonschema:"the project ID; defaults to the default project"`
}

type resourcesInput struct {
	Project string `json:"project,omitempty" jsonschema:"the project ID; defaults to the default project"`
	Section string `json:"section,omitempty" jsonschema:"only this part of the summary, such as Buckets, Topics or Secrets; leave out for all of it"`
}

type logsInput struct {
	Project string `json:"project,omitempty" jsonschema:"the project ID; defaults to the default project"`
	Filter  string `json:"filter,omitempty" jsonschema:"a Cloud Logging filter, such as severity>=ERROR or resource.type=\"cloud_function\""`
	Limit   int    `json:"limit,omitempty" jsonschema:"how many entries, newest first (default 50, at most 500)"`
}

type snapshotSaveInput struct {
	Name    string `json:"name" jsonschema:"the snapshot's name: lowercase letters, digits, dots, hyphens, underscores"`
	Project string `json:"project,omitempty" jsonschema:"the project to save; defaults to the default project"`
}

type snapshotRestoreInput struct {
	Name string `json:"name" jsonschema:"the snapshot to restore, into the project it was saved from"`
}

// mcpTools is what the server needs from the machine: the config and the
// running stack, read fresh on each call.
type mcpTools struct{ configPath string }

func newMCPServer(configPath string) *mcp.Server {
	t := &mcpTools{configPath}
	server := mcp.NewServer(&mcp.Implementation{Name: "local-stack", Version: "0.1.0"}, &mcp.ServerOptions{
		Instructions: "local-stack emulates Google Cloud services on this machine. Use status first: it says whether the stack runs. Reset and restore restart the stack for a moment.",
	})
	mcp.AddTool(server, &mcp.Tool{Name: "status", Description: "Whether local-stack is running, the default project, and each service's URL and health."}, t.status)
	mcp.AddTool(server, &mcp.Tool{Name: "list_projects", Description: "The projects that have state in local-stack, and the default project."}, t.listProjects)
	mcp.AddTool(server, &mcp.Tool{Name: "project_resources", Description: "What a project holds, service by service (buckets, topics, secrets, functions and so on), as JSON. Needs local-stack running."}, t.projectResources)
	mcp.AddTool(server, &mcp.Tool{Name: "read_logs", Description: "Recent Cloud Logging entries of a project, newest first, optionally narrowed by a Cloud Logging filter. Needs local-stack running with the logging service."}, t.readLogs)
	mcp.AddTool(server, &mcp.Tool{Name: "reset_project", Description: "Delete all of a project's state. Can't be undone, except from a snapshot. Restarts a running local-stack for a moment."}, t.resetProject)
	mcp.AddTool(server, &mcp.Tool{Name: "snapshot_save", Description: "Save a project's whole state under a name. Restarts a running local-stack for a moment."}, t.snapshotSave)
	mcp.AddTool(server, &mcp.Tool{Name: "snapshot_restore", Description: "Replace a project's state with a saved snapshot. Anything stored since is lost. Restarts a running local-stack for a moment."}, t.snapshotRestore)
	mcp.AddTool(server, &mcp.Tool{Name: "snapshot_list", Description: "The saved snapshots: name, project, size and time."}, t.snapshotList)
	mcp.AddTool(server, &mcp.Tool{Name: "env", Description: "The shell commands (what `local-stack env` prints) that point client libraries and gcloud at the running local-stack."}, t.env)
	return server
}

func text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

func jsonText(v any) (*mcp.CallToolResult, any, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	return text(string(data)), nil, nil
}

var errStackNotRunning = errors.New("local-stack isn't running. Start it with `local-stack start`.")

// running returns the run state of a live local-stack, or an error that says
// it isn't.
func (t *mcpTools) running() (*runState, error) {
	rs, err := readRunState()
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", runStatePath(), err)
	}
	if !rs.running() {
		return nil, errStackNotRunning
	}
	return rs, nil
}

func (t *mcpTools) project(p string) (*localstack.Config, string, error) {
	cfg, err := localstack.LoadConfig(t.configPath)
	if err != nil {
		return nil, "", err
	}
	if p == "" {
		p = cfg.DefaultProject
	}
	return cfg, p, localstack.ValidateProjectID(p)
}

var apiClient = &http.Client{Timeout: 30 * time.Second}

func getJSON(ctx context.Context, rawURL string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	return doJSON(req, out)
}

func doJSON(req *http.Request, out any) error {
	res, err := apiClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK {
		var e struct {
			Error any `json:"error"`
		}
		if json.Unmarshal(body, &e) == nil && e.Error != nil {
			return fmt.Errorf("%s answered %d: %v", req.URL.Host, res.StatusCode, e.Error)
		}
		return fmt.Errorf("%s answered %d: %.200s", req.URL.Host, res.StatusCode, body)
	}
	return json.Unmarshal(body, out)
}

func (t *mcpTools) status(ctx context.Context, _ *mcp.CallToolRequest, _ noInput) (*mcp.CallToolResult, any, error) {
	cfg, err := localstack.LoadConfig(t.configPath)
	if err != nil {
		return nil, nil, err
	}
	out := map[string]any{"running": false, "default_project": cfg.DefaultProject, "state_dir": cfg.StateDir}
	if rs, err := t.running(); err == nil {
		var services []console.ServiceHealth
		if err := getJSON(ctx, rs.URL("gateway")+"/_local-stack/api/v1/services", &services); err != nil {
			return nil, nil, err
		}
		out["running"], out["pid"], out["services"] = true, rs.PID, services
	}
	return jsonText(out)
}

func (t *mcpTools) listProjects(_ context.Context, _ *mcp.CallToolRequest, _ noInput) (*mcp.CallToolResult, any, error) {
	cfg, err := localstack.LoadConfig(t.configPath)
	if err != nil {
		return nil, nil, err
	}
	projects, err := localstack.ListProjects(cfg.StateDir)
	if err != nil {
		return nil, nil, err
	}
	sort.Strings(projects)
	return jsonText(map[string]any{"projects": projects, "default": cfg.DefaultProject})
}

func (t *mcpTools) projectResources(ctx context.Context, _ *mcp.CallToolRequest, in resourcesInput) (*mcp.CallToolResult, any, error) {
	_, project, err := t.project(in.Project)
	if err != nil {
		return nil, nil, err
	}
	rs, err := t.running()
	if err != nil {
		return nil, nil, err
	}
	var summary map[string]json.RawMessage
	if err := getJSON(ctx, rs.URL("gateway")+"/_local-stack/api/v1/projects/"+project+"/summary", &summary); err != nil {
		return nil, nil, err
	}
	if in.Section != "" {
		for key, v := range summary {
			if strings.EqualFold(key, in.Section) {
				return jsonText(map[string]json.RawMessage{key: v})
			}
		}
		keys := make([]string, 0, len(summary))
		for k := range summary {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return nil, nil, fmt.Errorf("The summary has no section %q. Sections: %s.", in.Section, strings.Join(keys, ", "))
	}
	return jsonText(summary)
}

func (t *mcpTools) readLogs(ctx context.Context, _ *mcp.CallToolRequest, in logsInput) (*mcp.CallToolResult, any, error) {
	_, project, err := t.project(in.Project)
	if err != nil {
		return nil, nil, err
	}
	rs, err := t.running()
	if err != nil {
		return nil, nil, err
	}
	logging := rs.URL("logging")
	if logging == "" {
		return nil, nil, errors.New("Cloud Logging isn't running. Enable the logging service in the config file and restart local-stack.")
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 500)
	body, _ := json.Marshal(map[string]any{
		"resourceNames": []string{"projects/" + project},
		"filter":        in.Filter,
		"orderBy":       "timestamp desc",
		"pageSize":      limit,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, logging+"/v2/entries:list", bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	var resp struct {
		Entries []json.RawMessage `json:"entries"`
	}
	if err := doJSON(req, &resp); err != nil {
		return nil, nil, err
	}
	if resp.Entries == nil {
		resp.Entries = []json.RawMessage{}
	}
	return jsonText(map[string]any{"project": project, "filter": in.Filter, "entries": resp.Entries})
}

func (t *mcpTools) resetProject(ctx context.Context, _ *mcp.CallToolRequest, in projectInput) (*mcp.CallToolResult, any, error) {
	cfg, project, err := t.project(in.Project)
	if err != nil {
		return nil, nil, err
	}
	res, err := runStackOp(ctx, cfg, opRequest{Kind: opReset, Project: project})
	if err != nil {
		return nil, nil, err
	}
	if res.Note == "" {
		res.Note = "Deleted all state for project " + project + "."
	}
	return text(res.Note), nil, nil
}

func (t *mcpTools) snapshotSave(ctx context.Context, _ *mcp.CallToolRequest, in snapshotSaveInput) (*mcp.CallToolResult, any, error) {
	cfg, project, err := t.project(in.Project)
	if err != nil {
		return nil, nil, err
	}
	res, err := runStackOp(ctx, cfg, opRequest{Kind: opSave, Project: project, Name: in.Name})
	if err != nil {
		return nil, nil, err
	}
	return jsonText(res.Snapshot)
}

func (t *mcpTools) snapshotRestore(ctx context.Context, _ *mcp.CallToolRequest, in snapshotRestoreInput) (*mcp.CallToolResult, any, error) {
	cfg, err := localstack.LoadConfig(t.configPath)
	if err != nil {
		return nil, nil, err
	}
	res, err := runStackOp(ctx, cfg, opRequest{Kind: opRestore, Name: in.Name})
	if err != nil {
		return nil, nil, err
	}
	return jsonText(res.Snapshot)
}

func (t *mcpTools) snapshotList(context.Context, *mcp.CallToolRequest, noInput) (*mcp.CallToolResult, any, error) {
	list, err := snapshot.List(localstack.Home())
	if err != nil {
		return nil, nil, err
	}
	if list == nil {
		list = []snapshot.Info{}
	}
	return jsonText(map[string]any{"snapshots": list})
}

func (t *mcpTools) env(context.Context, *mcp.CallToolRequest, noInput) (*mcp.CallToolResult, any, error) {
	cfg, err := localstack.LoadConfig(t.configPath)
	if err != nil {
		return nil, nil, err
	}
	rs, err := t.running()
	if err != nil {
		return nil, nil, err
	}
	vars, err := envVars(cfg, &rs.RunState)
	if err != nil {
		return nil, nil, err
	}
	var b strings.Builder
	if err := writeGcloudToken(); err != nil {
		return nil, nil, err
	}
	for _, v := range vars {
		fmt.Fprintf(&b, "export %s=%s\n", v[0], shellQuote(v[1]))
	}
	return text(b.String()), nil, nil
}
