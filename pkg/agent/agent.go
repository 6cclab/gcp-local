// Package agent is the Model Context Protocol server both binaries serve
// (`stackyard gcp mcp`, `stackyard aws mcp`), so a coding agent sees and resets the
// gcp-local and aws-local running on this machine, whichever binary it was
// registered with. Like the console, it reads each cloud through its run
// state and its console API, so it works against stacks started by anyone
// with the same homes.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// New is the server, for the two clouds.
func New(gcp *GCP, aws *AWS) *mcp.Server {
	s := &server{gcp, aws}
	srv := mcp.NewServer(&mcp.Implementation{Name: "local-stack", Version: "0.2.0"}, &mcp.ServerOptions{
		Instructions: "gcp-local and aws-local emulate Google Cloud and AWS on this machine. Call status first: it says which of them run. " +
			"Most tools take cloud: gcp or aws. Resetting a gcp-local project or restoring a snapshot restarts gcp-local for a moment; aws-local resets only while it's stopped.",
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "status", Description: "Whether gcp-local and aws-local run, their defaults, console URLs, and each service's URL and health."}, s.status)
	mcp.AddTool(srv, &mcp.Tool{Name: "list_scopes", Description: "The GCP projects and AWS accounts that have state, with the default project, account and region. Works while stopped."}, s.listScopes)
	mcp.AddTool(srv, &mcp.Tool{Name: "resources", Description: "What a GCP project or an AWS account and region holds, as JSON. gcp: each service's resources (section narrows it, such as Buckets). aws: how many resources each service holds, or with section set to a service (sqs, dynamodb, lambda…), its resources. Needs that cloud running."}, s.resources)
	mcp.AddTool(srv, &mcp.Tool{Name: "read_logs", Description: "Recent log entries, newest first: Cloud Logging for gcp (with a Cloud Logging filter), CloudWatch Logs for aws (with a filter pattern, across log groups or one)."}, s.readLogs)
	mcp.AddTool(srv, &mcp.Tool{Name: "read_outbox", Description: "Messages the emulators recorded instead of sending, newest first. aws: SES and SNS email, SMS and push, Cognito codes and temporary passwords (filter by service, kind, to). gcp: an alert policy's notifications."}, s.readOutbox)
	mcp.AddTool(srv, &mcp.Tool{Name: "env", Description: "The shell commands (what `stackyard gcp env` or `stackyard aws env` prints) that point clients at that cloud."}, s.env)
	mcp.AddTool(srv, &mcp.Tool{Name: "reset", Description: "Delete all of a GCP project's or an AWS account's state. Can't be undone (gcp: except from a snapshot). gcp restarts for a moment; aws must be stopped first."}, s.reset)
	mcp.AddTool(srv, &mcp.Tool{Name: "snapshot_save", Description: "gcp-local only: save a project's whole state under a name. Restarts a running gcp-local for a moment. aws-local has no snapshots."}, s.snapshotSave)
	mcp.AddTool(srv, &mcp.Tool{Name: "snapshot_restore", Description: "gcp-local only: replace a project's state with a saved snapshot. Anything stored since is lost. Restarts a running gcp-local for a moment."}, s.snapshotRestore)
	mcp.AddTool(srv, &mcp.Tool{Name: "snapshot_list", Description: "gcp-local only: the saved snapshots, with name, project, size and time."}, s.snapshotList)
	return srv
}

type server struct {
	gcp *GCP
	aws *AWS
}

// ---- Tool inputs ----

type statusInput struct {
	Cloud string `json:"cloud,omitempty" jsonschema:"gcp or aws; leave out for both"`
}

type resourcesInput struct {
	Cloud   string `json:"cloud" jsonschema:"gcp or aws"`
	Project string `json:"project,omitempty" jsonschema:"gcp: the project ID; defaults to the default project"`
	Account string `json:"account,omitempty" jsonschema:"aws: the 12-digit account ID; defaults to 000000000000"`
	Region  string `json:"region,omitempty" jsonschema:"aws: the region, like us-east-1; defaults to aws-local's default region"`
	Section string `json:"section,omitempty" jsonschema:"gcp: one part of the summary, such as Buckets or Topics; aws: a service, such as sqs, to list its resources"`
}

type logsInput struct {
	Cloud   string `json:"cloud" jsonschema:"gcp or aws"`
	Project string `json:"project,omitempty" jsonschema:"gcp: the project ID; defaults to the default project"`
	Account string `json:"account,omitempty" jsonschema:"aws: the 12-digit account ID; defaults to 000000000000"`
	Region  string `json:"region,omitempty" jsonschema:"aws: the region; defaults to aws-local's default region"`
	Filter  string `json:"filter,omitempty" jsonschema:"gcp: a Cloud Logging filter, such as severity>=ERROR; aws: a CloudWatch Logs filter pattern, such as ?ERROR ?Exception"`
	Group   string `json:"group,omitempty" jsonschema:"aws: one log group, such as /aws/lambda/worker; leave out for all"`
	Limit   int    `json:"limit,omitempty" jsonschema:"how many entries, newest first (default 50, at most 500)"`
}

type outboxInput struct {
	Cloud   string `json:"cloud" jsonschema:"gcp or aws"`
	Account string `json:"account,omitempty" jsonschema:"aws: the 12-digit account ID; defaults to 000000000000"`
	Region  string `json:"region,omitempty" jsonschema:"aws: the region; defaults to aws-local's default region"`
	Service string `json:"service,omitempty" jsonschema:"aws: only this service's messages: ses, sns or cognito"`
	Kind    string `json:"kind,omitempty" jsonschema:"aws: only this kind, such as email or sms"`
	To      string `json:"to,omitempty" jsonschema:"aws: only messages to this recipient"`
	Policy  string `json:"policy,omitempty" jsonschema:"gcp: the alert policy, projects/P/alertPolicies/ID"`
}

type cloudInput struct {
	Cloud string `json:"cloud" jsonschema:"gcp or aws"`
}

type resetInput struct {
	Cloud   string `json:"cloud" jsonschema:"gcp or aws"`
	Project string `json:"project,omitempty" jsonschema:"gcp: the project to reset; defaults to the default project"`
	Account string `json:"account,omitempty" jsonschema:"aws: the account to reset; defaults to 000000000000"`
}

type snapshotSaveInput struct {
	Name    string `json:"name" jsonschema:"the snapshot's name: lowercase letters, digits, dots, hyphens, underscores"`
	Project string `json:"project,omitempty" jsonschema:"the project to save; defaults to the default project"`
}

type snapshotRestoreInput struct {
	Name string `json:"name" jsonschema:"the snapshot to restore, into the project it was saved from"`
}

type noInput struct{}

// ---- Tools ----

// pick checks a tool's cloud argument.
func pick(cloud string) (string, error) {
	switch c := strings.ToLower(strings.TrimSpace(cloud)); c {
	case "gcp", "aws":
		return c, nil
	case "":
		return "", errors.New("Say which cloud: gcp or aws.")
	default:
		return "", fmt.Errorf("%q isn't a cloud here. Use gcp or aws.", cloud)
	}
}

func (s *server) status(ctx context.Context, _ *mcp.CallToolRequest, in statusInput) (*mcp.CallToolResult, any, error) {
	if in.Cloud == "" {
		g, err := s.gcp.Status(ctx)
		if err != nil {
			return nil, nil, err
		}
		a, err := s.aws.Status(ctx)
		if err != nil {
			return nil, nil, err
		}
		return jsonText(map[string]any{"gcp": g, "aws": a})
	}
	c, err := pick(in.Cloud)
	if err != nil {
		return nil, nil, err
	}
	var out any
	if c == "gcp" {
		out, err = s.gcp.Status(ctx)
	} else {
		out, err = s.aws.Status(ctx)
	}
	if err != nil {
		return nil, nil, err
	}
	return jsonText(out)
}

func (s *server) listScopes(_ context.Context, _ *mcp.CallToolRequest, _ noInput) (*mcp.CallToolResult, any, error) {
	g, err := s.gcp.Scopes()
	if err != nil {
		return nil, nil, err
	}
	a, err := s.aws.Scopes()
	if err != nil {
		return nil, nil, err
	}
	return jsonText(map[string]any{"gcp": g, "aws": a})
}

func (s *server) resources(ctx context.Context, _ *mcp.CallToolRequest, in resourcesInput) (*mcp.CallToolResult, any, error) {
	c, err := pick(in.Cloud)
	if err != nil {
		return nil, nil, err
	}
	if c == "aws" {
		if in.Project != "" {
			return nil, nil, errors.New("project is for gcp. For aws, name the account and region.")
		}
		out, err := s.aws.Summary(ctx, in.Account, in.Region, in.Section)
		if err != nil {
			return nil, nil, err
		}
		return jsonText(out)
	}
	summary, err := s.gcp.Summary(ctx, in.Project)
	if err != nil {
		return nil, nil, err
	}
	if in.Section == "" {
		return jsonText(summary)
	}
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

// logLimit is the number of entries to read: 50 unless asked, at most 500.
func logLimit(n int) int {
	if n <= 0 {
		return 50
	}
	return min(n, 500)
}

func (s *server) readLogs(ctx context.Context, _ *mcp.CallToolRequest, in logsInput) (*mcp.CallToolResult, any, error) {
	c, err := pick(in.Cloud)
	if err != nil {
		return nil, nil, err
	}
	var out any
	if c == "gcp" {
		if in.Group != "" {
			return nil, nil, errors.New("group is for aws log groups. For gcp, narrow the entries with a filter, such as logName=\"projects/P/logs/NAME\".")
		}
		out, err = s.gcp.Logs(ctx, in.Project, in.Filter, logLimit(in.Limit))
	} else {
		out, err = s.aws.Logs(ctx, in.Account, in.Region, in.Group, in.Filter, logLimit(in.Limit))
	}
	if err != nil {
		return nil, nil, err
	}
	return jsonText(out)
}

func (s *server) readOutbox(ctx context.Context, _ *mcp.CallToolRequest, in outboxInput) (*mcp.CallToolResult, any, error) {
	c, err := pick(in.Cloud)
	if err != nil {
		return nil, nil, err
	}
	var out any
	if c == "gcp" {
		out, err = s.gcp.Outbox(ctx, in.Policy)
	} else {
		out, err = s.aws.Outbox(ctx, in.Account, in.Region, in.Service, in.Kind, in.To)
	}
	if err != nil {
		return nil, nil, err
	}
	return jsonText(out)
}

func (s *server) env(ctx context.Context, _ *mcp.CallToolRequest, in cloudInput) (*mcp.CallToolResult, any, error) {
	c, err := pick(in.Cloud)
	if err != nil {
		return nil, nil, err
	}
	var vars [][2]string
	if c == "gcp" {
		vars, err = s.gcp.Env()
	} else {
		vars, err = s.aws.Env()
	}
	if err != nil {
		return nil, nil, err
	}
	var b strings.Builder
	for _, v := range vars {
		fmt.Fprintf(&b, "export %s=%s\n", v[0], shellQuote(v[1]))
	}
	return text(b.String()), nil, nil
}

func (s *server) reset(ctx context.Context, _ *mcp.CallToolRequest, in resetInput) (*mcp.CallToolResult, any, error) {
	c, err := pick(in.Cloud)
	if err != nil {
		return nil, nil, err
	}
	var note string
	if c == "gcp" {
		if in.Account != "" {
			return nil, nil, errors.New("account is for aws. For gcp, name the project.")
		}
		note, err = s.gcp.Reset(ctx, in.Project)
	} else {
		if in.Project != "" {
			return nil, nil, errors.New("project is for gcp. For aws, name the account.")
		}
		note, err = s.aws.Reset(in.Account)
	}
	if err != nil {
		return nil, nil, err
	}
	return text(note), nil, nil
}

func (s *server) snapshotSave(ctx context.Context, _ *mcp.CallToolRequest, in snapshotSaveInput) (*mcp.CallToolResult, any, error) {
	info, err := s.gcp.SnapshotSave(ctx, in.Project, in.Name)
	if err != nil {
		return nil, nil, err
	}
	return jsonText(info)
}

func (s *server) snapshotRestore(ctx context.Context, _ *mcp.CallToolRequest, in snapshotRestoreInput) (*mcp.CallToolResult, any, error) {
	info, err := s.gcp.SnapshotRestore(ctx, in.Name)
	if err != nil {
		return nil, nil, err
	}
	return jsonText(info)
}

func (s *server) snapshotList(context.Context, *mcp.CallToolRequest, noInput) (*mcp.CallToolResult, any, error) {
	list, err := s.gcp.SnapshotList()
	if err != nil {
		return nil, nil, err
	}
	return jsonText(map[string]any{"snapshots": list})
}

// ---- Helpers ----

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

// shellQuote quotes a value for a POSIX shell.
func shellQuote(v string) string {
	return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'"
}

var apiClient = &http.Client{Timeout: 30 * time.Second}

// getJSON reads a console API answer into out.
func getJSON(ctx context.Context, base, path string, query url.Values, out any) error {
	u := base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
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
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &e) == nil && e.Error.Message != "" {
			return errors.New(e.Error.Message)
		}
		return fmt.Errorf("%s answered %d: %.200s", req.URL.Host, res.StatusCode, body)
	}
	return json.Unmarshal(body, out)
}
