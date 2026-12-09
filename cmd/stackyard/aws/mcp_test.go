package aws

// The MCP server (pkg/agent) through the SDK's client over an in-memory
// transport, against a real aws-local, with gcp-local stopped. The tools'
// logic is tested in pkg/agent against fake consoles; this checks they're
// wired to a real aws-local and answer an agent.

import (
	"context"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

func TestMCPTools(t *testing.T) {
	inst := startInstance(t)
	t.Setenv(awslocal.EnvHome, inst.home)
	t.Setenv(gcplocal.EnvHome, t.TempDir()) // gcp-local isn't running

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serverEnd, clientEnd := mcp.NewInMemoryTransports()
	go newMCPServer(filepath.Join(inst.home, "config.json"), gcplocal.DefaultConfigPath()).Run(ctx, serverEnd)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, clientEnd, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	call := func(name string, args map[string]any) (string, bool) {
		t.Helper()
		cctx, ccancel := context.WithTimeout(ctx, time.Minute) // a backstop
		defer ccancel()
		res, err := cs.CallTool(cctx, &mcp.CallToolParams{Name: name, Arguments: args})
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
	ok := func(name string, args map[string]any) string {
		t.Helper()
		out, isErr := call(name, args)
		if isErr {
			t.Fatalf("%s reported an error: %s", name, out)
		}
		return out
	}
	// Resources made through the console's call endpoint, as an SDK would.
	op := func(service, operation, body string) {
		t.Helper()
		res, err := http.Post(inst.url+"/_aws-local/api/v1/call/"+service+"/"+operation, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s %s: %d", service, operation, res.StatusCode)
		}
	}
	op("sqs", "CreateQueue", `{"QueueName":"agent-orders"}`)
	op("logs", "CreateLogGroup", `{"logGroupName":"/agent/app"}`)
	op("logs", "CreateLogStream", `{"logGroupName":"/agent/app","logStreamName":"web"}`)
	op("logs", "PutLogEvents", `{"logGroupName":"/agent/app","logStreamName":"web","logEvents":[{"timestamp":`+strconv.FormatInt(time.Now().UnixMilli(), 10)+`,"message":"all quiet"},{"timestamp":`+strconv.FormatInt(time.Now().UnixMilli(), 10)+`,"message":"ERROR the payment failed"}]}`)
	op("sns", "Publish", `{"PhoneNumber":"+15555550100","Message":"Your code is 123456"}`)

	if out := ok("status", nil); !strings.Contains(out, `"start": "stackyard gcp start"`) || !strings.Contains(out, `"endpoint": "`+inst.url+`"`) {
		t.Errorf("status of both: %s", out)
	}
	if out := ok("resources", map[string]any{"cloud": "aws"}); !strings.Contains(out, `"sqs": {`) {
		t.Errorf("resources: %s", out)
	}
	if out := ok("resources", map[string]any{"cloud": "aws", "section": "sqs"}); !strings.Contains(out, "agent-orders") {
		t.Errorf("resources of sqs: %s", out)
	}
	logs := ok("read_logs", map[string]any{"cloud": "aws", "group": "/agent/app", "filter": "ERROR"})
	if !strings.Contains(logs, "the payment failed") || strings.Contains(logs, "all quiet") {
		t.Errorf("read_logs with a pattern: %s", logs)
	}
	if out := ok("read_outbox", map[string]any{"cloud": "aws", "service": "sns"}); !strings.Contains(out, "Your code is 123456") {
		t.Errorf("read_outbox: %s", out)
	}
	if out := ok("env", map[string]any{"cloud": "aws"}); !strings.Contains(out, "export AWS_ENDPOINT_URL='"+inst.url+"'") {
		t.Errorf("env:\n%s", out)
	}
	if out, isErr := call("reset", map[string]any{"cloud": "aws"}); !isErr || !strings.Contains(out, "aws-local is running") || !strings.Contains(out, "Stop it with `stackyard aws stop`, then reset") {
		t.Errorf("reset while running: isErr=%v %s", isErr, out)
	}
	// gcp-local is stopped, and this binary doesn't carry its services.
	if out, isErr := call("reset", map[string]any{"cloud": "gcp"}); !isErr || !strings.Contains(out, "resets and snapshots go through a running gcp-local") {
		t.Errorf("gcp reset from aws-local: isErr=%v %s", isErr, out)
	}
	if out, isErr := call("resources", map[string]any{"cloud": "gcp"}); !isErr || !strings.Contains(out, "gcp-local isn't running") {
		t.Errorf("gcp resources: isErr=%v %s", isErr, out)
	}
	// The running edge serves the same tools over HTTP.
	hs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: inst.url + mcpPath}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hs.Close()
	res, err := hs.CallTool(ctx, &mcp.CallToolParams{Name: "read_outbox", Arguments: map[string]any{"cloud": "aws", "service": "sns"}})
	if err != nil || res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "Your code is 123456") {
		t.Errorf("read_outbox over HTTP: %v %+v", err, res)
	}
	listed, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	if got := strings.Join(names, " "); got != "env list_scopes read_logs read_outbox reset resources snapshot_list snapshot_restore snapshot_save status" {
		t.Errorf("tools = %s: both binaries serve the same set", got)
	}
}
