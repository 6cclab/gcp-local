package gcp

// The MCP server (pkg/agent) through the SDK's client over an in-memory
// transport, against a real stack started as `stackyard gcp start`, with
// aws-local stopped. The tools' logic is tested in pkg/agent against fake
// consoles; this checks they're wired to a real gcp-local and answer an agent.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// callTool calls a tool and returns its text, and whether it reported an error.
func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute) // a backstop
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String(), res.IsError
}

func mustCall(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	out, isErr := callTool(t, cs, name, args)
	if isErr {
		t.Fatalf("%s reported an error: %s", name, out)
	}
	return out
}

func TestMCPTools(t *testing.T) {
	s := newStack(t, 1)
	s.run("config", "test-project")
	// The server reads the stack the way the CLI does: through the home and the config.
	t.Setenv("GCP_LOCAL_HOME", s.home)
	t.Setenv("GCP_LOCAL_PORT_BASE", strconv.Itoa(s.base))
	t.Setenv("GCP_LOCAL_DEFAULT_PROJECT", "")
	t.Setenv(awslocal.EnvHome, t.TempDir()) // aws-local isn't running

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serverEnd, clientEnd := mcp.NewInMemoryTransports()
	go newMCPServer(gcplocal.DefaultConfigPath(), awslocal.DefaultConfigPath()).Run(ctx, serverEnd)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, clientEnd, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	listed, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	want := "env list_scopes read_logs read_outbox reset resources snapshot_list snapshot_restore snapshot_save status"
	if got := strings.Join(sorted(names), " "); got != want {
		t.Errorf("tools = %s\nwant    %s", got, want)
	}

	// Stopped: status says so, and the tools that read the stack say how to start it.
	var status struct {
		Running        bool   `json:"running"`
		DefaultProject string `json:"default_project"`
	}
	if err := json.Unmarshal([]byte(mustCall(t, cs, "status", map[string]any{"cloud": "gcp"})), &status); err != nil || status.Running || status.DefaultProject != "test-project" {
		t.Errorf("status while stopped: %+v %v", status, err)
	}
	if out, isErr := callTool(t, cs, "resources", map[string]any{"cloud": "gcp"}); !isErr || !strings.Contains(out, "gcp-local isn't running. Start it with `stackyard gcp start`.") {
		t.Errorf("resources while stopped: isErr=%v %s", isErr, out)
	}

	s.start()
	makeBucket(t, s, "agent-bucket")

	// The running stack serves the same tools over HTTP, on port_base + 99,
	// and the endpoint outlives the restarts its operations make: reset and
	// restore below go through it.
	rs, _ := readRunState()
	if want := "http://localhost:" + strconv.Itoa(s.base+mcpPortOffset); rs.URL(mcpService) != want {
		t.Fatalf("the run state's MCP endpoint is %q, want %q", rs.URL(mcpService), want)
	}
	hs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: rs.URL(mcpService) + "/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hs.Close()
	if out := mustCall(t, hs, "status", map[string]any{"cloud": "gcp"}); !strings.Contains(out, `"running": true`) {
		t.Errorf("status over HTTP: %s", out)
	}

	var running struct {
		Running  bool `json:"running"`
		Services []struct{ Name, URL, Status string }
	}
	if err := json.Unmarshal([]byte(mustCall(t, cs, "status", map[string]any{"cloud": "gcp"})), &running); err != nil || !running.Running || len(running.Services) < 10 {
		t.Fatalf("status: %+v %v", running, err)
	}
	for _, svc := range running.Services {
		if svc.Status != "ok" {
			t.Errorf("service %s: %s", svc.Name, svc.Status)
		}
	}

	// Both clouds in one status: aws-local isn't running.
	if out := mustCall(t, cs, "status", nil); !strings.Contains(out, `"start": "stackyard aws start"`) {
		t.Errorf("status of both: %s", out)
	}
	if out := mustCall(t, cs, "list_scopes", nil); !strings.Contains(out, `"test-project"`) || !strings.Contains(out, `"000000000000"`) {
		t.Errorf("list_scopes: %s", out)
	}
	if out := mustCall(t, cs, "resources", map[string]any{"cloud": "gcp", "section": "buckets"}); !strings.Contains(out, "agent-bucket") {
		t.Errorf("resources: %s", out)
	}
	if out, isErr := callTool(t, cs, "resources", map[string]any{"cloud": "gcp", "section": "nonsense"}); !isErr || !strings.Contains(out, `no section "nonsense"`) {
		t.Errorf("resources with a wrong section: isErr=%v %s", isErr, out)
	}
	if out, isErr := callTool(t, cs, "resources", map[string]any{"cloud": "gcp", "project": "NOT A PROJECT"}); !isErr {
		t.Errorf("an invalid project was accepted: %s", out)
	}
	if out, isErr := callTool(t, cs, "resources", map[string]any{"cloud": "aws"}); !isErr || !strings.Contains(out, "aws-local isn't running. Start it with `stackyard aws start`.") {
		t.Errorf("aws resources while aws-local is stopped: isErr=%v %s", isErr, out)
	}

	// Logs: write two entries through Cloud Logging's API, read one back by filter.
	write := func(severity, msg string) {
		body := fmt.Sprintf(`{"entries":[{"logName":"projects/test-project/logs/agent","resource":{"type":"global"},"severity":%q,"textPayload":%q}]}`, severity, msg)
		res, err := http.Post(rs.URL("logging")+"/v2/entries:write", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("write log: %d", res.StatusCode)
		}
	}
	write("INFO", "all quiet")
	write("ERROR", "the payment failed")
	logs := mustCall(t, cs, "read_logs", map[string]any{"cloud": "gcp", "filter": "severity>=ERROR"})
	if !strings.Contains(logs, "the payment failed") || strings.Contains(logs, "all quiet") {
		t.Errorf("read_logs with a filter: %s", logs)
	}
	if all := mustCall(t, cs, "read_logs", map[string]any{"cloud": "gcp", "limit": 10}); !strings.Contains(all, "all quiet") || !strings.Contains(all, "the payment failed") {
		t.Errorf("read_logs: %s", all)
	}

	env := mustCall(t, cs, "env", map[string]any{"cloud": "gcp"})
	if !strings.Contains(env, "export STORAGE_EMULATOR_HOST='http://localhost:"+strconv.Itoa(s.base+1)+"'") || !strings.Contains(env, "export CLOUDSDK_CORE_PROJECT='test-project'") {
		t.Errorf("env:\n%s", env)
	}

	// Snapshot, reset and restore, while the stack runs.
	if out := mustCall(t, cs, "snapshot_save", map[string]any{"name": "agent-base"}); !strings.Contains(out, `"project": "test-project"`) {
		t.Errorf("snapshot_save: %s", out)
	}
	if out := mustCall(t, cs, "snapshot_list", nil); !strings.Contains(out, "agent-base") {
		t.Errorf("snapshot_list: %s", out)
	}
	if out := mustCall(t, hs, "reset", map[string]any{"cloud": "gcp", "project": "test-project"}); !strings.Contains(out, "Deleted all state for project test-project") {
		t.Errorf("reset: %s", out)
	}
	if bucketExists(t, s, "agent-bucket") {
		t.Error("the bucket survived reset")
	}
	if out := mustCall(t, hs, "snapshot_restore", map[string]any{"name": "agent-base"}); !strings.Contains(out, "agent-base") {
		t.Errorf("snapshot_restore: %s", out)
	}
	if !bucketExists(t, s, "agent-bucket") {
		t.Error("the bucket is missing after snapshot_restore")
	}
	if out, isErr := callTool(t, cs, "snapshot_restore", map[string]any{"name": "missing"}); !isErr || !strings.Contains(out, "Snapshot missing not found") {
		t.Errorf("restore of a missing snapshot: isErr=%v %s", isErr, out)
	}

	s.stop()
}

func sorted(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return out
}
