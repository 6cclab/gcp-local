package sfn_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/sfn"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"

	"github.com/aws/aws-sdk-go-v2/aws"
	logssdk "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	lambdasdk "github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	s3sdk "github.com/aws/aws-sdk-go-v2/service/s3"
	sdk "github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	sqssdk "github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

const role = "arn:aws:iam::000000000000:role/workflow"

type testEnv struct {
	stack  *stack.Stack
	clock  *awstest.Clock
	sdk    *sdk.Client
	queues *sqssdk.Client
	lambda *lambdasdk.Client
	logs   *logssdk.Client
	s3     *s3sdk.Client
}

func checked[T any](t *testing.T) func(T, error) T {
	t.Helper()
	return func(value T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

func setup(t *testing.T, fake *containerstest.Runtime) testEnv {
	t.Helper()
	edge := awstest.New(t)
	clock := awstest.NewClock()
	if fake == nil {
		fake = containerstest.New()
	}
	st := checked[*stack.Stack](t)(stack.Open(&awslocal.Config{StateDir: edge.StateDir, DefaultRegion: awslocal.DefaultRegion}, stack.Options{Now: clock.Now, Runtime: fake}))
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	// Reuse the SDK credentials from awstest while serving the production stack.
	edge.Edge.Handle("states", st.Edge, sfn.TargetPrefix)
	edge.Edge.Handle("sqs", st.Edge, "AmazonSQS")
	edge.Edge.Handle("lambda", st.Edge)
	edge.Edge.Handle("s3", st.Edge)
	edge.Edge.Handle("logs", st.Edge, "Logs_20140328")
	st.SetEndpoint(edge.URL)
	service := stack.Get[*sfn.Service](st, "states")
	var ids int
	service.SetRandom(func() float64 { return .5 }, func() string { ids++; return "fixed-" + time.Duration(ids).String() })
	return testEnv{st, clock, sdk.NewFromConfig(edge.Config(), localSyncEndpoint), sqssdk.NewFromConfig(edge.Config()), lambdasdk.NewFromConfig(edge.Config()), logssdk.NewFromConfig(edge.Config()), s3sdk.NewFromConfig(edge.Config(), func(o *s3sdk.Options) { o.UsePathStyle = true })}
}

// The SDK adds a sync- hostname prefix for this operation.
func localSyncEndpoint(options *sdk.Options) {
	options.APIOptions = append(options.APIOptions, func(stack *middleware.Stack) error {
		return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("LocalSyncEndpoint", func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
			return next.HandleInitialize(smithyhttp.DisableEndpointHostPrefix(ctx, true), in)
		}), middleware.Before)
	})
}

func (e testEnv) create(t *testing.T, name, definition string, kind types.StateMachineType) *string {
	t.Helper()
	return checked[*sdk.CreateStateMachineOutput](t)(e.sdk.CreateStateMachine(t.Context(), &sdk.CreateStateMachineInput{
		Name: aws.String(name), Definition: aws.String(definition), RoleArn: aws.String(role), Type: kind,
	})).StateMachineArn
}
func (e testEnv) start(t *testing.T, arn *string, input string) *string {
	t.Helper()
	return checked[*sdk.StartExecutionOutput](t)(e.sdk.StartExecution(t.Context(), &sdk.StartExecutionInput{StateMachineArn: arn, Input: aws.String(input)})).ExecutionArn
}
func (e testEnv) describe(t *testing.T, arn *string) *sdk.DescribeExecutionOutput {
	t.Helper()
	return checked[*sdk.DescribeExecutionOutput](t)(e.sdk.DescribeExecution(t.Context(), &sdk.DescribeExecutionInput{ExecutionArn: arn}))
}
func (e testEnv) history(t *testing.T, arn *string) []types.HistoryEvent {
	t.Helper()
	return checked[*sdk.GetExecutionHistoryOutput](t)(e.sdk.GetExecutionHistory(t.Context(), &sdk.GetExecutionHistoryInput{ExecutionArn: arn})).Events
}
func (e testEnv) pump(t *testing.T, ready func() bool) {
	t.Helper()
	for range 1000 {
		e.stack.Tick(t.Context())
		if ready() {
			return
		}
		runtime.Gosched()
	}
	t.Fatal("execution did not advance")
}
func (e testEnv) complete(t *testing.T, arn *string) *sdk.DescribeExecutionOutput {
	t.Helper()
	var out *sdk.DescribeExecutionOutput
	e.pump(t, func() bool { out = e.describe(t, arn); return out.Status != types.ExecutionStatusRunning })
	return out
}

func TestWorkflowHistory(t *testing.T) {
	e := setup(t, nil)
	arn := e.create(t, "workflow", `{
 "StartAt":"Wait","States":{
  "Wait":{"Type":"Wait","Seconds":2,"Next":"Choose"},
  "Choose":{"Type":"Choice","Choices":[{"Variable":"$.run","BooleanEquals":true,"Next":"Parallel"}],"Default":"Skip"},
  "Skip":{"Type":"Succeed"},
  "Parallel":{"Type":"Parallel","ResultPath":"$.parallel","Next":"Map","Branches":[
   {"StartAt":"A","States":{"A":{"Type":"Pass","Result":"a","End":true}}},
   {"StartAt":"B","States":{"B":{"Type":"Pass","Result":"b","End":true}}}
  ]},
  "Map":{"Type":"Map","ItemsPath":"$.items","MaxConcurrency":1,"ItemSelector":{"value.$":"$$.Map.Item.Value","index.$":"$$.Map.Item.Index"},
    "ItemProcessor":{"StartAt":"Select","States":{"Select":{"Type":"Pass","OutputPath":"$.value","End":true}}},"End":true}
 }}`, types.StateMachineTypeStandard)
	execution := e.start(t, arn, `{"run":true,"items":[1,2]}`)
	e.clock.Advance(time.Second)
	e.stack.Tick(t.Context())
	if out := e.describe(t, execution); out.Status != types.ExecutionStatusRunning {
		t.Fatalf("while waiting: %+v", out)
	}
	e.clock.Advance(time.Second)
	e.stack.Tick(t.Context())
	out := e.describe(t, execution)
	if out.Status != types.ExecutionStatusSucceeded || aws.ToString(out.Output) != `[1,2]` {
		t.Fatalf("execution = %+v", out)
	}
	want := strings.Fields("ExecutionStarted WaitStateEntered WaitStateExited ChoiceStateEntered ChoiceStateExited ParallelStateEntered ParallelStateStarted PassStateEntered PassStateExited PassStateEntered PassStateExited ParallelStateSucceeded ParallelStateExited MapStateEntered MapStateStarted MapIterationStarted PassStateEntered PassStateExited MapIterationSucceeded MapIterationStarted PassStateEntered PassStateExited MapIterationSucceeded MapStateSucceeded MapStateExited ExecutionSucceeded")
	events := e.history(t, execution)
	var kinds []string
	for i, event := range events {
		kinds = append(kinds, string(event.Type))
		if event.Id != int64(i+1) || event.PreviousEventId != int64(i) {
			t.Fatalf("event IDs = %d, %d", event.Id, event.PreviousEventId)
		}
	}
	if !reflect.DeepEqual(kinds, want) {
		t.Fatalf("history = %v", kinds)
	}
	page := checked[*sdk.GetExecutionHistoryOutput](t)(e.sdk.GetExecutionHistory(t.Context(), &sdk.GetExecutionHistoryInput{ExecutionArn: execution, ReverseOrder: true, MaxResults: 2, IncludeExecutionData: aws.Bool(false)}))
	if len(page.Events) != 2 || page.Events[0].Type != types.HistoryEventTypeExecutionSucceeded || page.Events[0].ExecutionSucceededEventDetails.Output != nil || page.NextToken == nil {
		t.Fatalf("page = %+v", page)
	}
}

func TestTaskIntegrations(t *testing.T) {
	fake := containerstest.New()
	fake.Handler = func(_ containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(w, r.Body) })
	}
	e := setup(t, fake)
	function := checked[*lambdasdk.CreateFunctionOutput](t)(e.lambda.CreateFunction(t.Context(), &lambdasdk.CreateFunctionInput{
		FunctionName: aws.String("worker"), Role: aws.String(role), PackageType: lambdatypes.PackageTypeImage,
		Code:        &lambdatypes.FunctionCode{ImageUri: aws.String("worker:test")},
		ImageConfig: &lambdatypes.ImageConfig{Command: []string{"main.handler"}},
	}))
	queue := checked[*sqssdk.CreateQueueOutput](t)(e.queues.CreateQueue(t.Context(), &sqssdk.CreateQueueInput{QueueName: aws.String("jobs")}))
	definition := strings.ReplaceAll(`{"StartAt":"Invoke","States":{
  "Invoke":{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke","Parameters":{"FunctionName":"FUNCTION","Payload.$":"$"},"OutputPath":"$.Payload","Next":"Send"},
  "Send":{"Type":"Task","Resource":"arn:aws:states:::aws-sdk:sqs:sendMessage","Parameters":{"QueueUrl":"QUEUE","MessageBody.$":"$.message"},"Next":"Callback"},
  "Callback":{"Type":"Task","Resource":"arn:aws:states:::sqs:sendMessage.waitForTaskToken","Parameters":{"QueueUrl":"QUEUE","MessageBody.$":"$$.Task.Token"},"HeartbeatSeconds":5,"End":true}
 }}`, "FUNCTION", aws.ToString(function.FunctionArn))
	definition = strings.ReplaceAll(definition, "QUEUE", aws.ToString(queue.QueueUrl))
	arn := e.create(t, "integrations", definition, types.StateMachineTypeStandard)
	execution := e.start(t, arn, `{"message":"hello"}`)
	messages := []string{}
	e.pump(t, func() bool {
		received := checked[*sqssdk.ReceiveMessageOutput](t)(e.queues.ReceiveMessage(t.Context(), &sqssdk.ReceiveMessageInput{QueueUrl: queue.QueueUrl, MaxNumberOfMessages: 10}))
		for _, message := range received.Messages {
			messages = append(messages, aws.ToString(message.Body))
		}
		return len(messages) >= 2
	})
	if messages[0] != "hello" || !strings.HasPrefix(messages[1], "fixed-") {
		t.Fatalf("messages = %v", messages)
	}
	checked[*sdk.SendTaskHeartbeatOutput](t)(e.sdk.SendTaskHeartbeat(t.Context(), &sdk.SendTaskHeartbeatInput{TaskToken: aws.String(messages[1])}))
	checked[*sdk.SendTaskSuccessOutput](t)(e.sdk.SendTaskSuccess(t.Context(), &sdk.SendTaskSuccessInput{TaskToken: aws.String(messages[1]), Output: aws.String(`{"approved":true}`)}))
	out := e.complete(t, execution)
	if out.Status != types.ExecutionStatusSucceeded || aws.ToString(out.Output) != `{"approved":true}` {
		t.Fatalf("callback = %+v", out)
	}
}

func TestRetryThenCatch(t *testing.T) {
	e := setup(t, nil)
	arn := e.create(t, "retry", `{"StartAt":"Send","States":{
 "Send":{"Type":"Task","Resource":"arn:aws:states:::aws-sdk:sqs:sendMessage",
  "Parameters":{"QueueUrl":"http://localhost/000000000000/missing","MessageBody":"hello"},
  "Retry":[{"ErrorEquals":["States.TaskFailed"],"IntervalSeconds":3,"MaxAttempts":1}],
  "Catch":[{"ErrorEquals":["States.ALL"],"ResultPath":"$.failure","Next":"Recovered"}],"End":true},
 "Recovered":{"Type":"Pass","OutputPath":"$.failure","End":true}
 }}`, types.StateMachineTypeStandard)
	execution := e.start(t, arn, `{}`)
	countFailures := func() int {
		count := 0
		for _, event := range e.history(t, execution) {
			if event.Type == types.HistoryEventTypeTaskFailed {
				count++
			}
		}
		return count
	}
	e.pump(t, func() bool { return countFailures() == 1 })
	e.clock.Advance(2 * time.Second)
	e.stack.Tick(t.Context())
	if count := countFailures(); count != 1 {
		t.Fatalf("failed %d times before retry was due", count)
	}
	e.clock.Advance(time.Second)
	out := e.complete(t, execution)
	var failure map[string]string
	if err := json.Unmarshal([]byte(aws.ToString(out.Output)), &failure); err != nil || !strings.HasPrefix(failure["Error"], "Sqs.") || countFailures() != 2 {
		t.Fatalf("execution = %+v, failure = %v, decode error = %v", out, failure, err)
	}
}

func TestExpressAndTestState(t *testing.T) {
	e := setup(t, nil)
	arn := e.create(t, "express", `{"StartAt":"First","States":{
 "First":{"Type":"Pass","Assign":{"greeting":"hello"},"Next":"Second"},
 "Second":{"Type":"Pass","Parameters":{"result.$":"States.Format('{} {}', $greeting, $.name)"},"End":true}
 }}`, types.StateMachineTypeExpress)
	out := checked[*sdk.StartSyncExecutionOutput](t)(e.sdk.StartSyncExecution(t.Context(), &sdk.StartSyncExecutionInput{StateMachineArn: arn, Input: aws.String(`{"name":"world"}`)}))
	if out.Status != types.SyncExecutionStatusSucceeded || aws.ToString(out.Output) != `{"result":"hello world"}` {
		t.Fatalf("sync = %+v", out)
	}
	tested := checked[*sdk.TestStateOutput](t)(e.sdk.TestState(t.Context(), &sdk.TestStateInput{
		Definition: aws.String(`{"Type":"Pass","Parameters":{"number.$":"States.MathAdd($.number, 1)"},"Next":"Done"}`),
		Input:      aws.String(`{"number":4}`), RoleArn: aws.String(role), InspectionLevel: types.InspectionLevelDebug,
	}))
	if aws.ToString(tested.Output) != `{"number":5}` || aws.ToString(tested.NextState) != "Done" || tested.InspectionData == nil {
		t.Fatalf("test = %+v", tested)
	}
}

func TestActivityRedrive(t *testing.T) {
	e := setup(t, nil)
	activity := checked[*sdk.CreateActivityOutput](t)(e.sdk.CreateActivity(t.Context(), &sdk.CreateActivityInput{Name: aws.String("review")}))
	definition := strings.ReplaceAll(`{"StartAt":"Prepare","States":{
 "Prepare":{"Type":"Pass","Assign":{"saved":"approved"},"Next":"Activity"},
 "Activity":{"Type":"Task","Resource":"ACTIVITY","HeartbeatSeconds":3,"TimeoutSeconds":10,
   "Parameters":{"saved.$":"$saved"},"End":true}
 }}`, "ACTIVITY", aws.ToString(activity.ActivityArn))
	arn := e.create(t, "review", definition, types.StateMachineTypeStandard)
	execution := e.start(t, arn, `{}`)
	claim := func() *sdk.GetActivityTaskOutput {
		return checked[*sdk.GetActivityTaskOutput](t)(e.sdk.GetActivityTask(t.Context(), &sdk.GetActivityTaskInput{ActivityArn: activity.ActivityArn, WorkerName: aws.String("tester")}))
	}
	task := claim()
	if aws.ToString(task.Input) != `{"saved":"approved"}` {
		t.Fatalf("activity input: %s", aws.ToString(task.Input))
	}
	e.clock.Advance(2 * time.Second)
	checked[*sdk.SendTaskHeartbeatOutput](t)(e.sdk.SendTaskHeartbeat(t.Context(), &sdk.SendTaskHeartbeatInput{TaskToken: task.TaskToken}))
	e.clock.Advance(3 * time.Second)
	e.stack.Tick(t.Context())
	failed := e.describe(t, execution)
	if failed.Status != types.ExecutionStatusFailed || aws.ToString(failed.Error) != "States.Timeout" {
		t.Fatalf("activity timeout: %+v", failed)
	}
	checked[*sdk.RedriveExecutionOutput](t)(e.sdk.RedriveExecution(t.Context(), &sdk.RedriveExecutionInput{ExecutionArn: execution}))
	resumed := claim()
	if aws.ToString(resumed.Input) != aws.ToString(task.Input) || aws.ToString(resumed.TaskToken) == aws.ToString(task.TaskToken) {
		t.Fatalf("redriven activity: %+v", resumed)
	}
	checked[*sdk.SendTaskSuccessOutput](t)(e.sdk.SendTaskSuccess(t.Context(), &sdk.SendTaskSuccessInput{TaskToken: resumed.TaskToken, Output: aws.String(`{"reviewed":true}`)}))
	out := e.complete(t, execution)
	if out.Status != types.ExecutionStatusSucceeded || aws.ToString(out.Output) != `{"reviewed":true}` {
		t.Fatalf("redrive = %+v", out)
	}
	prepared, started := 0, 0
	for _, event := range e.history(t, execution) {
		if event.Type == types.HistoryEventTypePassStateEntered {
			prepared++
		}
		if event.Type == types.HistoryEventTypeActivityStarted && aws.ToString(event.ActivityStartedEventDetails.WorkerName) == "tester" {
			started++
		}
	}
	if prepared != 1 || started != 2 {
		t.Fatalf("prepared %d times and started %d activities", prepared, started)
	}
}

func TestVersionAliasAndNestedSync(t *testing.T) {
	e := setup(t, nil)
	child := e.create(t, "child", `{"StartAt":"Delay","States":{"Delay":{"Type":"Wait","Seconds":2,"End":true}}}`, types.StateMachineTypeStandard)
	version := checked[*sdk.PublishStateMachineVersionOutput](t)(e.sdk.PublishStateMachineVersion(t.Context(), &sdk.PublishStateMachineVersionInput{StateMachineArn: child}))
	alias := checked[*sdk.CreateStateMachineAliasOutput](t)(e.sdk.CreateStateMachineAlias(t.Context(), &sdk.CreateStateMachineAliasInput{
		Name: aws.String("live"), RoutingConfiguration: []types.RoutingConfigurationListItem{{StateMachineVersionArn: version.StateMachineVersionArn, Weight: 100}},
	}))
	checked[*sdk.UpdateStateMachineOutput](t)(e.sdk.UpdateStateMachine(t.Context(), &sdk.UpdateStateMachineInput{StateMachineArn: child, Definition: aws.String(`{"StartAt":"Replace","States":{"Replace":{"Type":"Pass","Result":"replaced","End":true}}}`)}))
	for _, tc := range []struct{ pattern, want string }{
		{"sync", `"{\"value\":1}"`},
		{"sync:2", `{"value":1}`},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			definition := strings.NewReplacer("ALIAS", aws.ToString(alias.StateMachineAliasArn), "PATTERN", tc.pattern).Replace(
				`{"StartAt":"Launch","States":{"Launch":{"Type":"Task","Resource":"arn:aws:states:::states:startExecution.PATTERN",
    "Parameters":{"StateMachineArn":"ALIAS","Input.$":"$"},"OutputPath":"$.Output","End":true}}}`)
			parent := e.create(t, "parent"+strings.ReplaceAll(tc.pattern, ":", ""), definition, types.StateMachineTypeStandard)
			execution := e.start(t, parent, `{"value":1}`)
			var nested types.ExecutionListItem
			e.pump(t, func() bool {
				out := checked[*sdk.ListExecutionsOutput](t)(e.sdk.ListExecutions(t.Context(), &sdk.ListExecutionsInput{StateMachineArn: alias.StateMachineAliasArn, StatusFilter: types.ExecutionStatusRunning}))
				if len(out.Executions) == 0 {
					return false
				}
				nested = out.Executions[0]
				return true
			})
			if aws.ToString(nested.StateMachineVersionArn) != aws.ToString(version.StateMachineVersionArn) {
				t.Fatalf("child = %+v", nested)
			}
			e.clock.Advance(2 * time.Second)
			out := e.complete(t, execution)
			if out.Status != types.ExecutionStatusSucceeded || aws.ToString(out.Output) != tc.want {
				t.Fatalf("nested sync = %+v, output %s", out, aws.ToString(out.Output))
			}
		})
	}
}

func TestSDKIntegrationWithRESTXML(t *testing.T) {
	e := setup(t, nil)
	arn := e.create(t, "objects", `{"StartAt":"Create","States":{
 "Create":{"Type":"Task","Resource":"arn:aws:states:::aws-sdk:s3:createBucket","Parameters":{"Bucket":"workflow-objects"},"Next":"Put"},
 "Put":{"Type":"Task","Resource":"arn:aws:states:::aws-sdk:s3:putObject",
  "Parameters":{"Bucket":"workflow-objects","Key":"example","Body.$":"States.Base64Encode('body')"},"Next":"Get"},
 "Get":{"Type":"Task","Resource":"arn:aws:states:::aws-sdk:s3:getObject","Parameters":{"Bucket":"workflow-objects","Key":"example"},
 "ResultSelector":{"text.$":"States.Base64Decode($.Body)"},"End":true}
 }}`, types.StateMachineTypeStandard)
	ex := e.start(t, arn, `{}`)
	out := e.complete(t, ex)
	if out.Status != types.ExecutionStatusSucceeded || aws.ToString(out.Output) != `{"text":"body"}` {
		t.Fatalf("S3 integration = %+v, output = %s", out, aws.ToString(out.Output))
	}
}

func TestExecutionLogging(t *testing.T) {
	e := setup(t, nil)
	group := aws.String("/aws/vendedlogs/states/workflow")
	checked[*logssdk.CreateLogGroupOutput](t)(e.logs.CreateLogGroup(t.Context(), &logssdk.CreateLogGroupInput{LogGroupName: group}))
	for _, tc := range []struct {
		level types.LogLevel
		count int
	}{
		{types.LogLevelAll, 5},
		{types.LogLevelFatal, 1},
	} {
		t.Run(string(tc.level), func(t *testing.T) {
			arn := checked[*sdk.CreateStateMachineOutput](t)(e.sdk.CreateStateMachine(t.Context(), &sdk.CreateStateMachineInput{
				Name: aws.String("logging-" + string(tc.level)), RoleArn: aws.String(role),
				Definition: aws.String(`{"StartAt":"Pass","States":{"Pass":{"Type":"Pass","Next":"Fail"},"Fail":{"Type":"Fail","Error":"Example"}}}`),
				LoggingConfiguration: &types.LoggingConfiguration{Level: tc.level, Destinations: []types.LogDestination{{
					CloudWatchLogsLogGroup: &types.CloudWatchLogsLogGroup{LogGroupArn: aws.String("arn:aws:logs:us-east-1:000000000000:log-group:" + aws.ToString(group) + ":*")},
				}}},
			})).StateMachineArn
			execution := e.start(t, arn, `{"secret":"hidden"}`)
			var matching []string
			e.pump(t, func() bool {
				out := checked[*logssdk.FilterLogEventsOutput](t)(e.logs.FilterLogEvents(t.Context(), &logssdk.FilterLogEventsInput{LogGroupName: group}))
				matching = nil
				for _, event := range out.Events {
					message := aws.ToString(event.Message)
					if strings.Contains(message, aws.ToString(execution)) {
						matching = append(matching, message)
					}
				}
				return len(matching) >= tc.count
			})
			if strings.Contains(strings.Join(matching, " "), "hidden") {
				t.Fatalf("execution input appeared in logs: %s", matching)
			}
			if !strings.Contains(matching[len(matching)-1], "ExecutionFailed") {
				t.Fatalf("logs = %v", matching)
			}
		})
	}
}
