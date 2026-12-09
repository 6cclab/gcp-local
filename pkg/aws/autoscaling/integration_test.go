package autoscaling_test

import (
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
	"github.com/aws/aws-sdk-go-v2/service/iam"

	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

func TestTargetTrackingUsesPublishedMetrics(t *testing.T) {
	e := openTest(t, containerstest.New())
	e.create(1)
	e.tick(2)
	policy := must(e.as.PutScalingPolicy(e.ctx, &as.PutScalingPolicyInput{AutoScalingGroupName: e.name, PolicyName: aws.String("cpu"),
		PolicyType: aws.String("TargetTrackingScaling"), TargetTrackingConfiguration: &types.TargetTrackingConfiguration{
			TargetValue: aws.Float64(50), PredefinedMetricSpecification: &types.PredefinedMetricSpecification{PredefinedMetricType: types.MetricTypeASGAverageCPUUtilization},
		}}))(t)
	if len(policy.Alarms) != 2 {
		t.Fatalf("alarms = %+v", policy.Alarms)
	}
	alarms := must(e.cw.DescribeAlarms(e.ctx, &cw.DescribeAlarmsInput{AlarmNamePrefix: aws.String("TargetTracking-workers-Alarm")}))(t)
	if len(alarms.MetricAlarms) != 2 {
		t.Fatalf("CloudWatch alarms = %+v", alarms.MetricAlarms)
	}
	for _, alarm := range alarms.MetricAlarms {
		if aws.ToString(alarm.Namespace) != "AWS/EC2" || aws.ToString(alarm.MetricName) != "CPUUtilization" ||
			len(alarm.Dimensions) != 1 || aws.ToString(alarm.Dimensions[0].Name) != "AutoScalingGroupName" ||
			aws.ToString(alarm.Dimensions[0].Value) != *e.name || alarm.StateValue != cwtypes.StateValueInsufficientData {
			t.Fatalf("unexpected generated alarm: %+v", alarm)
		}
	}
	for range 3 {
		must(e.cw.PutMetricData(e.ctx, &cw.PutMetricDataInput{Namespace: aws.String("AWS/EC2"),
			MetricData: []cwtypes.MetricDatum{{MetricName: aws.String("CPUUtilization"), Value: aws.Float64(80),
				Dimensions: []cwtypes.Dimension{{Name: aws.String("AutoScalingGroupName"), Value: e.name}}, Timestamp: aws.Time(e.clock.Now())}},
		}))(t)
		e.advance(time.Minute)
	}
	e.tick(1)
	e.ready(2)
	must(e.as.DeletePolicy(e.ctx, &as.DeletePolicyInput{AutoScalingGroupName: e.name, PolicyName: aws.String("cpu")}))(t)
	alarms = must(e.cw.DescribeAlarms(e.ctx, &cw.DescribeAlarmsInput{AlarmNamePrefix: aws.String("TargetTracking-workers-Alarm")}))(t)
	if len(alarms.MetricAlarms) != 0 {
		t.Fatal("generated alarms survived policy deletion")
	}
}

func TestEC2AlarmActions(t *testing.T) {
	runtime := containerstest.New()
	e := openTest(t, runtime)
	v := must(e.ec2.RunInstances(e.ctx, &ec2.RunInstancesInput{MinCount: aws.Int32(1), MaxCount: aws.Int32(1),
		LaunchTemplate: &ec2types.LaunchTemplateSpecification{LaunchTemplateId: e.template}}))(t).Instances[0]
	e.tick(1)
	for _, tc := range []struct {
		action string
		state  ec2types.InstanceStateName
	}{
		{"reboot", ec2types.InstanceStateNameRunning},
		{"stop", ec2types.InstanceStateNameStopped},
		{"recover", ec2types.InstanceStateNameRunning},
		{"terminate", ec2types.InstanceStateNameTerminated},
	} {
		arn := "arn:aws:automate:" + e.cfg.Region + ":ec2:" + tc.action
		must(e.cw.PutMetricAlarm(e.ctx, &cw.PutMetricAlarmInput{AlarmName: aws.String(tc.action), Namespace: aws.String("AWS/EC2"),
			MetricName: aws.String("StatusCheckFailed"), Statistic: cwtypes.StatisticMaximum, Period: aws.Int32(60),
			EvaluationPeriods: aws.Int32(1), Threshold: aws.Float64(0), AlarmActions: []string{arn},
			ComparisonOperator: cwtypes.ComparisonOperatorGreaterThanThreshold,
			Dimensions:         []cwtypes.Dimension{{Name: aws.String("InstanceId"), Value: v.InstanceId}}}))(t)
		must(e.cw.SetAlarmState(e.ctx, &cw.SetAlarmStateInput{AlarmName: aws.String(tc.action), StateValue: cwtypes.StateValueAlarm,
			StateReason: aws.String("test EC2 alarm action")}))(t)
		e.tick(1)
		out := must(e.ec2.DescribeInstances(e.ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{*v.InstanceId}}))(t)
		if got := out.Reservations[0].Instances[0].State.Name; got != tc.state {
			t.Fatalf("action %s left instance in %s, want %s", tc.action, got, tc.state)
		}
	}
}

func TestWarmPoolAndScaleInProtection(t *testing.T) {
	runtime := containerstest.New()
	e := openTest(t, runtime)
	e.create(1)
	must(e.as.PutWarmPool(e.ctx, &as.PutWarmPoolInput{AutoScalingGroupName: e.name, MaxGroupPreparedCapacity: aws.Int32(2),
		MinSize: aws.Int32(0), PoolState: types.WarmPoolStateStopped, InstanceReusePolicy: &types.InstanceReusePolicy{ReuseOnScaleIn: aws.Bool(true)}}))(t)
	e.tick(3)
	existing := e.ready(1)[0].InstanceId
	pool := must(e.as.DescribeWarmPool(e.ctx, &as.DescribeWarmPoolInput{AutoScalingGroupName: e.name}))(t)
	if len(pool.Instances) != 1 || pool.Instances[0].LifecycleState != types.LifecycleStateWarmedStopped || len(runtime.Running()) != 1 {
		t.Fatalf("pool = %+v, running = %v", pool.Instances, runtime.Running())
	}
	warm := pool.Instances[0].InstanceId
	e.desired(2)
	e.tick(2)
	members := e.ready(2)
	for _, m := range members {
		if *m.InstanceId != *existing && *m.InstanceId != *warm {
			t.Fatalf("launched %s instead of promoting %s", *m.InstanceId, *warm)
		}
	}
	must(e.as.SetInstanceProtection(e.ctx, &as.SetInstanceProtectionInput{AutoScalingGroupName: e.name,
		InstanceIds: []string{*existing}, ProtectedFromScaleIn: aws.Bool(true)}))(t)
	e.desired(1)
	e.tick(3)
	if *e.ready(1)[0].InstanceId != *existing {
		t.Fatal("scale-in removed the protected instance")
	}
	pool = must(e.as.DescribeWarmPool(e.ctx, &as.DescribeWarmPoolInput{AutoScalingGroupName: e.name}))(t)
	if len(pool.Instances) != 1 || *pool.Instances[0].InstanceId != *warm || pool.Instances[0].LifecycleState != types.LifecycleStateWarmedStopped {
		t.Fatalf("pool after scale-in = %+v", pool.Instances)
	}
}

func TestInstanceProfileRequiresPassRole(t *testing.T) {
	e := openTest(t, containerstest.New())
	identity := iam.NewFromConfig(e.cfg)
	role := must(identity.CreateRole(e.ctx, &iam.CreateRoleInput{RoleName: aws.String("worker-role"),
		AssumeRolePolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}`)}))(t).Role
	profile := must(identity.CreateInstanceProfile(e.ctx, &iam.CreateInstanceProfileInput{InstanceProfileName: aws.String("worker-profile")}))(t).InstanceProfile
	must(identity.AddRoleToInstanceProfile(e.ctx, &iam.AddRoleToInstanceProfileInput{InstanceProfileName: profile.InstanceProfileName, RoleName: role.RoleName}))(t)
	lt := must(e.ec2.CreateLaunchTemplateVersion(e.ctx, &ec2.CreateLaunchTemplateVersionInput{LaunchTemplateId: e.template, SourceVersion: aws.String("1"),
		LaunchTemplateData: &ec2types.RequestLaunchTemplateData{IamInstanceProfile: &ec2types.LaunchTemplateIamInstanceProfileSpecificationRequest{
			Name: profile.InstanceProfileName,
		}}}))(t)
	user := must(identity.CreateUser(e.ctx, &iam.CreateUserInput{UserName: aws.String("scaling-admin")}))(t).User
	key := must(identity.CreateAccessKey(e.ctx, &iam.CreateAccessKeyInput{UserName: user.UserName}))(t).AccessKey
	must(identity.PutUserPolicy(e.ctx, &iam.PutUserPolicyInput{UserName: user.UserName, PolicyName: aws.String("scaling"),
		PolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"autoscaling:*","Resource":"*"}]}`)}))(t)
	cfg := e.cfg
	cfg.Credentials = credentials.NewStaticCredentialsProvider(*key.AccessKeyId, *key.SecretAccessKey, "")
	client := as.NewFromConfig(cfg)
	in := &as.CreateAutoScalingGroupInput{AutoScalingGroupName: e.name, MinSize: aws.Int32(1), MaxSize: aws.Int32(1),
		LaunchTemplate: &types.LaunchTemplateSpecification{LaunchTemplateId: lt.LaunchTemplateVersion.LaunchTemplateId, Version: aws.String("2")}}
	if _, err := client.CreateAutoScalingGroup(e.ctx, in); err == nil || !strings.Contains(err.Error(), "iam:PassRole") {
		t.Fatalf("create without iam:PassRole = %v", err)
	}
	must(identity.PutUserPolicy(e.ctx, &iam.PutUserPolicyInput{UserName: user.UserName, PolicyName: aws.String("pass-profile"),
		PolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"iam:PassRole","Resource":"` + *role.Arn + `"}]}`)}))(t)
	must(client.CreateAutoScalingGroup(e.ctx, in))(t)
	e.tick(2)
	e.ready(1)
}
