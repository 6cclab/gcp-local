package autoscaling_test

import (
	"context"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	as "github.com/aws/aws-sdk-go-v2/service/autoscaling"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	cw "github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

type testEnv struct {
	t        *testing.T
	ctx      context.Context
	clock    *awstest.Clock
	stack    *stack.Stack
	cfg      aws.Config
	as       *as.Client
	ec2      *ec2.Client
	cw       *cw.Client
	name     *string
	template *string
}

func openTest(t *testing.T, runtime containers.Runtime) testEnv {
	t.Helper()
	clock := awstest.NewClock()
	config := awslocal.DefaultConfig()
	config.IAMEnforcement = "enforce"
	config.StateDir = t.TempDir()
	s, err := stack.Open(config, stack.Options{Now: clock.Now, Runtime: runtime})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	server := httptest.NewServer(s.Edge)
	t.Cleanup(server.Close)
	s.SetEndpoint(server.URL)
	cfg := aws.Config{Region: config.DefaultRegion, BaseEndpoint: aws.String(server.URL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")}
	e := testEnv{t: t, ctx: t.Context(), clock: clock, stack: s, cfg: cfg, as: as.NewFromConfig(cfg),
		ec2: ec2.NewFromConfig(cfg), cw: cw.NewFromConfig(cfg), name: aws.String("workers")}
	lt := must(e.ec2.CreateLaunchTemplate(e.ctx, &ec2.CreateLaunchTemplateInput{LaunchTemplateName: aws.String("worker-template"),
		LaunchTemplateData: &ec2types.RequestLaunchTemplateData{ImageId: aws.String("ami-00000000000000004"), InstanceType: ec2types.InstanceTypeT3Micro}}))(t)
	e.template = lt.LaunchTemplate.LaunchTemplateId
	t.Cleanup(func() {
		ctx := context.Background()
		if _, err := e.as.DeleteAutoScalingGroup(ctx, &as.DeleteAutoScalingGroupInput{AutoScalingGroupName: e.name, ForceDelete: aws.Bool(true)}); err != nil {
			t.Error(err)
		}
		e.clock.Advance(time.Second)
		e.stack.Tick(ctx)
	})
	return e
}

func must[T any](out T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
}

func (e testEnv) create(desired int32, options ...func(*as.CreateAutoScalingGroupInput)) {
	e.t.Helper()
	in := &as.CreateAutoScalingGroupInput{AutoScalingGroupName: e.name, MinSize: aws.Int32(0), MaxSize: aws.Int32(5),
		DesiredCapacity: aws.Int32(desired), DefaultCooldown: aws.Int32(0), DefaultInstanceWarmup: aws.Int32(0),
		LaunchTemplate: &types.LaunchTemplateSpecification{LaunchTemplateId: e.template, Version: aws.String("$Latest")}}
	for _, option := range options {
		option(in)
	}
	must(e.as.CreateAutoScalingGroup(e.ctx, in))(e.t)
}

func (e testEnv) tick(n int) {
	for range n {
		e.advance(time.Second)
	}
}

func (e testEnv) advance(by time.Duration) {
	e.clock.Advance(by)
	e.stack.Tick(e.ctx)
}

func (e testEnv) group() types.AutoScalingGroup {
	e.t.Helper()
	out := must(e.as.DescribeAutoScalingGroups(e.ctx, &as.DescribeAutoScalingGroupsInput{AutoScalingGroupNames: []string{*e.name}}))(e.t)
	if len(out.AutoScalingGroups) != 1 {
		e.t.Fatalf("groups = %+v", out.AutoScalingGroups)
	}
	return out.AutoScalingGroups[0]
}

func (e testEnv) desired(n int32) {
	e.t.Helper()
	must(e.as.SetDesiredCapacity(e.ctx, &as.SetDesiredCapacityInput{AutoScalingGroupName: e.name, DesiredCapacity: aws.Int32(n)}))(e.t)
}

func (e testEnv) ready(n int) []types.Instance {
	e.t.Helper()
	g := e.group()
	if len(g.Instances) != n {
		e.t.Fatalf("want %d group instances, got %+v", n, g.Instances)
	}
	for _, m := range g.Instances {
		if m.LifecycleState != types.LifecycleStateInService || aws.ToString(m.HealthStatus) != "Healthy" {
			e.t.Fatalf("instance %s has state %s, health %s", aws.ToString(m.InstanceId), m.LifecycleState, aws.ToString(m.HealthStatus))
		}
	}
	return g.Instances
}

func TestCapacityBalanceAndExitedContainer(t *testing.T) {
	runtime := containerstest.New()
	e := openTest(t, runtime)
	e.create(0)
	e.desired(3)
	e.tick(2)
	instances := e.ready(3)
	zones := map[string]bool{}
	for _, instance := range instances {
		zones[aws.ToString(instance.AvailabilityZone)] = true
	}
	if len(zones) != 3 {
		t.Fatalf("zones = %v", zones)
	}
	dead := aws.ToString(instances[0].InstanceId)
	for _, name := range runtime.Running() {
		if strings.HasSuffix(name, "-"+dead) {
			if err := runtime.Stop(e.ctx, name); err != nil {
				t.Fatal(err)
			}
		}
	}
	e.tick(2)
	replacements := e.ready(3)
	if slices.ContainsFunc(replacements, func(m types.Instance) bool { return aws.ToString(m.InstanceId) == dead }) {
		t.Fatalf("exited instance %s was kept", dead)
	}
	ec := must(e.ec2.DescribeInstances(e.ctx, &ec2.DescribeInstancesInput{
		InstanceIds: []string{aws.ToString(replacements[0].InstanceId)},
	}))(t).Reservations[0].Instances[0]
	if !slices.ContainsFunc(ec.Tags, func(tag ec2types.Tag) bool {
		return aws.ToString(tag.Key) == "aws:autoscaling:groupName" && aws.ToString(tag.Value) == *e.name
	}) {
		t.Fatalf("EC2 tags = %+v", ec.Tags)
	}
	e.desired(1)
	e.tick(2)
	e.ready(1)
	if len(runtime.Running()) != 1 {
		t.Fatalf("still running %v", runtime.Running())
	}
}

func TestAlarmDrivenStepScaling(t *testing.T) {
	e := openTest(t, containerstest.New())
	e.create(1, func(in *as.CreateAutoScalingGroupInput) {
		in.DefaultCooldown, in.DefaultInstanceWarmup = aws.Int32(90), aws.Int32(30)
	})
	e.tick(2)
	e.ready(1)
	for _, tc := range []struct {
		name       string
		comparison cwtypes.ComparisonOperator
		step       types.StepAdjustment
	}{
		{"high", cwtypes.ComparisonOperatorGreaterThanThreshold, types.StepAdjustment{MetricIntervalLowerBound: aws.Float64(0), ScalingAdjustment: aws.Int32(1)}},
		{"low", cwtypes.ComparisonOperatorLessThanThreshold, types.StepAdjustment{MetricIntervalUpperBound: aws.Float64(0), ScalingAdjustment: aws.Int32(-1)}},
	} {
		p := must(e.as.PutScalingPolicy(e.ctx, &as.PutScalingPolicyInput{AutoScalingGroupName: e.name, PolicyName: aws.String(tc.name),
			PolicyType: aws.String("StepScaling"), AdjustmentType: aws.String("ChangeInCapacity"), StepAdjustments: []types.StepAdjustment{tc.step}}))(t)
		must(e.cw.PutMetricAlarm(e.ctx, &cw.PutMetricAlarmInput{AlarmName: aws.String(tc.name), Namespace: aws.String("Workers"),
			MetricName: aws.String(tc.name), Statistic: cwtypes.StatisticAverage, Period: aws.Int32(60),
			EvaluationPeriods: aws.Int32(1), Threshold: aws.Float64(50), AlarmActions: []string{aws.ToString(p.PolicyARN)}, ComparisonOperator: tc.comparison}))(t)
	}
	e.metric("high", 90)
	e.advance(time.Minute)
	e.tick(1)
	e.ready(2)
	e.metric("high", 10)
	e.metric("low", 10)
	e.advance(time.Minute)
	e.ready(2)
	e.metric("low", 10)
	e.advance(time.Minute)
	e.tick(2)
	e.ready(1)
}

func (e testEnv) metric(name string, value float64) {
	e.t.Helper()
	must(e.cw.PutMetricData(e.ctx, &cw.PutMetricDataInput{Namespace: aws.String("Workers"),
		MetricData: []cwtypes.MetricDatum{{MetricName: aws.String(name), Value: aws.Float64(value), Timestamp: aws.Time(e.clock.Now())}}}))(e.t)
}

func TestScheduledCapacityAndLifecycleHook(t *testing.T) {
	e := openTest(t, containerstest.New())
	e.create(0)
	queue := sqs.NewFromConfig(e.cfg)
	url := must(queue.CreateQueue(e.ctx, &sqs.CreateQueueInput{QueueName: aws.String("hooks")}))(t).QueueUrl
	arn := must(queue.GetQueueAttributes(e.ctx, &sqs.GetQueueAttributesInput{QueueUrl: url,
		AttributeNames: []sqstypes.QueueAttributeName{sqstypes.QueueAttributeNameQueueArn}}))(t).Attributes["QueueArn"]
	must(e.as.PutLifecycleHook(e.ctx, &as.PutLifecycleHookInput{AutoScalingGroupName: e.name, LifecycleHookName: aws.String("configure"),
		LifecycleTransition: aws.String("autoscaling:EC2_INSTANCE_LAUNCHING"), DefaultResult: aws.String("ABANDON"),
		HeartbeatTimeout: aws.Int32(30), NotificationTargetARN: aws.String(arn)}))(t)
	must(e.as.PutScheduledUpdateGroupAction(e.ctx, &as.PutScheduledUpdateGroupActionInput{AutoScalingGroupName: e.name,
		ScheduledActionName: aws.String("morning"), Recurrence: aws.String("1 7 * * *"), TimeZone: aws.String("America/New_York"),
		DesiredCapacity: aws.Int32(1)}))(t)
	e.advance(59 * time.Second)
	e.ready(0)
	e.tick(2)
	waiting := e.group().Instances
	if len(waiting) != 1 || waiting[0].LifecycleState != types.LifecycleStatePendingWait {
		t.Fatalf("expected Pending:Wait, got %+v", waiting)
	}
	msg := must(queue.ReceiveMessage(e.ctx, &sqs.ReceiveMessageInput{QueueUrl: url}))(t).Messages
	if len(msg) != 1 || !strings.Contains(aws.ToString(msg[0].Body), aws.ToString(waiting[0].InstanceId)) {
		t.Fatalf("lifecycle notification = %+v", msg)
	}
	e.tick(2)
	must(e.as.CompleteLifecycleAction(e.ctx, &as.CompleteLifecycleActionInput{AutoScalingGroupName: e.name, LifecycleHookName: aws.String("configure"),
		InstanceId: waiting[0].InstanceId, LifecycleActionResult: aws.String("CONTINUE")}))(t)
	e.ready(1)
}

func TestScaleInOrderAndInstanceRefresh(t *testing.T) {
	e := openTest(t, containerstest.New())
	e.create(1, func(in *as.CreateAutoScalingGroupInput) {
		in.AvailabilityZones = []string{e.cfg.Region + "a"}
		in.TerminationPolicies = []string{"OldestInstance"}
	})
	e.tick(2)
	old := e.ready(1)[0]
	e.desired(2)
	e.tick(2)
	e.ready(2)
	e.desired(1)
	e.tick(2)
	before := e.ready(1)[0]
	if aws.ToString(before.InstanceId) == aws.ToString(old.InstanceId) {
		t.Fatal("oldest instance survived scale-in")
	}
	must(e.ec2.CreateLaunchTemplateVersion(e.ctx, &ec2.CreateLaunchTemplateVersionInput{LaunchTemplateId: e.template, SourceVersion: aws.String("1"),
		LaunchTemplateData: &ec2types.RequestLaunchTemplateData{InstanceType: ec2types.InstanceTypeT3Small}}))(t)
	ref := must(e.as.StartInstanceRefresh(e.ctx, &as.StartInstanceRefreshInput{AutoScalingGroupName: e.name,
		Preferences: &types.RefreshPreferences{MinHealthyPercentage: aws.Int32(100), InstanceWarmup: aws.Int32(2), CheckpointPercentages: []int32{100}}}))(t)
	e.tick(1)
	if got := e.group().Instances; len(got) != 2 {
		t.Fatalf("refresh should launch before terminating with minimum healthy 100%%, got %d", len(got))
	}
	e.tick(5)
	after := e.ready(1)[0]
	if aws.ToString(before.InstanceId) == aws.ToString(after.InstanceId) || aws.ToString(after.InstanceType) != "t3.small" ||
		after.LaunchTemplate == nil || aws.ToString(after.LaunchTemplate.Version) != "2" {
		t.Fatalf("refresh did not replace the instance with template version 2: %+v", after)
	}
	refresh := must(e.as.DescribeInstanceRefreshes(e.ctx, &as.DescribeInstanceRefreshesInput{AutoScalingGroupName: e.name,
		InstanceRefreshIds: []string{aws.ToString(ref.InstanceRefreshId)}}))(t).InstanceRefreshes[0]
	if refresh.Status != types.InstanceRefreshStatusSuccessful || aws.ToInt32(refresh.PercentageComplete) != 100 ||
		!slices.Equal(refresh.Preferences.CheckpointPercentages, []int32{100}) {
		t.Fatalf("refresh = %+v", refresh)
	}
}

// A simple scaling policy run with HonorCooldown does nothing until the
// group's cooldown has passed since the last scaling activity.
func TestSimpleScalingHonorsCooldown(t *testing.T) {
	e := openTest(t, containerstest.New())
	e.create(1, func(in *as.CreateAutoScalingGroupInput) { in.DefaultCooldown = aws.Int32(300) })
	e.tick(2)
	e.ready(1)
	p := must(e.as.PutScalingPolicy(e.ctx, &as.PutScalingPolicyInput{AutoScalingGroupName: e.name, PolicyName: aws.String("add-one"),
		PolicyType: aws.String("SimpleScaling"), AdjustmentType: aws.String("ChangeInCapacity"), ScalingAdjustment: aws.Int32(1)}))(t)
	execute := func() {
		_, _ = e.as.ExecutePolicy(e.ctx, &as.ExecutePolicyInput{AutoScalingGroupName: e.name, PolicyName: p.PolicyARN, HonorCooldown: aws.Bool(true)})
	}
	e.advance(301 * time.Second)
	execute()
	e.tick(2)
	e.ready(2)
	execute()
	e.tick(2)
	if got := aws.ToInt32(e.group().DesiredCapacity); got != 2 {
		t.Fatalf("desired capacity during cooldown = %d, want 2", got)
	}
	e.advance(301 * time.Second)
	execute()
	e.tick(2)
	e.ready(3)
}
