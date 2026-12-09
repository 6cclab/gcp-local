package scheduler_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	sdk "github.com/aws/aws-sdk-go-v2/service/scheduler"
	"github.com/aws/aws-sdk-go-v2/service/scheduler/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

const role = "arn:aws:iam::000000000000:role/scheduler-test"
const lambdaARN = "arn:aws:lambda:us-east-1:000000000000:function:fake"

type receiver func(awslocal.Message) error

func (r receiver) Receive(_ context.Context, _ string, m awslocal.Message) error { return r(m) }

type fixture struct {
	clock     *awstest.Clock
	stack     *stack.Stack
	cfg       aws.Config
	scheduler *sdk.Client
	sqs       *sqs.Client
}

func setup(t *testing.T) fixture {
	t.Helper()
	clock := awstest.NewClock()
	st := check[*stack.Stack](t)(stack.Open(&awslocal.Config{StateDir: t.TempDir(), DefaultRegion: "us-east-1"}, stack.Options{
		Now: clock.Now, Runtime: containerstest.New(),
		SchedulerRandom: func(n int64) int64 { return n / 2 },
	}))
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	server := httptest.NewServer(st.Edge)
	t.Cleanup(server.Close)
	st.SetEndpoint(server.URL)
	cfg := (&awstest.Stack{URL: server.URL}).Config()
	return fixture{clock, st, cfg, sdk.NewFromConfig(cfg), sqs.NewFromConfig(cfg)}
}

func check[T any](t *testing.T) func(T, error) T {
	return func(out T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
}

func (f fixture) step(t *testing.T, d time.Duration) {
	f.clock.Advance(d)
	f.stack.Tick(t.Context())
}

func scheduleInput(name, expression, arn string) *sdk.CreateScheduleInput {
	return &sdk.CreateScheduleInput{
		Name: aws.String(name), ScheduleExpression: aws.String(expression),
		FlexibleTimeWindow: &types.FlexibleTimeWindow{Mode: types.FlexibleTimeWindowModeOff},
		Target:             &types.Target{Arn: aws.String(arn), RoleArn: aws.String(role)},
	}
}

func oneTime(at time.Time) string {
	return "at(" + at.UTC().Format("2006-01-02T15:04:05") + ")"
}

func TestRateAndOneTimeTargets(t *testing.T) {
	f := setup(t)
	var delivered []awslocal.Message
	f.stack.Targets.Register("lambda", receiver(func(m awslocal.Message) error {
		delivered = append(delivered, m)
		return nil
	}))
	ctx := t.Context()
	at := f.clock.Now().Add(time.Minute)
	rate := scheduleInput("repeat", "rate(1 minute)", lambdaARN)
	rate.StartDate = &at
	end := at.Add(time.Minute)
	rate.EndDate = &end
	rate.Target.Input = aws.String(`{"schedule":"<aws.scheduler.schedule-arn>","time":"<aws.scheduler.scheduled-time>","execution":"<aws.scheduler.execution-id>","attempt":"<aws.scheduler.attempt-number>"}`)
	created := check[*sdk.CreateScheduleOutput](t)(f.scheduler.CreateSchedule(ctx, rate))
	once := scheduleInput("once", oneTime(at), lambdaARN)
	once.FlexibleTimeWindow = &types.FlexibleTimeWindow{Mode: types.FlexibleTimeWindowModeFlexible, MaximumWindowInMinutes: aws.Int32(1)}
	once.ActionAfterCompletion = types.ActionAfterCompletionDelete
	check[*sdk.CreateScheduleOutput](t)(f.scheduler.CreateSchedule(ctx, once))
	f.step(t, time.Minute-time.Second)
	if len(delivered) != 0 {
		t.Fatalf("early invocation: %+v", delivered)
	}
	f.step(t, time.Second)
	if len(delivered) != 1 {
		t.Fatalf("rate delivered %d messages", len(delivered))
	}
	var body map[string]string
	if err := json.Unmarshal(delivered[0].Body, &body); err != nil {
		t.Fatal(err)
	}
	if body["schedule"] != aws.ToString(created.ScheduleArn) || body["time"] != at.Format(time.RFC3339) ||
		body["execution"] == "" || body["attempt"] != "1" || delivered[0].RoleARN != role {
		t.Fatalf("unexpected invocation: %+v (%s)", delivered[0], delivered[0].Body)
	}
	f.step(t, 29*time.Second)
	if len(delivered) != 1 {
		t.Fatal("one-time schedule fired before its selected delay")
	}
	f.step(t, time.Second)
	if len(delivered) != 2 {
		t.Fatal("one-time schedule did not fire at its selected delay")
	}
	_, err := f.scheduler.GetSchedule(ctx, &sdk.GetScheduleInput{Name: once.Name})
	var missing *types.ResourceNotFoundException
	if !errors.As(err, &missing) {
		t.Fatalf("GetSchedule after completion = %v", err)
	}
	f.step(t, 30*time.Second)
	f.step(t, time.Minute)
	if len(delivered) != 3 {
		t.Fatalf("rate schedule ignored the end date: %d deliveries", len(delivered))
	}
}

func queue(t *testing.T, f fixture, name string, attrs map[string]string) (url, arn string) {
	t.Helper()
	out := check[*sqs.CreateQueueOutput](t)(f.sqs.CreateQueue(t.Context(), &sqs.CreateQueueInput{QueueName: aws.String(name), Attributes: attrs}))
	got := check[*sqs.GetQueueAttributesOutput](t)(f.sqs.GetQueueAttributes(t.Context(), &sqs.GetQueueAttributesInput{
		QueueUrl: out.QueueUrl, AttributeNames: []sqstypes.QueueAttributeName{sqstypes.QueueAttributeNameQueueArn},
	}))
	return aws.ToString(out.QueueUrl), got.Attributes["QueueArn"]
}

func receive(t *testing.T, f fixture, url string) []sqstypes.Message {
	t.Helper()
	got := check[*sqs.ReceiveMessageOutput](t)(f.sqs.ReceiveMessage(t.Context(), &sqs.ReceiveMessageInput{
		QueueUrl: aws.String(url), MessageAttributeNames: []string{"All"}, MessageSystemAttributeNames: []sqstypes.MessageSystemAttributeName{"All"},
	}))
	return got.Messages
}

func TestRetriesToDeadLetterQueue(t *testing.T) {
	f := setup(t)
	attempts := 0
	f.stack.Targets.Register("lambda", receiver(func(m awslocal.Message) error {
		attempts++
		return protocol.Errorf(500, "ServiceException", "Lambda unavailable")
	}))
	url, arn := queue(t, f, "scheduler-dlq", nil)
	in := scheduleInput("broken", oneTime(f.clock.Now().Add(time.Second)), lambdaARN)
	in.Target.Input = aws.String("attempt=<aws.scheduler.attempt-number>")
	in.Target.DeadLetterConfig = &types.DeadLetterConfig{Arn: aws.String(arn)}
	in.Target.RetryPolicy = &types.RetryPolicy{MaximumRetryAttempts: aws.Int32(2), MaximumEventAgeInSeconds: aws.Int32(60)}
	check[*sdk.CreateScheduleOutput](t)(f.scheduler.CreateSchedule(t.Context(), in))
	f.step(t, time.Second)
	f.step(t, time.Second)
	f.step(t, time.Second)
	if attempts != 2 || len(receive(t, f, url)) != 0 {
		t.Fatalf("after two retries steps, attempts = %d or DLQ is nonempty", attempts)
	}
	f.step(t, time.Second)
	messages := receive(t, f, url)
	if attempts != 3 || len(messages) != 1 {
		t.Fatalf("attempts = %d, DLQ = %+v", attempts, messages)
	}
	if aws.ToString(messages[0].Body) != "attempt=3" {
		t.Fatalf("DLQ payload = %s", aws.ToString(messages[0].Body))
	}
	attrs := messages[0].MessageAttributes
	for name, want := range map[string]string{
		"ERROR_CODE": "ServiceException", "ERROR_MESSAGE": "Lambda unavailable", "RETRY_ATTEMPTS": "2",
		"EXHAUSTED_RETRY_CONDITION": "MaximumRetryAttempts", "IS_PAYLOAD_TRUNCATED": "false",
		"SCHEDULED_TIME": "2026-12-04T12:00:01Z", "TARGET_ARN": "arn:aws:scheduler:::aws-sdk:lambda:invoke",
		"SCHEDULE_ARN": "arn:aws:scheduler:us-east-1:000000000000:schedule/default/broken",
	} {
		if got := aws.ToString(attrs[name].StringValue); got != want || aws.ToString(attrs[name].DataType) != "String" {
			t.Errorf("DLQ %s = %q, want %q", name, got, want)
		}
	}
	if aws.ToString(attrs["EXECUTION_ID"].StringValue) == "" {
		t.Error("missing DLQ execution ID")
	}
	metrics := check[*cloudwatch.ListMetricsOutput](t)(cloudwatch.NewFromConfig(f.cfg).ListMetrics(t.Context(),
		&cloudwatch.ListMetricsInput{Namespace: aws.String("AWS/Scheduler")}))
	names := map[string]bool{}
	for _, metric := range metrics.Metrics {
		names[aws.ToString(metric.MetricName)] = true
	}
	for _, name := range []string{"InvocationAttemptCount", "TargetErrorCount", "InvocationDroppedCount"} {
		if !names[name] {
			t.Errorf("Scheduler metric %s was not emitted", name)
		}
	}
}

func TestECSTargetStartsTasks(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	client := ecs.NewFromConfig(f.cfg)
	cluster := check[*ecs.CreateClusterOutput](t)(client.CreateCluster(ctx, &ecs.CreateClusterInput{
		ClusterName: aws.String("scheduled"),
	})).Cluster.ClusterArn
	def := check[*ecs.RegisterTaskDefinitionOutput](t)(client.RegisterTaskDefinition(ctx, &ecs.RegisterTaskDefinitionInput{
		Family: aws.String("scheduled"), NetworkMode: ecstypes.NetworkModeAwsvpc,
		RequiresCompatibilities: []ecstypes.Compatibility{ecstypes.CompatibilityFargate},
		Cpu:                     aws.String("256"), Memory: aws.String("512"),
		ContainerDefinitions: []ecstypes.ContainerDefinition{{Name: aws.String("app"), Image: aws.String("worker:test")}},
	})).TaskDefinition.TaskDefinitionArn
	in := scheduleInput("ecs", oneTime(f.clock.Now().Add(time.Second)), *cluster)
	in.Target.EcsParameters = &types.EcsParameters{
		TaskDefinitionArn: def, TaskCount: aws.Int32(2), LaunchType: types.LaunchTypeFargate, Group: aws.String("scheduled-tasks"),
	}
	in.Target.Input = aws.String(`{"containerOverrides":[{"name":"app","command":["scheduled"]}]}`)
	check[*sdk.CreateScheduleOutput](t)(f.scheduler.CreateSchedule(ctx, in))
	f.step(t, time.Second)
	tasks := check[*ecs.ListTasksOutput](t)(client.ListTasks(ctx, &ecs.ListTasksInput{Cluster: cluster, Family: aws.String("scheduled")}))
	if len(tasks.TaskArns) != 2 {
		t.Fatalf("Scheduler created %d ECS tasks, want 2", len(tasks.TaskArns))
	}
	got := check[*ecs.DescribeTasksOutput](t)(client.DescribeTasks(ctx, &ecs.DescribeTasksInput{Cluster: cluster, Tasks: tasks.TaskArns}))
	for _, task := range got.Tasks {
		if aws.ToString(task.Group) != "scheduled-tasks" || task.Overrides == nil || len(task.Overrides.ContainerOverrides) != 1 {
			t.Fatalf("unexpected scheduled ECS task %+v", task)
		}
	}
}

func TestSQSAndUniversalTargets(t *testing.T) {
	f := setup(t)
	fifoURL, fifoARN := queue(t, f, "scheduler.fifo", map[string]string{"FifoQueue": "true", "ContentBasedDeduplication": "true"})
	url, _ := queue(t, f, "scheduler-universal", nil)
	at := oneTime(f.clock.Now().Add(time.Second))
	fifo := scheduleInput("fifo", at, fifoARN)
	fifo.Target.SqsParameters = &types.SqsParameters{MessageGroupId: aws.String("ordered")}
	fifo.Target.Input = aws.String("FIFO target")
	check[*sdk.CreateScheduleOutput](t)(f.scheduler.CreateSchedule(t.Context(), fifo))
	universal := scheduleInput("universal", at, "arn:aws:scheduler:::aws-sdk:sqs:sendMessage")
	body := check[[]byte](t)(json.Marshal(map[string]string{"QueueUrl": url, "MessageBody": "attempt <aws.scheduler.attempt-number>"}))
	universal.Target.Input = aws.String(string(body))
	check[*sdk.CreateScheduleOutput](t)(f.scheduler.CreateSchedule(t.Context(), universal))
	f.step(t, time.Second)
	if msgs := receive(t, f, fifoURL); len(msgs) != 1 || msgs[0].Attributes["MessageGroupId"] != "ordered" || aws.ToString(msgs[0].Body) != "FIFO target" {
		t.Errorf("FIFO target messages = %+v", msgs)
	}
	if msgs := receive(t, f, url); len(msgs) != 1 || aws.ToString(msgs[0].Body) != "attempt 1" {
		t.Errorf("universal target messages = %+v", msgs)
	}
}

func TestStepFunctionsTargets(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	client := sfn.NewFromConfig(f.cfg)
	machine := check[*sfn.CreateStateMachineOutput](t)(client.CreateStateMachine(ctx, &sfn.CreateStateMachineInput{
		Name: aws.String("scheduled"), RoleArn: aws.String(role),
		Definition: aws.String(`{"StartAt":"Done","States":{"Done":{"Type":"Succeed"}}}`),
	}))
	at := oneTime(f.clock.Now().Add(time.Second))
	direct := scheduleInput("step-functions-direct", at, *machine.StateMachineArn)
	universal := scheduleInput("step-functions-universal", at, "arn:aws:scheduler:::aws-sdk:sfn:startExecution")
	params := map[string]string{"StateMachineArn": *machine.StateMachineArn, "Input": `{"origin":"scheduler"}`}
	universal.Target.Input = aws.String(string(check[[]byte](t)(json.Marshal(params))))
	check[*sdk.CreateScheduleOutput](t)(f.scheduler.CreateSchedule(ctx, direct))
	check[*sdk.CreateScheduleOutput](t)(f.scheduler.CreateSchedule(ctx, universal))
	f.step(t, time.Second)
	out := check[*sfn.ListExecutionsOutput](t)(client.ListExecutions(ctx, &sfn.ListExecutionsInput{StateMachineArn: machine.StateMachineArn}))
	if len(out.Executions) != 2 {
		t.Fatalf("Scheduler started %d Step Functions executions, want 2", len(out.Executions))
	}
}

func TestScheduleGroupTagsPaginationAndCascade(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	name := aws.String("team")
	group := check[*sdk.CreateScheduleGroupOutput](t)(f.scheduler.CreateScheduleGroup(ctx, &sdk.CreateScheduleGroupInput{
		Name: name, Tags: []types.Tag{{Key: aws.String("env"), Value: aws.String("dev")}},
	}))
	check[*sdk.TagResourceOutput](t)(f.scheduler.TagResource(ctx, &sdk.TagResourceInput{
		ResourceArn: group.ScheduleGroupArn, Tags: []types.Tag{{Key: aws.String("owner"), Value: aws.String("team")}},
	}))
	check[*sdk.UntagResourceOutput](t)(f.scheduler.UntagResource(ctx, &sdk.UntagResourceInput{
		ResourceArn: group.ScheduleGroupArn, TagKeys: []string{"env"},
	}))
	tags := check[*sdk.ListTagsForResourceOutput](t)(f.scheduler.ListTagsForResource(ctx, &sdk.ListTagsForResourceInput{ResourceArn: group.ScheduleGroupArn}))
	if len(tags.Tags) != 1 || aws.ToString(tags.Tags[0].Key) != "owner" {
		t.Fatalf("tags = %+v", tags.Tags)
	}
	for _, n := range []string{"worker-a", "worker-b"} {
		in := scheduleInput(n, "rate(1 day)", lambdaARN)
		in.GroupName, in.State = name, types.ScheduleStateDisabled
		check[*sdk.CreateScheduleOutput](t)(f.scheduler.CreateSchedule(ctx, in))
	}
	input := &sdk.ListSchedulesInput{GroupName: name, State: types.ScheduleStateDisabled, NamePrefix: aws.String("worker"), MaxResults: aws.Int32(1)}
	first := check[*sdk.ListSchedulesOutput](t)(f.scheduler.ListSchedules(ctx, input))
	if len(first.Schedules) != 1 || aws.ToString(first.NextToken) == "" {
		t.Fatalf("first page = %+v", first)
	}
	input.NextToken = first.NextToken
	second := check[*sdk.ListSchedulesOutput](t)(f.scheduler.ListSchedules(ctx, input))
	if len(second.Schedules) != 1 || aws.ToString(second.Schedules[0].Name) != "worker-b" || second.NextToken != nil {
		t.Fatalf("second page = %+v", second)
	}
	check[*sdk.DeleteScheduleGroupOutput](t)(f.scheduler.DeleteScheduleGroup(ctx, &sdk.DeleteScheduleGroupInput{Name: name}))
	all := check[*sdk.ListSchedulesOutput](t)(f.scheduler.ListSchedules(ctx, &sdk.ListSchedulesInput{GroupName: name}))
	if len(all.Schedules) != 0 {
		t.Fatalf("group schedules survived deletion: %+v", all)
	}
}
