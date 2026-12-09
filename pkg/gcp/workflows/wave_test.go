package workflows

import (
	"context"
	"net/http"
	"reflect"
	"testing"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/workflows/apiv1/workflowspb"
	"cloud.google.com/go/workflows/executions/apiv1/executionspb"
	wfexec "google.golang.org/api/workflowexecutions/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
)

func TestWorkflowFilterFields(t *testing.T) {
	now := timestamppb.New(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	all := []*workflowspb.Workflow{
		{Name: "orders", State: workflowspb.Workflow_ACTIVE, CreateTime: now, Labels: map[string]string{"team": "shop"}},
		{Name: "returns", State: workflowspb.Workflow_ACTIVE, CreateTime: now, Labels: map[string]string{"team": "support"}},
	}
	got, err := filterItems(all, `state = ACTIVE AND createTime >= "2026-12-01T00:00:00Z" AND NOT (labels.team = support OR name = archive)`, workflowFilterSchema, workflowFields)
	if err != nil || len(got) != 1 || got[0].Name != "orders" {
		t.Fatalf("workflows: %v %v", got, err)
	}
	runs := []*executionspb.Execution{
		{Name: "a", State: executionspb.Execution_SUCCEEDED, StartTime: now, Labels: map[string]string{"team": "shop"}},
		{Name: "b", State: executionspb.Execution_FAILED, StartTime: now},
	}
	executions, err := filterItems(runs, `(state = FAILED OR labels.team = shop) AND create_time < "2027-01-01"`, executionFilterSchema, executionFields)
	if err != nil || len(executions) != 2 {
		t.Fatalf("executions: %v %v", executions, err)
	}
	if _, err := filterItems(runs, `unknown = "field"`, executionFilterSchema, executionFields); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown field: %v", err)
	}
}

const unnamedWorkflow = `
main:
  steps:
    - choose:
        switch:
          - condition: false
            return: wrong
          - condition: true
            assign: [{answer: 42}]
    - finish:
        try:
          return: ${answer}
        except:
          return: wrong
`

func TestUnnamedStepNamesAndNavigation(t *testing.T) {
	p, err := Parse(unnamedWorkflow)
	if err != nil {
		t.Fatal(err)
	}
	m := NewMachine(p, &Env{})
	if _, err := m.Run(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	entries := m.History()
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Step)
	}
	want := []string{"choose", "choose", "choose", "choose.condition2", "finish", "finish", "finish.try"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("names = %v, want %v", names, want)
	}
	if got := entries[2].Navigation; !reflect.DeepEqual(got, navigationInfo{Parent: "1", Children: []string{"4"}, Next: "4", Previous: "2"}) {
		t.Fatalf("condition navigation = %+v", got)
	}
	if got := entries[3].Navigation; !reflect.DeepEqual(got, navigationInfo{Parent: "3", Next: "5", Previous: "3"}) {
		t.Fatalf("assign navigation = %+v", got)
	}
}

func TestStepEntriesWithExecutionHistoryLevel(t *testing.T) {
	e := newEnv(t)
	flow := e.deploy("orders", unnamedWorkflow, func(w *workflowspb.Workflow) {
		w.ExecutionHistoryLevel = workflowspb.ExecutionHistoryLevel_EXECUTION_HISTORY_DETAILED
	})
	api := e.api().Projects.Locations.Workflows.Executions
	for _, level := range []string{"", "EXECUTION_HISTORY_BASIC"} {
		e.clock.Advance(time.Second)
		run, err := api.Create(flow.Name, &wfexec.Execution{ExecutionHistoryLevel: level}).Do()
		if err != nil {
			t.Fatal(err)
		}
		e.waitDone(run.Name)
		entries, err := api.StepEntries.List(run.Name).Do()
		if err != nil || len(entries.StepEntries) != 7 {
			t.Fatalf("step entries: %v %v", entries, err)
		}
		assign, err := api.StepEntries.Get(entries.StepEntries[3].Name).Do()
		if err != nil || assign.Step != "choose.condition2" || assign.NavigationInfo.Parent != 3 || assign.NavigationInfo.Next != 5 {
			t.Fatalf("assign step: %+v %v", assign, err)
		}
		if level == "" && (assign.VariableData == nil || string(assign.VariableData.Variables) != `{"answer":42}`) {
			t.Fatalf("detailed variables: %+v", assign.VariableData)
		}
		if level != "" && assign.VariableData != nil {
			t.Fatalf("basic variables: %+v", assign.VariableData)
		}
	}
}

func TestCallbackRequiresPermissionUnderEnforcement(t *testing.T) {
	dir := t.TempDir()
	guard := iamcheck.New(iamcheck.Options{StateDir: dir, Tokens: iamcheck.NewTokens(nil, nil)})
	t.Cleanup(func() { guard.Close() })
	e := newEnv(t, func(o *Options) { o.CallbackGuard = guard })
	workflow := e.deploy("orders", callbackFlow)
	db, err := gcplocal.OpenProjectDB(dir, "my-project")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := iampolicy.Migrate(db); err != nil {
		t.Fatal(err)
	}
	if _, err := iampolicy.Set(db, workflow.Name, &iampb.Policy{Bindings: []*iampb.Binding{
		{Role: "roles/workflows.invoker", Members: []string{"user:allowed@example.com"}},
	}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	ex := e.start("")
	e.clock.waitSleepers(t, 1)
	cb := e.waitCallback(ex.Name, 1, 0)
	url := e.srv.URL + "/v1/" + cb.Name
	if got := e.post(url, "POST", "", ""); got.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous callback: %s", got.Status)
	}
	if got := e.post(url, "POST", "", "", "Authorization", "Bearer gcp-local:user:denied@example.com"); got.StatusCode != http.StatusForbidden {
		t.Fatalf("callback without permission: %s", got.Status)
	}
	if got := e.post(url, "POST", "application/json", `{"ok":true}`, "Authorization", "Bearer gcp-local:user:allowed@example.com", "X-Test", "ok"); got.StatusCode != http.StatusOK {
		t.Fatalf("authorized callback: %s", got.Status)
	}
	if got := e.waitDone(ex.Name); got.State != executionspb.Execution_SUCCEEDED {
		t.Fatalf("callback result: %v", got)
	}
}
