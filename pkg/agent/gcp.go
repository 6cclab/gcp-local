package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"

	"github.com/6cclab/stackyard/pkg/console"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/snapshot"
	"github.com/6cclab/stackyard/pkg/gcp/stackops"
	"github.com/6cclab/stackyard/pkg/local"
)

// gcpPrefix is where gcp-local's gateway serves the console and its API.
const gcpPrefix = "/_gcp-local/"

// GCP is gcp-local, as the MCP server sees it.
type GCP struct {
	// ConfigPath is gcp-local's config file.
	ConfigPath string
	// Offline runs a stack operation on the files while gcp-local is
	// stopped. Only gcp-local sets it: aws-local doesn't carry gcp-local's
	// services, so it reaches gcp-local only while it runs.
	Offline func(context.Context, *gcplocal.Config, stackops.Request) (stackops.Result, error)
}

var errGCPDown = errors.New("gcp-local isn't running. Start it with `stackyard gcp start`.")

func (g *GCP) config() (*gcplocal.Config, error) { return gcplocal.LoadConfig(g.ConfigPath) }

// running returns the run state of a live gcp-local, or an error that says
// it isn't running.
func (g *GCP) running() (*local.RunState, error) {
	rs, err := gcplocal.ReadRunState()
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", gcplocal.RunStatePath(), err)
	}
	if !gcplocal.Running(rs) {
		return nil, errGCPDown
	}
	return rs, nil
}

func (g *GCP) project(p string) (*gcplocal.Config, string, error) {
	cfg, err := g.config()
	if err != nil {
		return nil, "", err
	}
	if p == "" {
		p = cfg.DefaultProject
	}
	return cfg, p, gcplocal.ValidateProjectID(p)
}

// Status says whether gcp-local runs, its defaults and its services.
func (g *GCP) Status(ctx context.Context) (map[string]any, error) {
	cfg, err := g.config()
	if err != nil {
		return nil, err
	}
	out := map[string]any{"running": false, "default_project": cfg.DefaultProject, "state_dir": cfg.StateDir, "start": "stackyard gcp start"}
	rs, err := g.running()
	if err != nil {
		return out, nil
	}
	gw := rs.URL("gateway")
	var services []console.ServiceHealth
	if err := getJSON(ctx, gw, gcpPrefix+"api/v1/services", nil, &services); err != nil {
		return nil, err
	}
	delete(out, "start")
	out["running"], out["pid"], out["console"], out["services"] = true, rs.PID, gw+gcpPrefix, services
	return out, nil
}

// Scopes are the projects with state, and the default, which is listed
// even before it has any (as the console lists them).
func (g *GCP) Scopes() (map[string]any, error) {
	cfg, err := g.config()
	if err != nil {
		return nil, err
	}
	projects, err := gcplocal.ListProjects(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	if !console.Contains(projects, cfg.DefaultProject) {
		projects = append(projects, cfg.DefaultProject)
	}
	sort.Strings(projects)
	return map[string]any{"projects": projects, "default": cfg.DefaultProject}, nil
}

// Summary is what a project holds, from the console API.
func (g *GCP) Summary(ctx context.Context, project string) (map[string]json.RawMessage, error) {
	_, project, err := g.project(project)
	if err != nil {
		return nil, err
	}
	rs, err := g.running()
	if err != nil {
		return nil, err
	}
	var summary map[string]json.RawMessage
	err = getJSON(ctx, rs.URL("gateway"), gcpPrefix+"api/v1/projects/"+project+"/summary", nil, &summary)
	return summary, err
}

// Logs are a project's newest Cloud Logging entries, through the Logging API.
func (g *GCP) Logs(ctx context.Context, project, filter string, limit int) (map[string]any, error) {
	_, project, err := g.project(project)
	if err != nil {
		return nil, err
	}
	rs, err := g.running()
	if err != nil {
		return nil, err
	}
	logging := rs.URL("logging")
	if logging == "" {
		return nil, errors.New("Cloud Logging isn't running. Enable the logging service in the config file and restart gcp-local.")
	}
	body, _ := json.Marshal(map[string]any{
		"resourceNames": []string{"projects/" + project},
		"filter":        filter,
		"orderBy":       "timestamp desc",
		"pageSize":      limit,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, logging+"/v2/entries:list", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	var resp struct {
		Entries []json.RawMessage `json:"entries"`
	}
	if err := doJSON(req, &resp); err != nil {
		return nil, err
	}
	if resp.Entries == nil {
		resp.Entries = []json.RawMessage{}
	}
	return map[string]any{"project": project, "filter": filter, "entries": resp.Entries}, nil
}

// Outbox is an alert policy's notifications, the ones gcp-local recorded
// instead of sending.
func (g *GCP) Outbox(ctx context.Context, policy string) (any, error) {
	if policy == "" {
		return nil, errors.New("For gcp, name the alert policy: projects/P/alertPolicies/ID.")
	}
	rs, err := g.running()
	if err != nil {
		return nil, err
	}
	var out []json.RawMessage
	if err := getJSON(ctx, rs.URL("gateway"), gcpPrefix+"api/v1/monitoring-outbox", url.Values{"policy": {policy}}, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []json.RawMessage{}
	}
	return map[string]any{"policy": policy, "notifications": out}, nil
}

// Env is what `stackyard gcp env` prints, as name and value pairs.
func (g *GCP) Env() ([][2]string, error) {
	cfg, err := g.config()
	if err != nil {
		return nil, err
	}
	rs, err := g.running()
	if err != nil {
		return nil, err
	}
	vars, err := gcplocal.EnvVars(cfg, rs)
	if err != nil {
		return nil, err
	}
	return vars, gcplocal.WriteGcloudToken()
}

// op runs a stack operation: through the running gateway, or on the files
// when gcp-local is stopped and this binary can do that.
func (g *GCP) op(ctx context.Context, cfg *gcplocal.Config, req stackops.Request) (stackops.Result, error) {
	if rs, err := g.running(); err == nil {
		return stackops.Live(ctx, rs.URL("gateway"), req)
	} else if !errors.Is(err, errGCPDown) {
		return stackops.Result{}, err
	}
	if g.Offline == nil {
		return stackops.Result{}, fmt.Errorf("gcp-local isn't running. From aws-local, resets and snapshots go through a running gcp-local. Start it with `stackyard gcp start`, or run `%s` yourself.", cliCommand(req))
	}
	return g.Offline(ctx, cfg, req)
}

// cliCommand is the gcp-local command that does req.
func cliCommand(req stackops.Request) string {
	switch req.Kind {
	case stackops.Save:
		return "stackyard gcp snapshot save " + req.Name + " --project " + req.Project
	case stackops.Restore:
		return "stackyard gcp snapshot restore " + req.Name
	}
	return "stackyard gcp reset --project " + req.Project
}

// Reset deletes a project's state.
func (g *GCP) Reset(ctx context.Context, project string) (string, error) {
	cfg, project, err := g.project(project)
	if err != nil {
		return "", err
	}
	res, err := g.op(ctx, cfg, stackops.Request{Kind: stackops.Reset, Project: project})
	if err != nil {
		return "", err
	}
	if res.Note == "" {
		res.Note = "Deleted all state for project " + project + "."
	}
	return res.Note, nil
}

// SnapshotSave saves a project's state under name.
func (g *GCP) SnapshotSave(ctx context.Context, project, name string) (*snapshot.Info, error) {
	cfg, project, err := g.project(project)
	if err != nil {
		return nil, err
	}
	res, err := g.op(ctx, cfg, stackops.Request{Kind: stackops.Save, Project: project, Name: name})
	return res.Snapshot, err
}

// SnapshotRestore puts a snapshot back into the project it came from.
func (g *GCP) SnapshotRestore(ctx context.Context, name string) (*snapshot.Info, error) {
	cfg, err := g.config()
	if err != nil {
		return nil, err
	}
	res, err := g.op(ctx, cfg, stackops.Request{Kind: stackops.Restore, Name: name})
	return res.Snapshot, err
}

// SnapshotList lists the saved snapshots.
func (g *GCP) SnapshotList() ([]snapshot.Info, error) {
	list, err := snapshot.List(gcplocal.Home())
	if list == nil {
		list = []snapshot.Info{}
	}
	return list, err
}
