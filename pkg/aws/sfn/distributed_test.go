package sfn_test

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3sdk "github.com/aws/aws-sdk-go-v2/service/s3"
	sdk "github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
)

func (e testEnv) bucket(t *testing.T, name string, objects map[string]string) {
	t.Helper()
	checked[*s3sdk.CreateBucketOutput](t)(e.s3.CreateBucket(t.Context(), &s3sdk.CreateBucketInput{Bucket: aws.String(name)}))
	for key, body := range objects {
		checked[*s3sdk.PutObjectOutput](t)(e.s3.PutObject(t.Context(), &s3sdk.PutObjectInput{Bucket: aws.String(name), Key: aws.String(key), Body: strings.NewReader(body)}))
	}
}

func (e testEnv) object(t *testing.T, bucket, key string) string {
	t.Helper()
	out := checked[*s3sdk.GetObjectOutput](t)(e.s3.GetObject(t.Context(), &s3sdk.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}))
	defer out.Body.Close()
	raw, err := io.ReadAll(out.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func eventTypes(events []types.HistoryEvent) []string {
	var kinds []string
	for _, event := range events {
		kinds = append(kinds, string(event.Type))
	}
	return kinds
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestJSONataWorkflow(t *testing.T) {
	e := setup(t, nil)
	e.bucket(t, "jsonata-objects", nil)
	arn := e.create(t, "jsonata", `{
 "QueryLanguage":"JSONata","StartAt":"Prepare","States":{
  "Prepare":{"Type":"Pass","Assign":{"limit":"{% $states.input.limit %}","tag":"fixed"},"Output":{"values":"{% $states.input.values %}"},"Next":"Store"},
  "Store":{"Type":"Task","Resource":"arn:aws:states:::aws-sdk:s3:putObject",
   "Arguments":{"Bucket":"jsonata-objects","Key":"{% 'sum-' & $string($sum($states.input.values)) %}","Body":"{% $base64encode('payload') %}"},
   "Assign":{"etag":"{% $states.result.ETag %}"},"Output":"{% $states.input %}","Next":"Pause"},
  "Pause":{"Type":"Wait","Seconds":"{% $limit %}","Next":"Route"},
  "Route":{"Type":"Choice","Choices":[
    {"Condition":"{% $sum($states.input.values) > 10 %}","Next":"Large","Output":{"size":"large","total":"{% $sum($states.input.values) %}","tag":"{% $tag %}"},"Assign":{"branch":"large"}}],
   "Default":"Small"},
  "Large":{"Type":"Pass","Output":{"size":"{% $states.input.size %}","total":"{% $states.input.total %}","branch":"{% $branch %}","hasEtag":"{% $exists($etag) %}","started":"{% $now() %}"},"End":true},
  "Small":{"Type":"Succeed"}
 }}`, types.StateMachineTypeStandard)
	execution := e.start(t, arn, `{"limit":2,"values":[4,5,6]}`)
	var out *sdk.DescribeExecutionOutput
	e.pump(t, func() bool {
		e.clock.Advance(time.Second)
		out = e.describe(t, execution)
		return out.Status != types.ExecutionStatusRunning
	})
	var got map[string]any
	if err := json.Unmarshal([]byte(aws.ToString(out.Output)), &got); err != nil {
		t.Fatal(err)
	}
	if out.Status != types.ExecutionStatusSucceeded || got["size"] != "large" || got["total"] != 15.0 || got["branch"] != "large" || got["hasEtag"] != true {
		t.Fatalf("execution = %s, output = %s", out.Status, aws.ToString(out.Output))
	}
	if started, _ := got["started"].(string); !strings.HasPrefix(started, "2026-12-04T12:00:") {
		t.Fatalf("$now() should follow the service clock, got %v", got["started"])
	}
	if stored := e.object(t, "jsonata-objects", "sum-15"); stored != "payload" {
		t.Fatalf("stored object = %q", stored)
	}

	// A smaller sum takes the default branch and passes its input on.
	execution = e.start(t, arn, `{"limit":1,"values":[1]}`)
	e.pump(t, func() bool {
		e.clock.Advance(time.Second)
		out = e.describe(t, execution)
		return out.Status != types.ExecutionStatusRunning
	})
	if out.Status != types.ExecutionStatusSucceeded || aws.ToString(out.Output) != `{"values":[1]}` {
		t.Fatalf("small = %s, %s", out.Status, aws.ToString(out.Output))
	}
}

func TestJSONataExpressionFailureIsCatchable(t *testing.T) {
	e := setup(t, nil)
	arn := e.create(t, "jsonata-catch", `{"QueryLanguage":"JSONata","StartAt":"Add","States":{
 "Add":{"Type":"Pass","Output":"{% $states.input.a + $states.input.b %}","Next":"Done"},
 "Done":{"Type":"Succeed"}}}`, types.StateMachineTypeStandard)
	out := e.complete(t, e.start(t, arn, `{"a":1,"b":"x"}`))
	if out.Status != types.ExecutionStatusFailed || aws.ToString(out.Error) != "States.QueryEvaluationError" {
		t.Fatalf("execution = %s, error %s", out.Status, aws.ToString(out.Error))
	}
}

func TestJSONataDefinitionValidation(t *testing.T) {
	e := setup(t, nil)
	for definition, want := range map[string]string{
		`{"QueryLanguage":"JSONata","StartAt":"A","States":{"A":{"Type":"Pass","ResultPath":"$.x","End":true}}}`:   "ResultPath is not supported when QueryLanguage is JSONata",
		`{"StartAt":"A","States":{"A":{"Type":"Pass","Output":"{% 1 %}","End":true}}}`:                             "Output is only supported when QueryLanguage is JSONata",
		`{"QueryLanguage":"JSONata","StartAt":"A","States":{"A":{"Type":"Pass","Output":"{% 1 + %}","End":true}}}`: "Invalid JSONata expression",
	} {
		out := checked[*sdk.ValidateStateMachineDefinitionOutput](t)(e.sdk.ValidateStateMachineDefinition(t.Context(), &sdk.ValidateStateMachineDefinitionInput{Definition: aws.String(definition)}))
		if out.Result != types.ValidateStateMachineDefinitionResultCodeFail || len(out.Diagnostics) == 0 || !strings.Contains(aws.ToString(out.Diagnostics[0].Message), want) {
			t.Errorf("%s: %+v", definition, out)
		}
		_, err := e.sdk.CreateStateMachine(t.Context(), &sdk.CreateStateMachineInput{Name: aws.String("rejected"), Definition: aws.String(definition), RoleArn: aws.String(role)})
		if err == nil || !strings.Contains(err.Error(), "InvalidDefinition") {
			t.Errorf("CreateStateMachine(%s) = %v", definition, err)
		}
	}
}

func TestTestStateJSONata(t *testing.T) {
	e := setup(t, nil)
	out := checked[*sdk.TestStateOutput](t)(e.sdk.TestState(t.Context(), &sdk.TestStateInput{
		RoleArn: aws.String(role), InspectionLevel: types.InspectionLevelDebug,
		Definition: aws.String(`{"QueryLanguage":"JSONata","Type":"Choice","Choices":[{"Condition":"{% $states.input.price <= $limit %}","Next":"Buy","Output":{"buy":"{% $states.input.price %}"}}],"Default":"Wait"}`),
		Input:      aws.String(`{"price":8}`), Variables: aws.String(`{"limit":10}`),
	}))
	if out.Status != types.TestExecutionStatusSucceeded || aws.ToString(out.NextState) != "Buy" || aws.ToString(out.Output) != `{"buy":8}` {
		t.Fatalf("TestState = %+v, output %s", out, aws.ToString(out.Output))
	}
	out = checked[*sdk.TestStateOutput](t)(e.sdk.TestState(t.Context(), &sdk.TestStateInput{
		RoleArn:    aws.String(role),
		Definition: aws.String(`{"QueryLanguage":"JSONata","Type":"Pass","Output":"{% $states.input.missing %}","End":true}`),
		Input:      aws.String(`{}`),
	}))
	if out.Status != types.TestExecutionStatusFailed || aws.ToString(out.Error) != "States.QueryEvaluationError" {
		t.Fatalf("TestState failure = %+v", out)
	}
}

func TestDistributedMapOverPrefixWritesResults(t *testing.T) {
	e := setup(t, nil)
	e.bucket(t, "data", map[string]string{"in/a.txt": "a", "in/b.txt": "bb", "in/bad.txt": "x", "other/c.txt": "c"})
	e.bucket(t, "results", nil)
	arn := e.create(t, "fanout", `{"StartAt":"Fan","States":{"Fan":{"Type":"Map","Label":"Fan","MaxConcurrency":2,"ToleratedFailureCount":1,
 "ItemReader":{"Resource":"arn:aws:states:::s3:listObjectsV2","Parameters":{"Bucket":"data","Prefix":"in/"}},
 "ItemSelector":{"key.$":"$$.Map.Item.Value.Key","size.$":"$$.Map.Item.Value.Size"},
 "ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"Check","States":{
   "Check":{"Type":"Choice","Choices":[{"Variable":"$.key","StringMatches":"*bad*","Next":"Boom"}],"Default":"Ok"},
   "Boom":{"Type":"Fail","Error":"BadObject","Cause":"rejected"},
   "Ok":{"Type":"Pass","Parameters":{"seen.$":"$.key","size.$":"$.size"},"End":true}}},
 "ResultWriter":{"Resource":"arn:aws:states:::s3:putObject","Parameters":{"Bucket":"results","Prefix":"runs"}},
 "End":true}}}`, types.StateMachineTypeStandard)
	execution := e.start(t, arn, `{}`)
	out := e.complete(t, execution)
	if out.Status != types.ExecutionStatusSucceeded {
		t.Fatalf("execution = %s, %s %s", out.Status, aws.ToString(out.Error), aws.ToString(out.Cause))
	}
	var state struct {
		MapRunArn           string
		ResultWriterDetails struct{ Bucket, Key string }
	}
	if err := json.Unmarshal([]byte(aws.ToString(out.Output)), &state); err != nil {
		t.Fatal(err)
	}
	runID := state.MapRunArn[strings.LastIndex(state.MapRunArn, ":")+1:]
	if !strings.Contains(state.MapRunArn, ":mapRun:fanout/Fan:") || state.ResultWriterDetails.Bucket != "results" || state.ResultWriterDetails.Key != "runs/"+runID+"/manifest.json" {
		t.Fatalf("state output = %s", aws.ToString(out.Output))
	}

	var manifest struct {
		DestinationBucket string
		MapRunArn         string
		ResultFiles       map[string][]struct {
			Key  string
			Size int
		}
	}
	if err := json.Unmarshal([]byte(e.object(t, "results", state.ResultWriterDetails.Key)), &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.DestinationBucket != "results" || manifest.MapRunArn != state.MapRunArn || len(manifest.ResultFiles["SUCCEEDED"]) != 1 || len(manifest.ResultFiles["FAILED"]) != 1 || len(manifest.ResultFiles["PENDING"]) != 0 {
		t.Fatalf("manifest = %+v", manifest)
	}
	if manifest.ResultFiles["SUCCEEDED"][0].Key != "runs/"+runID+"/SUCCEEDED_0.json" {
		t.Fatalf("manifest files = %+v", manifest.ResultFiles)
	}
	read := func(kind string) []map[string]any {
		file := manifest.ResultFiles[kind][0]
		body := e.object(t, "results", file.Key)
		if len(body) != file.Size {
			t.Errorf("%s size = %d, manifest says %d", kind, len(body), file.Size)
		}
		var entries []map[string]any
		if err := json.Unmarshal([]byte(body), &entries); err != nil {
			t.Fatal(err)
		}
		return entries
	}
	succeeded, failed := read("SUCCEEDED"), read("FAILED")
	if len(succeeded) != 2 || len(failed) != 1 {
		t.Fatalf("succeeded = %v, failed = %v", succeeded, failed)
	}
	if succeeded[0]["Status"] != "SUCCEEDED" || !strings.HasPrefix(succeeded[0]["Output"].(string), `{"seen":"in/`) || succeeded[0]["Input"] == nil {
		t.Fatalf("succeeded[0] = %v", succeeded[0])
	}
	if failed[0]["Status"] != "FAILED" || failed[0]["Error"] != "BadObject" || failed[0]["Cause"] != "rejected" {
		t.Fatalf("failed[0] = %v", failed[0])
	}

	// The Map Run and its child executions are visible through the API.
	run := checked[*sdk.DescribeMapRunOutput](t)(e.sdk.DescribeMapRun(t.Context(), &sdk.DescribeMapRunInput{MapRunArn: aws.String(state.MapRunArn)}))
	if run.Status != types.MapRunStatusSucceeded || run.ItemCounts.Total != 3 || run.ItemCounts.Succeeded != 2 || run.ItemCounts.Failed != 1 || run.ItemCounts.Pending != 0 ||
		run.ExecutionCounts.Total != 3 || run.MaxConcurrency != 2 || run.ToleratedFailureCount != 1 || aws.ToString(run.ExecutionArn) != aws.ToString(execution) || run.StopDate == nil {
		t.Fatalf("map run = %+v, item counts %+v", run, run.ItemCounts)
	}
	list := checked[*sdk.ListMapRunsOutput](t)(e.sdk.ListMapRuns(t.Context(), &sdk.ListMapRunsInput{ExecutionArn: execution}))
	if len(list.MapRuns) != 1 || aws.ToString(list.MapRuns[0].MapRunArn) != state.MapRunArn {
		t.Fatalf("map runs = %+v", list.MapRuns)
	}
	children := checked[*sdk.ListExecutionsOutput](t)(e.sdk.ListExecutions(t.Context(), &sdk.ListExecutionsInput{MapRunArn: aws.String(state.MapRunArn)}))
	if len(children.Executions) != 3 {
		t.Fatalf("child executions = %d", len(children.Executions))
	}
	var statuses []string
	for _, child := range children.Executions {
		statuses = append(statuses, string(child.Status))
		if aws.ToString(child.MapRunArn) != state.MapRunArn || !strings.Contains(aws.ToString(child.StateMachineArn), ":stateMachine:fanout/Fan") {
			t.Fatalf("child = %+v", child)
		}
	}
	if !contains(statuses, "FAILED") || len(statuses) != 3 {
		t.Fatalf("child statuses = %v", statuses)
	}
	described := e.describe(t, children.Executions[0].ExecutionArn)
	if aws.ToString(described.MapRunArn) != state.MapRunArn {
		t.Fatalf("child describe = %+v", described)
	}
	kinds := eventTypes(e.history(t, execution))
	for _, want := range []string{"MapStateStarted", "MapRunStarted", "MapRunSucceeded", "MapStateSucceeded"} {
		if !contains(kinds, want) {
			t.Errorf("history lacks %s: %v", want, kinds)
		}
	}
	// The parent's own history has no per-iteration events.
	if contains(kinds, "MapIterationStarted") {
		t.Errorf("history = %v", kinds)
	}
}

func TestDistributedMapReadsCSVInBatches(t *testing.T) {
	e := setup(t, nil)
	e.bucket(t, "tables", map[string]string{"people.csv": "id,name\n1,ada\n2,\"grace, h\"\n3,linus\n"})
	arn := e.create(t, "csv", `{"QueryLanguage":"JSONata","StartAt":"Read","States":{"Read":{"Type":"Map",
 "ItemReader":{"Resource":"arn:aws:states:::s3:getObject","ReaderConfig":{"InputType":"CSV","CSVHeaderLocation":"FIRST_ROW"},"Arguments":{"Bucket":"tables","Key":"people.csv"}},
 "ItemBatcher":{"MaxItemsPerBatch":2,"BatchInput":{"source":"{% $states.input.source %}"}},
 "ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"EXPRESS"},"StartAt":"Count","States":{
   "Count":{"Type":"Pass","Output":{"count":"{% $count($states.input.Items) %}","source":"{% $states.input.BatchInput.source %}","names":"{% $states.input.Items.name %}"},"End":true}}},
 "Output":"{% $states.result %}","End":true}}}`, types.StateMachineTypeStandard)
	out := e.complete(t, e.start(t, arn, `{"source":"upload"}`))
	want := `[{"count":2,"names":["ada","grace, h"],"source":"upload"},{"count":1,"names":"linus","source":"upload"}]`
	if out.Status != types.ExecutionStatusSucceeded || aws.ToString(out.Output) != want {
		t.Fatalf("execution = %s (%s %s), output %s", out.Status, aws.ToString(out.Error), aws.ToString(out.Cause), aws.ToString(out.Output))
	}
}

func TestDistributedMapStopsPastTheFailureThreshold(t *testing.T) {
	e := setup(t, nil)
	arn := e.create(t, "threshold", `{"StartAt":"Fan","States":{"Fan":{"Type":"Map","ItemsPath":"$.items","MaxConcurrency":1,"ToleratedFailurePercentage":10,
 "ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"Check","States":{
   "Check":{"Type":"Choice","Choices":[{"Variable":"$","NumericEquals":0,"Next":"Boom"}],"Default":"Ok"},
   "Boom":{"Type":"Fail","Error":"Zero"},"Ok":{"Type":"Succeed"}}},
 "End":true}}}`, types.StateMachineTypeStandard)
	execution := e.start(t, arn, `{"items":[1,0,2,0,4,5,6,7,8,9]}`)
	out := e.complete(t, execution)
	if out.Status != types.ExecutionStatusFailed || aws.ToString(out.Error) != "States.ExceedToleratedFailureThreshold" {
		t.Fatalf("execution = %s, error %s", out.Status, aws.ToString(out.Error))
	}
	runs := checked[*sdk.ListMapRunsOutput](t)(e.sdk.ListMapRuns(t.Context(), &sdk.ListMapRunsInput{ExecutionArn: execution}))
	run := checked[*sdk.DescribeMapRunOutput](t)(e.sdk.DescribeMapRun(t.Context(), &sdk.DescribeMapRunInput{MapRunArn: runs.MapRuns[0].MapRunArn}))
	// One failed item in ten is tolerated; the run stops when the second fails.
	if run.Status != types.MapRunStatusFailed || run.ItemCounts.Failed != 2 || run.ItemCounts.Pending != 6 || run.ItemCounts.Succeeded != 2 {
		t.Fatalf("map run = %+v, counts %+v", run, run.ItemCounts)
	}
	if kinds := eventTypes(e.history(t, execution)); !contains(kinds, "MapRunFailed") || !contains(kinds, "MapStateFailed") {
		t.Fatalf("history = %v", kinds)
	}
}

func TestUpdateMapRunChangesConcurrencyOfARunningRun(t *testing.T) {
	e := setup(t, nil)
	arn := e.create(t, "slow", `{"StartAt":"Fan","States":{"Fan":{"Type":"Map","ItemsPath":"$.items","MaxConcurrency":1,
 "ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"Hold","States":{
   "Hold":{"Type":"Wait","Seconds":10,"End":true}}},
 "End":true}}}`, types.StateMachineTypeStandard)
	execution := e.start(t, arn, `{"items":[1,2,3,4]}`)
	var run *sdk.DescribeMapRunOutput
	describe := func() *sdk.DescribeMapRunOutput {
		runs := checked[*sdk.ListMapRunsOutput](t)(e.sdk.ListMapRuns(t.Context(), &sdk.ListMapRunsInput{ExecutionArn: execution}))
		if len(runs.MapRuns) != 1 {
			return nil
		}
		return checked[*sdk.DescribeMapRunOutput](t)(e.sdk.DescribeMapRun(t.Context(), &sdk.DescribeMapRunInput{MapRunArn: runs.MapRuns[0].MapRunArn}))
	}
	e.pump(t, func() bool { run = describe(); return run != nil && run.ItemCounts.Running == 1 })
	if run.Status != types.MapRunStatusRunning || run.ItemCounts.Pending != 3 || run.ItemCounts.Total != 4 || run.MaxConcurrency != 1 {
		t.Fatalf("running map run = %+v, counts %+v", run, run.ItemCounts)
	}
	checked[*sdk.UpdateMapRunOutput](t)(e.sdk.UpdateMapRun(t.Context(), &sdk.UpdateMapRunInput{MapRunArn: run.MapRunArn, MaxConcurrency: aws.Int32(4)}))
	e.pump(t, func() bool { run = describe(); return run.ItemCounts.Running == 4 })
	if run.MaxConcurrency != 4 || run.ItemCounts.Pending != 0 {
		t.Fatalf("after update = %+v, counts %+v", run, run.ItemCounts)
	}
	if _, err := e.sdk.UpdateMapRun(t.Context(), &sdk.UpdateMapRunInput{MapRunArn: run.MapRunArn, ToleratedFailurePercentage: aws.Float32(101)}); err == nil || !strings.Contains(err.Error(), "ValidationException") {
		t.Fatalf("invalid update = %v", err)
	}
	e.clock.Advance(10 * time.Second)
	out := e.complete(t, execution)
	if out.Status != types.ExecutionStatusSucceeded {
		t.Fatalf("execution = %s", out.Status)
	}
	if run = describe(); run.Status != types.MapRunStatusSucceeded || run.ItemCounts.Succeeded != 4 || run.ItemCounts.Running != 0 {
		t.Fatalf("finished map run = %+v, counts %+v", run, run.ItemCounts)
	}
}

func TestStoppingAnExecutionAbortsItsMapRun(t *testing.T) {
	e := setup(t, nil)
	arn := e.create(t, "stoppable", `{"StartAt":"Fan","States":{"Fan":{"Type":"Map","ItemsPath":"$.items",
 "ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"Hold","States":{
   "Hold":{"Type":"Wait","Seconds":60,"End":true}}},
 "End":true}}}`, types.StateMachineTypeStandard)
	execution := e.start(t, arn, `{"items":[1,2]}`)
	var runs *sdk.ListMapRunsOutput
	e.pump(t, func() bool {
		runs = checked[*sdk.ListMapRunsOutput](t)(e.sdk.ListMapRuns(t.Context(), &sdk.ListMapRunsInput{ExecutionArn: execution}))
		return len(runs.MapRuns) == 1
	})
	checked[*sdk.StopExecutionOutput](t)(e.sdk.StopExecution(t.Context(), &sdk.StopExecutionInput{ExecutionArn: execution}))
	run := checked[*sdk.DescribeMapRunOutput](t)(e.sdk.DescribeMapRun(t.Context(), &sdk.DescribeMapRunInput{MapRunArn: runs.MapRuns[0].MapRunArn}))
	if run.Status != types.MapRunStatusAborted {
		t.Fatalf("map run = %+v", run)
	}
	children := checked[*sdk.ListExecutionsOutput](t)(e.sdk.ListExecutions(t.Context(), &sdk.ListExecutionsInput{MapRunArn: runs.MapRuns[0].MapRunArn}))
	for _, child := range children.Executions {
		if child.Status != types.ExecutionStatusAborted {
			t.Fatalf("child = %+v", child)
		}
	}
	if len(children.Executions) != 2 {
		t.Fatalf("children = %d", len(children.Executions))
	}
}

func TestUnknownMapRun(t *testing.T) {
	e := setup(t, nil)
	_, err := e.sdk.DescribeMapRun(t.Context(), &sdk.DescribeMapRunInput{MapRunArn: aws.String("arn:aws:states:us-east-1:000000000000:mapRun:none/none:id")})
	if err == nil || !strings.Contains(err.Error(), "ResourceNotFound") {
		t.Fatalf("err = %v", err)
	}
}
