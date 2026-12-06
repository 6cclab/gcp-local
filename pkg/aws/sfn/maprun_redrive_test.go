package sfn_test

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3sdk "github.com/aws/aws-sdk-go-v2/service/s3"
	sdk "github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
)

func TestRedriveRerunsOnlyTheFailedAndUnstartedChildren(t *testing.T) {
	e := setup(t, nil)
	e.bucket(t, "ready", map[string]string{"a": "1"})
	// Each child checks that its object exists, so it fails until the test adds it.
	arn := e.create(t, "redrive-map", `{"StartAt":"Fan","States":{"Fan":{"Type":"Map","ItemsPath":"$.keys","MaxConcurrency":1,
 "ItemSelector":{"key.$":"$$.Map.Item.Value"},
 "ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"Check","States":{
   "Check":{"Type":"Task","Resource":"arn:aws:states:::aws-sdk:s3:headObject","Parameters":{"Bucket":"ready","Key.$":"$.key"},"ResultSelector":{"found.$":"$.ContentLength"},"End":true}}},
 "End":true}}}`, types.StateMachineTypeStandard)
	execution := e.start(t, arn, `{"keys":["a","b","c","d"]}`)
	failed := e.complete(t, execution)
	if failed.Status != types.ExecutionStatusFailed || aws.ToString(failed.Error) != "States.ExceedToleratedFailureThreshold" {
		t.Fatalf("first run = %s, %s: %s", failed.Status, aws.ToString(failed.Error), aws.ToString(failed.Cause))
	}
	runs := checked[*sdk.ListMapRunsOutput](t)(e.sdk.ListMapRuns(t.Context(), &sdk.ListMapRunsInput{ExecutionArn: execution}))
	runArn := runs.MapRuns[0].MapRunArn
	describeRun := func() *sdk.DescribeMapRunOutput {
		return checked[*sdk.DescribeMapRunOutput](t)(e.sdk.DescribeMapRun(t.Context(), &sdk.DescribeMapRunInput{MapRunArn: runArn}))
	}
	before := describeRun()
	if before.Status != types.MapRunStatusFailed || before.ItemCounts.Succeeded != 1 || before.ItemCounts.Failed != 1 || before.ItemCounts.Pending != 2 || before.RedriveCount != nil && *before.RedriveCount != 0 {
		t.Fatalf("failed run = %+v, counts %+v", before, before.ItemCounts)
	}
	if children := checked[*sdk.ListExecutionsOutput](t)(e.sdk.ListExecutions(t.Context(), &sdk.ListExecutionsInput{MapRunArn: runArn})); len(children.Executions) != 2 {
		t.Fatalf("children before the redrive = %d", len(children.Executions))
	}

	// Add the missing objects and redrive the parent.
	for _, key := range []string{"b", "c", "d"} {
		checked[*s3sdk.PutObjectOutput](t)(e.s3.PutObject(t.Context(), &s3sdk.PutObjectInput{Bucket: aws.String("ready"), Key: aws.String(key), Body: strings.NewReader("x")}))
	}
	checked[*sdk.RedriveExecutionOutput](t)(e.sdk.RedriveExecution(t.Context(), &sdk.RedriveExecutionInput{ExecutionArn: execution}))
	during := describeRun()
	if during.Status != types.MapRunStatusRunning || during.RedriveCount == nil || *during.RedriveCount != 1 || during.RedriveDate == nil || during.ItemCounts.Succeeded != 1 {
		t.Fatalf("redriving run = %+v, counts %+v", during, during.ItemCounts)
	}
	if aws.ToInt64(during.ItemCounts.PendingRedrive)+during.ItemCounts.Running+during.ItemCounts.Pending+during.ItemCounts.Succeeded != 4 {
		t.Fatalf("redriving counts = %+v", during.ItemCounts)
	}
	out := e.complete(t, execution)
	if out.Status != types.ExecutionStatusSucceeded || aws.ToString(out.Output) != `[{"found":1},{"found":1},{"found":1},{"found":1}]` {
		t.Fatalf("redriven execution = %s, %s: %s, output %s", out.Status, aws.ToString(out.Error), aws.ToString(out.Cause), aws.ToString(out.Output))
	}
	runs = checked[*sdk.ListMapRunsOutput](t)(e.sdk.ListMapRuns(t.Context(), &sdk.ListMapRunsInput{ExecutionArn: execution}))
	if len(runs.MapRuns) != 1 || aws.ToString(runs.MapRuns[0].MapRunArn) != aws.ToString(runArn) {
		t.Fatalf("the redrive started a new Map Run: %+v", runs.MapRuns)
	}
	after := describeRun()
	if after.Status != types.MapRunStatusSucceeded || *after.RedriveCount != 1 || after.ItemCounts.Total != 4 || after.ItemCounts.Succeeded != 4 || after.ItemCounts.Failed != 0 || after.ItemCounts.Pending != 0 || aws.ToInt64(after.ItemCounts.PendingRedrive) != 0 ||
		after.ExecutionCounts.Succeeded != 4 || after.StopDate == nil {
		t.Fatalf("redriven run = %+v, counts %+v, executions %+v", after, after.ItemCounts, after.ExecutionCounts)
	}
	// The first child ran once. The failed one was redriven in place, and the
	// other two started once, in the redrive.
	children := checked[*sdk.ListExecutionsOutput](t)(e.sdk.ListExecutions(t.Context(), &sdk.ListExecutionsInput{MapRunArn: runArn}))
	if len(children.Executions) != 4 {
		t.Fatalf("children = %d", len(children.Executions))
	}
	redriven := 0
	for _, child := range children.Executions {
		if child.Status != types.ExecutionStatusSucceeded {
			t.Errorf("child %s = %s", aws.ToString(child.Name), child.Status)
		}
		redriven += int(aws.ToInt32(child.RedriveCount))
	}
	if redriven != 1 {
		t.Errorf("total child redrives = %d, want 1", redriven)
	}
	kinds := eventTypes(e.history(t, execution))
	if !contains(kinds, "MapRunRedriven") || !contains(kinds, "ExecutionRedriven") {
		t.Errorf("history = %v", kinds)
	}
}
