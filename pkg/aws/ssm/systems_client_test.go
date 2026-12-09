package ssm_test

import (
	"context"
	"io"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

type systemsEnv struct {
	stack *stack.Stack
	clock *awstest.Clock
	cfg   aws.Config
	ssm   *ssm.Client
}

func systems(t *testing.T, vm containers.Runtime, enforcement string) systemsEnv {
	t.Helper()
	cfg := awslocal.DefaultConfig()
	cfg.StateDir, cfg.IAMEnforcement = t.TempDir(), enforcement
	cfg.EC2.InstanceContainers = "on"
	clk := awstest.NewClock()
	st := mustSSM(stack.Open(cfg, stack.Options{Runtime: vm, Now: clk.Now}))(t)
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	server := httptest.NewServer(st.Edge)
	t.Cleanup(server.Close)
	st.SetEndpoint(server.URL)
	sdk := aws.Config{Region: cfg.DefaultRegion, BaseEndpoint: aws.String(server.URL), Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")}
	return systemsEnv{stack: st, clock: clk, cfg: sdk, ssm: ssm.NewFromConfig(sdk)}
}

func mustSSM[T any](value T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

func (e systemsEnv) launch(t *testing.T, n int, profile bool) []string {
	t.Helper()
	ctx := t.Context()
	in := &ec2.RunInstancesInput{ImageId: aws.String("ami-00000000000000004"), InstanceType: ec2types.InstanceTypeT3Micro,
		MinCount: aws.Int32(int32(n)), MaxCount: aws.Int32(int32(n)), TagSpecifications: []ec2types.TagSpecification{
			{ResourceType: ec2types.ResourceTypeInstance, Tags: []ec2types.Tag{{Key: aws.String("Group"), Value: aws.String("ssm-test")}}},
		}}
	if profile {
		in.IamInstanceProfile = &ec2types.IamInstanceProfileSpecification{Name: aws.String("ssm-test")}
	}
	instances := mustSSM(ec2.NewFromConfig(e.cfg).RunInstances(ctx, in))(t)
	e.step(t, time.Second)
	var ids []string
	for _, instance := range instances.Instances {
		ids = append(ids, aws.ToString(instance.InstanceId))
	}
	return ids
}

func (e systemsEnv) profile(t *testing.T) {
	t.Helper()
	name := aws.String("ssm-test")
	client := iam.NewFromConfig(e.cfg)
	mustSSM(client.CreateRole(t.Context(), &iam.CreateRoleInput{RoleName: name, AssumeRolePolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}`)}))(t)
	mustSSM(client.CreateInstanceProfile(t.Context(), &iam.CreateInstanceProfileInput{InstanceProfileName: name}))(t)
	mustSSM(client.AddRoleToInstanceProfile(t.Context(), &iam.AddRoleToInstanceProfileInput{InstanceProfileName: name, RoleName: name}))(t)
}

func (e systemsEnv) step(t *testing.T, d time.Duration) {
	t.Helper()
	e.clock.Advance(d)
	e.stack.Tick(t.Context())
}

func untilSSM(t *testing.T, check func(context.Context) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for !check(ctx) {
		if ctx.Err() != nil {
			t.Fatal("timed out waiting for SSM state")
		}
		runtime.Gosched()
	}
}

func (e systemsEnv) waitCommand(t *testing.T, id, instance, plugin string) *ssm.GetCommandInvocationOutput {
	t.Helper()
	var got *ssm.GetCommandInvocationOutput
	untilSSM(t, func(ctx context.Context) bool {
		got = mustSSM(e.ssm.GetCommandInvocation(ctx, &ssm.GetCommandInvocationInput{CommandId: &id, InstanceId: &instance, PluginName: aws.String(plugin)}))(t)
		return got.Status != ssmtypes.CommandInvocationStatusPending && got.Status != ssmtypes.CommandInvocationStatusInProgress
	})
	return got
}

func TestManagedInstanceUsesProfileRoleWhenEnforced(t *testing.T) {
	e := systems(t, containerstest.New(), "enforce")
	e.profile(t)
	id := e.launch(t, 1, true)[0]
	e.launch(t, 1, false)
	client := iam.NewFromConfig(e.cfg)
	describe := func() []ssmtypes.InstanceInformation {
		return mustSSM(e.ssm.DescribeInstanceInformation(t.Context(), &ssm.DescribeInstanceInformationInput{}))(t).InstanceInformationList
	}
	if got := describe(); len(got) != 0 {
		t.Fatalf("discovered instances without an allowed profile: %v", got)
	}
	mustSSM(client.PutRolePolicy(t.Context(), &iam.PutRolePolicyInput{RoleName: aws.String("ssm-test"), PolicyName: aws.String("ping"),
		PolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ssm:UpdateInstanceInformation","Resource":"arn:aws:ec2:us-east-1:000000000000:instance/*"}]}`)}))(t)
	got := describe()
	if len(got) != 1 || aws.ToString(got[0].InstanceId) != id || got[0].PingStatus != ssmtypes.PingStatusOnline ||
		aws.ToString(got[0].PlatformName) != "Debian" || aws.ToString(got[0].PlatformVersion) != "12" {
		t.Fatalf("managed instances = %+v", got)
	}
}

func TestDocumentVersionsAndSharing(t *testing.T) {
	e := start(t)
	ctx := t.Context()
	name := aws.String("example-command")
	yaml := `schemaVersion: '2.2'
description: initial
mainSteps:
  - name: example
    action: aws:runShellScript
    inputs:
      runCommand: ['echo hello']
`
	v1 := mustSSM(e.c.CreateDocument(ctx, &ssm.CreateDocumentInput{Name: name, Content: &yaml, DocumentFormat: ssmtypes.DocumentFormatYaml}))(t)
	if aws.ToString(v1.DocumentDescription.DefaultVersion) != "1" {
		t.Fatalf("create: %+v", v1.DocumentDescription)
	}
	v2 := mustSSM(e.c.UpdateDocument(ctx, &ssm.UpdateDocumentInput{Name: name, DocumentVersion: aws.String("$LATEST"), VersionName: aws.String("second"),
		Content: aws.String(strings.Replace(yaml, "initial", "revised", 1)), DocumentFormat: ssmtypes.DocumentFormatYaml}))(t)
	if aws.ToString(v2.DocumentDescription.LatestVersion) != "2" || aws.ToString(v2.DocumentDescription.DefaultVersion) != "1" {
		t.Fatalf("update: %+v", v2.DocumentDescription)
	}
	mustSSM(e.c.UpdateDocumentDefaultVersion(ctx, &ssm.UpdateDocumentDefaultVersionInput{Name: name, DocumentVersion: aws.String("2")}))(t)
	get := mustSSM(e.c.GetDocument(ctx, &ssm.GetDocumentInput{Name: name, DocumentFormat: ssmtypes.DocumentFormatJson}))(t)
	if aws.ToString(get.VersionName) != "second" || !strings.Contains(aws.ToString(get.Content), `"description":"revised"`) {
		t.Fatalf("get: %+v", get)
	}
	mustSSM(e.c.ModifyDocumentPermission(ctx, &ssm.ModifyDocumentPermissionInput{Name: name, PermissionType: ssmtypes.DocumentPermissionTypeShare,
		AccountIdsToAdd: []string{"111111111111"}, SharedDocumentVersion: aws.String("1")}))(t)
	permissions := mustSSM(e.c.DescribeDocumentPermission(ctx, &ssm.DescribeDocumentPermissionInput{Name: name, PermissionType: ssmtypes.DocumentPermissionTypeShare}))(t)
	if len(permissions.AccountSharingInfoList) != 1 || aws.ToString(permissions.AccountSharingInfoList[0].SharedDocumentVersion) != "1" {
		t.Fatalf("permissions: %+v", permissions)
	}
}

type messageSink chan awslocal.Message

func (sink messageSink) Receive(_ context.Context, _ string, m awslocal.Message) error {
	sink <- m
	return nil
}

func TestRunCommandOutputAndNotifications(t *testing.T) {
	fake := containerstest.New()
	stdout, stderr := strings.Repeat("a", 24001), strings.Repeat("b", 8001)
	calls := make(chan []string, 1)
	fake.GuestExecFunc = func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
		calls <- args
		return []byte(stdout), []byte(stderr), nil
	}
	e := systems(t, fake, "off")
	e.profile(t)
	id := e.launch(t, 1, true)[0]
	events, sns := make(messageSink, 16), make(messageSink, 16)
	e.stack.Targets.Register("events", events)
	e.stack.Targets.Register("sns", sns)
	client := s3.NewFromConfig(e.cfg, func(o *s3.Options) { o.UsePathStyle = true })
	bucket := "ssm-command-output"
	mustSSM(client.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: &bucket}))(t)
	cmd := mustSSM(e.ssm.SendCommand(t.Context(), &ssm.SendCommandInput{
		DocumentName: aws.String("AWS-RunShellScript"), Parameters: map[string][]string{"commands": {"echo hi"}},
		Targets:            []ssmtypes.Target{{Key: aws.String("tag:Group"), Values: []string{"ssm-test"}}},
		OutputS3BucketName: &bucket, OutputS3KeyPrefix: aws.String("commands"), CloudWatchOutputConfig: &ssmtypes.CloudWatchOutputConfig{CloudWatchOutputEnabled: true},
		NotificationConfig: &ssmtypes.NotificationConfig{NotificationArn: aws.String("arn:aws:sns:us-east-1:000000000000:commands"), NotificationEvents: []ssmtypes.NotificationEvent{ssmtypes.NotificationEventSuccess}},
	}))(t).Command
	inv := e.waitCommand(t, aws.ToString(cmd.CommandId), id, "awsrunShellScript")
	if inv.Status != "Success" || len(aws.ToString(inv.StandardOutputContent)) != 24000 || len(aws.ToString(inv.StandardErrorContent)) != 8000 {
		t.Fatalf("invocation status = %s, stdout length = %d, stderr length = %d", inv.Status, len(aws.ToString(inv.StandardOutputContent)), len(aws.ToString(inv.StandardErrorContent)))
	}
	if argv := <-calls; len(argv) < 3 || argv[2] != "echo hi" {
		t.Fatalf("guest command = %v", argv)
	}
	key := "commands/" + aws.ToString(cmd.CommandId) + "/" + id + "/awsrunShellScript/stdout"
	object := mustSSM(client.GetObject(t.Context(), &s3.GetObjectInput{Bucket: &bucket, Key: &key}))(t)
	defer object.Body.Close()
	if b := mustSSM(io.ReadAll(object.Body))(t); string(b) != stdout {
		t.Fatalf("S3 stdout length = %d", len(b))
	}
	logs := cloudwatchlogs.NewFromConfig(e.cfg)
	stream := strings.TrimPrefix(key, "commands/")
	group := "aws/ssm/AWS-RunShellScript"
	log := mustSSM(logs.GetLogEvents(t.Context(), &cloudwatchlogs.GetLogEventsInput{LogGroupName: &group, LogStreamName: &stream, StartFromHead: aws.Bool(true)}))(t)
	if len(log.Events) != 1 || aws.ToString(log.Events[0].Message) != stdout {
		t.Fatalf("CloudWatch log events = %d", len(log.Events))
	}
	list := mustSSM(e.ssm.ListCommandInvocations(t.Context(), &ssm.ListCommandInvocationsInput{CommandId: cmd.CommandId, Details: true}))(t)
	if len(list.CommandInvocations) != 1 || len(list.CommandInvocations[0].CommandPlugins) != 1 {
		t.Fatalf("invocations: %+v", list)
	}
	notificationCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case notification := <-sns:
		if !strings.Contains(string(notification.Body), `"status":"Success"`) {
			t.Fatalf("SNS notification: %s", notification.Body)
		}
	case <-notificationCtx.Done():
		t.Fatal("SNS success notification is missing")
	}
	var found bool
	for len(events) > 0 {
		body := string((<-events).Body)
		found = found || strings.Contains(body, "EC2 Command Status-change Notification") && strings.Contains(body, `"status":"Success"`)
	}
	if !found {
		t.Fatal("EventBridge command success notification is missing")
	}
}

func TestRunCommandClockAndCancellation(t *testing.T) {
	fake := containerstest.New()
	started := make(chan string, 3)
	fake.GuestExecFunc = func(ctx context.Context, name string, _ []string) ([]byte, []byte, error) {
		started <- name
		<-ctx.Done()
		return nil, nil, ctx.Err()
	}
	e := systems(t, fake, "off")
	e.profile(t)
	ids := e.launch(t, 2, true)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := mustSSM(e.ssm.SendCommand(ctx, &ssm.SendCommandInput{InstanceIds: ids, DocumentName: aws.String("AWS-RunShellScript"),
		Parameters:     map[string][]string{"commands": {"sleep 100"}, "executionTimeout": {"3"}},
		MaxConcurrency: aws.String("1"), MaxErrors: aws.String("0"),
	}))(t).Command
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("command did not start")
	}
	e.step(t, 3*time.Second)
	got := mustSSM(e.ssm.ListCommandInvocations(ctx, &ssm.ListCommandInvocationsInput{CommandId: cmd.CommandId}))(t)
	if len(got.CommandInvocations) != 2 || got.CommandInvocations[0].Status != "TimedOut" || aws.ToString(got.CommandInvocations[1].StatusDetails) != "Terminated" {
		t.Fatalf("command invocations: %+v", got.CommandInvocations)
	}
	if len(started) != 0 {
		t.Fatal("command dispatched beyond MaxErrors")
	}
	next := mustSSM(e.ssm.SendCommand(ctx, &ssm.SendCommandInput{InstanceIds: ids[:1], DocumentName: aws.String("AWS-RunShellScript"), Parameters: map[string][]string{"commands": {"sleep 100"}}}))(t).Command
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("second command did not start")
	}
	mustSSM(e.ssm.CancelCommand(ctx, &ssm.CancelCommandInput{CommandId: next.CommandId}))(t)
	if v := e.waitCommand(t, aws.ToString(next.CommandId), ids[0], "awsrunShellScript"); v.Status != "Cancelled" {
		t.Fatalf("cancelled status = %s", v.Status)
	}
}

func TestStateManagerScheduleAndInventory(t *testing.T) {
	fake := containerstest.New()
	fake.GuestExecFunc = func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
		switch args[0] {
		case "cat":
			return []byte("NAME=Debian\nVERSION_ID=12\n"), nil, nil
		default:
			return []byte("bash\t5.2\tarm64\n"), nil, nil
		}
	}
	e := systems(t, fake, "off")
	e.profile(t)
	id := e.launch(t, 1, true)[0]
	ctx := t.Context()
	a := mustSSM(e.ssm.CreateAssociation(ctx, &ssm.CreateAssociationInput{Name: aws.String("AWS-GatherSoftwareInventory"),
		Targets: []ssmtypes.Target{{Key: aws.String("InstanceIds"), Values: []string{id}}}, ScheduleExpression: aws.String("rate(30 minutes)"),
	}))(t).AssociationDescription
	passes := func(want int) {
		t.Helper()
		untilSSM(t, func(ctx context.Context) bool {
			e.stack.Tick(ctx)
			r := mustSSM(e.ssm.DescribeAssociationExecutions(ctx, &ssm.DescribeAssociationExecutionsInput{AssociationId: a.AssociationId}))(t)
			return len(r.AssociationExecutions) == want && aws.ToString(r.AssociationExecutions[0].Status) == "Success"
		})
	}
	passes(1)
	e.step(t, 30*time.Minute)
	passes(2)
	entries := mustSSM(e.ssm.ListInventoryEntries(ctx, &ssm.ListInventoryEntriesInput{InstanceId: &id, TypeName: aws.String("AWS:Application")}))(t)
	if len(entries.Entries) != 1 || entries.Entries[0]["Name"] != "bash" {
		t.Fatalf("inventory entries = %+v", entries.Entries)
	}
	fetched := mustSSM(e.ssm.GetInventory(ctx, &ssm.GetInventoryInput{Filters: []ssmtypes.InventoryFilter{{Key: aws.String("AWS:InstanceInformation.PlatformName"), Values: []string{"Debian"}}}}))(t)
	if len(fetched.Entities) != 1 || aws.ToString(fetched.Entities[0].Id) != id {
		t.Fatalf("inventory = %+v", fetched.Entities)
	}
}

func TestAutomationClockApprovalBranchAndAPI(t *testing.T) {
	e := systems(t, containerstest.New(), "enforce")
	ctx := t.Context()
	role := mustSSM(iam.NewFromConfig(e.cfg).CreateRole(ctx, &iam.CreateRoleInput{
		RoleName:                 aws.String("ssm-automation"),
		AssumeRolePolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ssm.amazonaws.com"},"Action":"sts:AssumeRole"}]}`),
	}))(t).Role
	mustSSM(iam.NewFromConfig(e.cfg).PutRolePolicy(ctx, &iam.PutRolePolicyInput{RoleName: role.RoleName, PolicyName: aws.String("parameter"),
		PolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ssm:PutParameter","Resource":"arn:aws:ssm:us-east-1:000000000000:parameter/automation/test"}]}`)}))(t)
	content := `schemaVersion: '0.3'
assumeRole: '{{ AutomationAssumeRole }}'
parameters:
  AutomationAssumeRole:
    type: String
  Value:
    type: String
outputs: [write.Version]
mainSteps:
  - name: delay
    action: aws:sleep
    inputs: {Duration: PT1M}
  - name: decide
    action: aws:branch
    inputs:
      Choices:
        - Variable: '{{ Value }}'
          StringEquals: hello
          NextStep: approval
      Default: unsupported
  - name: unsupported
    action: aws:executeScript
  - name: approval
    action: aws:approve
    inputs: {MinRequiredApprovals: 1}
  - name: write
    action: aws:executeAwsApi
    inputs: {Service: ssm, Api: PutParameter, Name: /automation/test, Type: String, Value: '{{ Value }}'}
    outputs: [{Name: Version, Selector: $.Version, Type: Integer}]
`
	name := aws.String("automation-test")
	mustSSM(e.ssm.CreateDocument(ctx, &ssm.CreateDocumentInput{Name: name, Content: &content, DocumentType: ssmtypes.DocumentTypeAutomation, DocumentFormat: ssmtypes.DocumentFormatYaml}))(t)
	start := mustSSM(e.ssm.StartAutomationExecution(ctx, &ssm.StartAutomationExecutionInput{DocumentName: name, Parameters: map[string][]string{
		"Value": {"hello"}, "AutomationAssumeRole": {aws.ToString(role.Arn)},
	}}))(t)
	get := func(ctx context.Context) *ssmtypes.AutomationExecution {
		return mustSSM(e.ssm.GetAutomationExecution(ctx, &ssm.GetAutomationExecutionInput{AutomationExecutionId: start.AutomationExecutionId}))(t).AutomationExecution
	}
	e.step(t, time.Minute-time.Second)
	if got := get(ctx); aws.ToString(got.CurrentStepName) != "delay" {
		t.Fatalf("step = %s", aws.ToString(got.CurrentStepName))
	}
	e.step(t, time.Second)
	if got := get(ctx); got.AutomationExecutionStatus != "Waiting" || aws.ToString(got.CurrentStepName) != "approval" {
		t.Fatalf("automation = %+v", got)
	}
	mustSSM(e.ssm.SendAutomationSignal(ctx, &ssm.SendAutomationSignalInput{AutomationExecutionId: start.AutomationExecutionId, SignalType: ssmtypes.SignalTypeApprove}))(t)
	untilSSM(t, func(ctx context.Context) bool {
		got := get(ctx)
		if got.AutomationExecutionStatus == "Failed" {
			t.Fatalf("automation failed: %s", aws.ToString(got.FailureMessage))
		}
		return got.AutomationExecutionStatus == "Success"
	})
	got := get(ctx)
	if out := got.Outputs["write.Version"]; len(out) != 1 || out[0] != "1" {
		t.Fatalf("automation outputs = %v", got.Outputs)
	}
	history := mustSSM(e.ssm.DescribeAutomationStepExecutions(ctx, &ssm.DescribeAutomationStepExecutionsInput{AutomationExecutionId: start.AutomationExecutionId}))(t)
	if len(history.StepExecutions) != 4 {
		t.Fatalf("steps = %+v", history.StepExecutions)
	}
}

func TestAutomationRunsCommandDocument(t *testing.T) {
	fake := containerstest.New()
	fake.GuestExecFunc = func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
		return []byte(args[2]), nil, nil
	}
	e := systems(t, fake, "off")
	e.profile(t)
	id := e.launch(t, 1, true)[0]
	ctx := t.Context()
	commandName := "custom-command"
	command := `{"schemaVersion":"2.2","parameters":{"Message":{"type":"String","default":"default"}},
		"mainSteps":[{"name":"first","action":"aws:runShellScript","inputs":{"runCommand":["echo {{ Message }}"]}}]}`
	mustSSM(e.ssm.CreateDocument(ctx, &ssm.CreateDocumentInput{Name: &commandName, Content: &command}))(t)
	name := "automation-command"
	automation := `schemaVersion: '0.3'
parameters:
  InstanceId: {type: String}
  Message: {type: String}
outputs: [run.Output]
mainSteps:
  - name: run
    action: aws:runCommand
    inputs:
      DocumentName: custom-command
      InstanceIds: ['{{ InstanceId }}']
      Parameters:
        Message: '{{ Message }}'
`
	mustSSM(e.ssm.CreateDocument(ctx, &ssm.CreateDocumentInput{Name: &name, Content: &automation, DocumentType: ssmtypes.DocumentTypeAutomation, DocumentFormat: ssmtypes.DocumentFormatYaml}))(t)
	started := mustSSM(e.ssm.StartAutomationExecution(ctx, &ssm.StartAutomationExecutionInput{DocumentName: &name, Parameters: map[string][]string{
		"InstanceId": {id}, "Message": {"hello automation"},
	}}))(t)
	untilSSM(t, func(ctx context.Context) bool {
		e.stack.Tick(ctx)
		got := mustSSM(e.ssm.GetAutomationExecution(ctx, &ssm.GetAutomationExecutionInput{AutomationExecutionId: started.AutomationExecutionId}))(t).AutomationExecution
		if got.AutomationExecutionStatus == "Failed" {
			t.Fatalf("Automation failed: %s", aws.ToString(got.FailureMessage))
		}
		if got.AutomationExecutionStatus != "Success" {
			return false
		}
		output := got.Outputs["run.Output"]
		if len(output) != 1 || output[0] != "echo hello automation" {
			t.Fatalf("Automation command output = %v", output)
		}
		return true
	})
}
