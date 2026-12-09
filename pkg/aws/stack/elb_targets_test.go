package stack_test

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	asg "github.com/aws/aws-sdk-go-v2/service/autoscaling"
	asgtypes "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	ec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	ecs "github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	elb "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	elbtypes "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

func makeTargetGroup(t *testing.T, c *elb.Client, name string, typ elbtypes.TargetTypeEnum, port int32) *string {
	t.Helper()
	return mustOK[*elb.CreateTargetGroupOutput](t)(c.CreateTargetGroup(t.Context(), &elb.CreateTargetGroupInput{
		Name: aws.String(name), TargetType: typ, Protocol: "HTTP", Port: aws.Int32(port), HealthCheckIntervalSeconds: aws.Int32(5),
	})).TargetGroups[0].TargetGroupArn
}

func makeTargetListener(t *testing.T, c *elb.Client, name string, group, cert *string) *string {
	t.Helper()
	lb := mustOK[*elb.CreateLoadBalancerOutput](t)(c.CreateLoadBalancer(t.Context(), &elb.CreateLoadBalancerInput{
		Name: aws.String(name),
	})).LoadBalancers[0]
	in := &elb.CreateListenerInput{LoadBalancerArn: lb.LoadBalancerArn, Port: aws.Int32(80), Protocol: "HTTP",
		DefaultActions: []elbtypes.Action{{Type: "forward", TargetGroupArn: group}}}
	if cert != nil {
		in.Port, in.Protocol = aws.Int32(443), "HTTPS"
		in.Certificates = []elbtypes.Certificate{{CertificateArn: cert}}
	}
	return mustOK[*elb.CreateListenerOutput](t)(c.CreateListener(t.Context(), in)).Listeners[0].ListenerArn
}

func targetHealth(t *testing.T, c *elb.Client, group *string) []elbtypes.TargetHealthDescription {
	t.Helper()
	return mustOK[*elb.DescribeTargetHealthOutput](t)(c.DescribeTargetHealth(t.Context(), &elb.DescribeTargetHealthInput{TargetGroupArn: group})).TargetHealthDescriptions
}

func TestELBInstanceTargetLifecycle(t *testing.T) {
	st, edge, clock := open(t)
	ctx := t.Context()
	e := ec2.NewFromConfig(edge.Config())
	c := elb.NewFromConfig(edge.Config())
	group := makeTargetGroup(t, c, "instance-cycle", "instance", 8080)
	makeTargetListener(t, c, "instance-cycle", group, nil)
	vm := mustOK[*ec2.RunInstancesOutput](t)(e.RunInstances(ctx, &ec2.RunInstancesInput{
		ImageId: aws.String("ami-00000000000000004"), MinCount: aws.Int32(1), MaxCount: aws.Int32(1),
	})).Instances[0]
	mustOK[*elb.RegisterTargetsOutput](t)(c.RegisterTargets(ctx, &elb.RegisterTargetsInput{
		TargetGroupArn: group, Targets: []elbtypes.TargetDescription{{Id: vm.InstanceId}},
	}))
	check := func(want elbtypes.TargetHealthStateEnum) {
		t.Helper()
		health := targetHealth(t, c, group)
		if len(health) != 1 || health[0].TargetHealth.State != want {
			t.Fatalf("want %s, target health %v", want, health)
		}
	}
	check("unused")
	clock.Advance(time.Second)
	st.Tick(ctx)
	check("healthy")
	mustOK[*ec2.StopInstancesOutput](t)(e.StopInstances(ctx, &ec2.StopInstancesInput{InstanceIds: []string{*vm.InstanceId}}))
	check("unused")
	clock.Advance(5 * time.Second)
	st.Tick(ctx)
	check("unused")
}

func TestELBAutoScalingTargetLifecycle(t *testing.T) {
	st, edge, clock := open(t)
	ctx := t.Context()
	e := ec2.NewFromConfig(edge.Config())
	a := asg.NewFromConfig(edge.Config())
	c := elb.NewFromConfig(edge.Config())
	group := makeTargetGroup(t, c, "asg-cycle", "instance", 8080)
	makeTargetListener(t, c, "asg-cycle", group, nil)
	template := mustOK[*ec2.CreateLaunchTemplateOutput](t)(e.CreateLaunchTemplate(ctx, &ec2.CreateLaunchTemplateInput{
		LaunchTemplateName: aws.String("elb-workers"),
		LaunchTemplateData: &ec2types.RequestLaunchTemplateData{ImageId: aws.String("ami-00000000000000004")},
	})).LaunchTemplate.LaunchTemplateId
	name := aws.String("elb-workers")
	mustOK[*asg.CreateAutoScalingGroupOutput](t)(a.CreateAutoScalingGroup(ctx, &asg.CreateAutoScalingGroupInput{
		AutoScalingGroupName: name, MinSize: aws.Int32(0), MaxSize: aws.Int32(1), DesiredCapacity: aws.Int32(1),
		LaunchTemplate: &asgtypes.LaunchTemplateSpecification{LaunchTemplateId: template}, TargetGroupARNs: []string{*group},
		LifecycleHookSpecificationList: []asgtypes.LifecycleHookSpecification{{LifecycleHookName: aws.String("wait"), LifecycleTransition: aws.String("autoscaling:EC2_INSTANCE_LAUNCHING")}},
	}))
	tick := func(n int) {
		for range n {
			clock.Advance(time.Second)
			st.Tick(ctx)
		}
	}
	tick(4)
	if got := targetHealth(t, c, group); len(got) != 0 {
		t.Fatal("registered before InService")
	}
	workers := mustOK[*asg.DescribeAutoScalingGroupsOutput](t)(a.DescribeAutoScalingGroups(ctx, &asg.DescribeAutoScalingGroupsInput{
		AutoScalingGroupNames: []string{*name},
	})).AutoScalingGroups[0].Instances
	if len(workers) != 1 || workers[0].LifecycleState != "Pending:Wait" {
		t.Fatalf("workers waiting for launch hook = %+v", workers)
	}
	id := workers[0].InstanceId
	mustOK[*asg.CompleteLifecycleActionOutput](t)(a.CompleteLifecycleAction(ctx, &asg.CompleteLifecycleActionInput{
		AutoScalingGroupName: name, InstanceId: id, LifecycleHookName: aws.String("wait"), LifecycleActionResult: aws.String("CONTINUE"),
	}))
	tick(1)
	if got := targetHealth(t, c, group); len(got) != 1 || aws.ToString(got[0].Target.Id) != *id || got[0].TargetHealth.State != "healthy" {
		t.Fatalf("worker registration = %+v", got)
	}
	mustOK[*asg.EnterStandbyOutput](t)(a.EnterStandby(ctx, &asg.EnterStandbyInput{
		AutoScalingGroupName: name, InstanceIds: []string{*id}, ShouldDecrementDesiredCapacity: aws.Bool(true),
	}))
	if got := targetHealth(t, c, group); len(got) != 1 || got[0].TargetHealth.State != "draining" {
		t.Fatal("standby target is not draining")
	}
	mustOK[*asg.ExitStandbyOutput](t)(a.ExitStandby(ctx, &asg.ExitStandbyInput{AutoScalingGroupName: name, InstanceIds: []string{*id}}))
	tick(1)
	if got := targetHealth(t, c, group); len(got) != 1 || got[0].TargetHealth.State != "healthy" {
		t.Fatal("returning worker was not registered")
	}
	mustOK[*asg.TerminateInstanceInAutoScalingGroupOutput](t)(a.TerminateInstanceInAutoScalingGroup(ctx, &asg.TerminateInstanceInAutoScalingGroupInput{
		InstanceId: id, ShouldDecrementDesiredCapacity: aws.Bool(true),
	}))
	if got := targetHealth(t, c, group); len(got) != 1 || got[0].TargetHealth.State != "draining" {
		t.Fatal("terminating target is not draining")
	}
	clock.Advance(5 * time.Minute)
	st.Tick(ctx)
	if got := targetHealth(t, c, group); len(got) != 0 {
		t.Fatal("terminating target did not disappear")
	}
}

func makeECSService(t *testing.T, c *ecs.Client, group *string, docker bool) {
	t.Helper()
	ctx := t.Context()
	const name = "elb-tasks"
	mustOK[*ecs.CreateClusterOutput](t)(c.CreateCluster(ctx, &ecs.CreateClusterInput{ClusterName: aws.String(name)}))
	image := "alpine:latest"
	container := ecstypes.ContainerDefinition{Name: aws.String("web"), Image: &image, Essential: aws.Bool(true),
		PortMappings: []ecstypes.PortMapping{{ContainerPort: aws.Int32(8080), Protocol: "tcp"}}}
	var network *ecstypes.NetworkConfiguration
	mode, launch := ecstypes.NetworkModeBridge, ecstypes.LaunchTypeEc2
	if docker {
		mode, launch = ecstypes.NetworkModeAwsvpc, ecstypes.LaunchTypeFargate
		container.Image = aws.String("node:22-alpine")
		container.Command = []string{"node", "-e", `require("node:http").createServer((req, res) => res.end(require("node:os").hostname())).listen(8080, "0.0.0.0")`}
		network = &ecstypes.NetworkConfiguration{AwsvpcConfiguration: &ecstypes.AwsVpcConfiguration{Subnets: []string{"subnet-00000000000000001"}}}
	}
	task := mustOK[*ecs.RegisterTaskDefinitionOutput](t)(c.RegisterTaskDefinition(ctx, &ecs.RegisterTaskDefinitionInput{
		Family: aws.String(name), NetworkMode: mode, Cpu: aws.String("256"), Memory: aws.String("512"),
		RequiresCompatibilities: []ecstypes.Compatibility{ecstypes.Compatibility(launch)}, ContainerDefinitions: []ecstypes.ContainerDefinition{container},
	})).TaskDefinition
	mustOK[*ecs.CreateServiceOutput](t)(c.CreateService(ctx, &ecs.CreateServiceInput{
		Cluster: aws.String(name), ServiceName: aws.String(name), TaskDefinition: task.TaskDefinitionArn,
		LaunchType: launch, NetworkConfiguration: network, DesiredCount: aws.Int32(2), HealthCheckGracePeriodSeconds: aws.Int32(30),
		LoadBalancers: []ecstypes.LoadBalancer{{TargetGroupArn: group, ContainerName: aws.String("web"), ContainerPort: aws.Int32(8080)}},
	}))
}

func TestELBECSTargetDrain(t *testing.T) {
	st, edge, clock := open(t)
	ctx := t.Context()
	c := elb.NewFromConfig(edge.Config())
	ec := ecs.NewFromConfig(edge.Config())
	group := makeTargetGroup(t, c, "ecs-cycle", "ip", 8080)
	makeTargetListener(t, c, "ecs-cycle", group, nil)
	mustOK[*elb.ModifyTargetGroupAttributesOutput](t)(c.ModifyTargetGroupAttributes(ctx, &elb.ModifyTargetGroupAttributesInput{
		TargetGroupArn: group, Attributes: []elbtypes.TargetGroupAttribute{{Key: aws.String("deregistration_delay.timeout_seconds"), Value: aws.String("10")}},
	}))
	makeECSService(t, ec, group, false)
	tick := func(n int) {
		for range n {
			clock.Advance(time.Second)
			st.Tick(ctx)
		}
	}
	tick(6)
	health := targetHealth(t, c, group)
	if len(health) != 2 || health[0].TargetHealth.State != "healthy" || health[1].TargetHealth.State != "healthy" {
		t.Fatalf("ECS registrations = %s", describeStates(health))
	}
	mustOK[*ecs.UpdateServiceOutput](t)(ec.UpdateService(ctx, &ecs.UpdateServiceInput{Cluster: aws.String("elb-tasks"), Service: aws.String("elb-tasks"), DesiredCount: aws.Int32(0)}))
	tick(2)
	if health = targetHealth(t, c, group); len(health) != 2 || health[0].TargetHealth.State != "draining" || health[1].TargetHealth.State != "draining" {
		t.Fatalf("ECS registrations while draining = %s", describeStates(health))
	}
	tick(9)
	if len(targetHealth(t, c, group)) != 2 {
		t.Fatal("tasks removed before the drain deadline")
	}
	tick(1)
	if len(targetHealth(t, c, group)) != 0 {
		t.Fatal("tasks retained after the drain deadline")
	}
}

func describeStates(health []elbtypes.TargetHealthDescription) string {
	var states []string
	for _, state := range health {
		states = append(states, fmt.Sprintf("%s:%d %s", aws.ToString(state.Target.Id), aws.ToInt32(state.Target.Port), state.TargetHealth.State))
	}
	return fmt.Sprint(states)
}

func TestELBECSHealthCheckGracePeriod(t *testing.T) {
	st, edge, clock := open(t)
	fake := st.Runtime().(*containerstest.Runtime)
	fake.Handler = func(containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) })
	}
	c := elb.NewFromConfig(edge.Config())
	group := makeTargetGroup(t, c, "ecs-grace", "ip", 8080)
	makeTargetListener(t, c, "ecs-grace", group, nil)
	makeECSService(t, ecs.NewFromConfig(edge.Config()), group, false)
	tick := func(n int) {
		for range n {
			clock.Advance(time.Second)
			st.Tick(t.Context())
		}
	}
	tick(15)
	initial := targetHealth(t, c, group)
	if len(initial) != 2 || initial[0].TargetHealth.State != "unhealthy" || initial[1].TargetHealth.State != "unhealthy" {
		t.Fatalf("tasks should remain registered during grace: %s", describeStates(initial))
	}
	tick(25)
	got := targetHealth(t, c, group)
	for i, target := range initial {
		if i >= len(got) || got[i].TargetHealth.State != "draining" || aws.ToInt32(got[i].Target.Port) != aws.ToInt32(target.Target.Port) {
			t.Fatalf("unhealthy tasks should drain after grace: %s", describeStates(got))
		}
	}
}
