package ecs_test

import (
	"errors"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/ecs"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdk "github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/smithy-go"
)

func require[T any](t *testing.T) func(T, error) T {
	t.Helper()
	return func(out T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
}

func testService(t *testing.T, runtime containers.Runtime) (*sdk.Client, func(int)) {
	t.Helper()
	edge := awstest.New(t)
	clock := awstest.NewClock()
	svc := ecs.Open(edge.StateDir, clock.Now, ecs.Options{Runtime: runtime, Random: rand.NewChaCha8([32]byte{1})})
	t.Cleanup(func() {
		if err := svc.Close(); err != nil {
			t.Error(err)
		}
	})
	edge.Edge.Handle("ecs", svc.Handler(), ecs.TargetPrefix)
	return sdk.NewFromConfig(edge.Config()), func(n int) {
		for range n {
			clock.Advance(time.Second)
			svc.Tick(t.Context())
		}
	}
}

func clusterAndDefinition(t *testing.T, c *sdk.Client, image string) (cluster, definition *string) {
	t.Helper()
	ctx := t.Context()
	cluster = require[*sdk.CreateClusterOutput](t)(c.CreateCluster(ctx, &sdk.CreateClusterInput{
		ClusterName: aws.String("demo"), CapacityProviders: []string{"FARGATE", "FARGATE_SPOT"},
	})).Cluster.ClusterArn
	definition = registerDefinition(t, c, image).TaskDefinitionArn
	return cluster, definition
}

func registerDefinition(t *testing.T, c *sdk.Client, image string) *types.TaskDefinition {
	t.Helper()
	return require[*sdk.RegisterTaskDefinitionOutput](t)(c.RegisterTaskDefinition(t.Context(), &sdk.RegisterTaskDefinitionInput{
		Family: aws.String("web"), NetworkMode: types.NetworkModeAwsvpc, RequiresCompatibilities: []types.Compatibility{types.CompatibilityFargate},
		Cpu: aws.String("256"), Memory: aws.String("512"),
		ContainerDefinitions: []types.ContainerDefinition{{Name: aws.String("app"), Image: aws.String(image)}},
	})).TaskDefinition
}

func errorCode(err error) string {
	var apiError smithy.APIError
	if errors.As(err, &apiError) {
		return apiError.ErrorCode()
	}
	return ""
}

func TestTaskLifecycle(t *testing.T) {
	fake := containerstest.New()
	c, tick := testService(t, fake)
	cluster, def := clusterAndDefinition(t, c, "worker:test")
	run := require[*sdk.RunTaskOutput](t)(c.RunTask(t.Context(), &sdk.RunTaskInput{
		Cluster: cluster, TaskDefinition: def, CapacityProviderStrategy: []types.CapacityProviderStrategyItem{
			{CapacityProvider: aws.String("FARGATE_SPOT"), Weight: 1},
		}, EnableExecuteCommand: true,
	}))
	task := run.Tasks[0].TaskArn
	if aws.ToString(run.Tasks[0].LastStatus) != "PROVISIONING" || aws.ToString(run.Tasks[0].CapacityProviderName) != "FARGATE_SPOT" {
		t.Fatalf("RunTask returned %+v", run)
	}
	status := func() string {
		out := require[*sdk.DescribeTasksOutput](t)(c.DescribeTasks(t.Context(), &sdk.DescribeTasksInput{Cluster: cluster, Tasks: []string{*task}}))
		return aws.ToString(out.Tasks[0].LastStatus)
	}
	for _, want := range []string{"PENDING", "ACTIVATING", "RUNNING"} {
		tick(1)
		if got := status(); got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	}
	checkTaskWaiter(t, c, cluster, task, true)
	if len(fake.Started) != 1 || fake.Started[0].Image != "worker:test" {
		t.Fatalf("started %+v", fake.Started)
	}
	require[*sdk.ExecuteCommandOutput](t)(c.ExecuteCommand(t.Context(), &sdk.ExecuteCommandInput{Cluster: cluster, Task: task, Command: aws.String("true"), Interactive: true}))
	stop := require[*sdk.StopTaskOutput](t)(c.StopTask(t.Context(), &sdk.StopTaskInput{Cluster: cluster, Task: task, Reason: aws.String("done")}))
	if stop.Task.StopCode != types.TaskStopCodeUserInitiated || aws.ToString(stop.Task.StoppedReason) != "done" || status() != "DEACTIVATING" {
		t.Fatalf("StopTask returned %+v", stop.Task)
	}
	for _, want := range []string{"STOPPING", "DEPROVISIONING", "STOPPED"} {
		tick(1)
		if got := status(); got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	}
	checkTaskWaiter(t, c, cluster, task, false)
}

func checkTaskWaiter(t *testing.T, c *sdk.Client, cluster, task *string, running bool) {
	t.Helper()
	in := &sdk.DescribeTasksInput{Cluster: cluster, Tasks: []string{*task}}
	var err error
	if running {
		err = sdk.NewTasksRunningWaiter(c).Wait(t.Context(), in, time.Second)
	} else {
		err = sdk.NewTasksStoppedWaiter(c).Wait(t.Context(), in, time.Second)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestServiceReplacesAndDeploys(t *testing.T) {
	c, tick := testService(t, containerstest.New())
	cluster, first := clusterAndDefinition(t, c, "worker:v1")
	const name = "workers"
	require[*sdk.CreateServiceOutput](t)(c.CreateService(t.Context(), &sdk.CreateServiceInput{
		Cluster: cluster, TaskDefinition: first, ServiceName: aws.String(name), DesiredCount: aws.Int32(2),
		DeploymentConfiguration: &types.DeploymentConfiguration{MinimumHealthyPercent: aws.Int32(100), MaximumPercent: aws.Int32(150)},
	}))
	describe := func() types.Service {
		out := require[*sdk.DescribeServicesOutput](t)(c.DescribeServices(t.Context(), &sdk.DescribeServicesInput{Cluster: cluster, Services: []string{name}}))
		return out.Services[0]
	}
	list := func() []string {
		return require[*sdk.ListTasksOutput](t)(c.ListTasks(t.Context(), &sdk.ListTasksInput{Cluster: cluster, ServiceName: aws.String(name)})).TaskArns
	}
	tick(4)
	oldTasks := list()
	if len(oldTasks) != 2 || describe().RunningCount != 2 {
		t.Fatalf("service %+v tasks %v", describe(), oldTasks)
	}
	require[*sdk.StopTaskOutput](t)(c.StopTask(t.Context(), &sdk.StopTaskInput{Cluster: cluster, Task: aws.String(oldTasks[0])}))
	tick(4)
	if got := list(); len(got) != 2 || slices.Contains(got, oldTasks[0]) || describe().RunningCount != 2 {
		t.Fatalf("replacement tasks %v, service %+v", got, describe())
	}
	second := registerDefinition(t, c, "worker:v2")
	require[*sdk.UpdateServiceOutput](t)(c.UpdateService(t.Context(), &sdk.UpdateServiceInput{
		Cluster: cluster, Service: aws.String(name), TaskDefinition: second.TaskDefinitionArn,
	}))
	for range 12 {
		tick(1)
		svc := describe()
		if svc.RunningCount < 2 || svc.RunningCount+svc.PendingCount > 3 {
			t.Fatalf("deployment bounds: %+v", svc)
		}
	}
	svc := describe()
	if len(svc.Deployments) != 1 || svc.Deployments[0].RolloutState != types.DeploymentRolloutStateCompleted ||
		aws.ToString(svc.TaskDefinition) != aws.ToString(second.TaskDefinitionArn) || len(svc.Events) == 0 {
		t.Fatalf("rollout: %+v", svc)
	}
	if err := sdk.NewServicesStableWaiter(c).Wait(t.Context(), &sdk.DescribeServicesInput{Cluster: cluster, Services: []string{name}}, time.Second); err != nil {
		t.Fatal(err)
	}
	described := require[*sdk.DescribeTasksOutput](t)(c.DescribeTasks(t.Context(), &sdk.DescribeTasksInput{Cluster: cluster, Tasks: list()}))
	for _, task := range described.Tasks {
		if aws.ToString(task.TaskDefinitionArn) != aws.ToString(second.TaskDefinitionArn) {
			t.Fatalf("old task: %+v", task)
		}
	}
}

func TestCircuitBreakerRollback(t *testing.T) {
	fake := containerstest.New()
	fake.Missing = map[string]bool{"missing:test": true}
	c, tick := testService(t, fake)
	cluster, stable := clusterAndDefinition(t, c, "worker:test")
	name := aws.String("workers")
	require[*sdk.CreateServiceOutput](t)(c.CreateService(t.Context(), &sdk.CreateServiceInput{
		Cluster: cluster, TaskDefinition: stable, ServiceName: name, DesiredCount: aws.Int32(1),
		DeploymentConfiguration: &types.DeploymentConfiguration{
			DeploymentCircuitBreaker: &types.DeploymentCircuitBreaker{Enable: true, Rollback: true},
		},
	}))
	tick(4)
	broken := registerDefinition(t, c, "missing:test")
	require[*sdk.UpdateServiceOutput](t)(c.UpdateService(t.Context(), &sdk.UpdateServiceInput{
		Cluster: cluster, Service: name, TaskDefinition: broken.TaskDefinitionArn,
	}))
	tick(20)
	out := require[*sdk.DescribeServicesOutput](t)(c.DescribeServices(t.Context(), &sdk.DescribeServicesInput{Cluster: cluster, Services: []string{*name}}))
	svc := out.Services[0]
	if aws.ToString(svc.TaskDefinition) != *stable || svc.RunningCount != 1 ||
		!slices.ContainsFunc(svc.Events, func(event types.ServiceEvent) bool {
			return aws.ToString(event.Message) == "(service workers) deployment failed to start: tasks failed to start."
		}) {
		t.Fatalf("rollback: %+v", svc)
	}
}

func TestWithoutDockerAndErrors(t *testing.T) {
	c, tick := testService(t, nil)
	ctx := t.Context()
	_, err := c.ListTasks(ctx, &sdk.ListTasksInput{Cluster: aws.String("missing")})
	if errorCode(err) != "ClusterNotFoundException" {
		t.Fatalf("ListTasks: %v", err)
	}
	cluster, first := clusterAndDefinition(t, c, "unavailable:test")
	_, err = c.RunTask(ctx, &sdk.RunTaskInput{Cluster: cluster, TaskDefinition: first, Count: aws.Int32(11)})
	if errorCode(err) != "InvalidParameterException" {
		t.Fatalf("RunTask: %v", err)
	}
	second := registerDefinition(t, c, "unavailable:v2")
	out := require[*sdk.RunTaskOutput](t)(c.RunTask(ctx, &sdk.RunTaskInput{Cluster: cluster, TaskDefinition: aws.String("web")}))
	task := out.Tasks[0].TaskArn
	if aws.ToString(out.Tasks[0].TaskDefinitionArn) != aws.ToString(second.TaskDefinitionArn) {
		t.Fatalf("latest revision: %+v", out)
	}
	tick(3)
	checkTaskWaiter(t, c, cluster, task, true)
	require[*sdk.DeregisterTaskDefinitionOutput](t)(c.DeregisterTaskDefinition(ctx, &sdk.DeregisterTaskDefinitionInput{TaskDefinition: first}))
	deleted := require[*sdk.DeleteTaskDefinitionsOutput](t)(c.DeleteTaskDefinitions(ctx, &sdk.DeleteTaskDefinitionsInput{TaskDefinitions: []string{*first}}))
	if len(deleted.TaskDefinitions) != 1 || deleted.TaskDefinitions[0].Status != types.TaskDefinitionStatusDeleteInProgress {
		t.Fatalf("delete: %+v", deleted)
	}
	tick(1)
	_, err = c.DescribeTaskDefinition(ctx, &sdk.DescribeTaskDefinitionInput{TaskDefinition: first})
	if errorCode(err) != "ClientException" {
		t.Fatalf("DescribeTaskDefinition: %v", err)
	}
}

func TestRunTaskIdempotency(t *testing.T) {
	c, _ := testService(t, nil)
	cluster, def := clusterAndDefinition(t, c, "worker:test")
	ctx := t.Context()
	in := &sdk.RunTaskInput{Cluster: cluster, TaskDefinition: def, ClientToken: aws.String("retry-token")}
	first := require[*sdk.RunTaskOutput](t)(c.RunTask(ctx, in))
	retry := require[*sdk.RunTaskOutput](t)(c.RunTask(ctx, in))
	if *first.Tasks[0].TaskArn != *retry.Tasks[0].TaskArn {
		t.Fatalf("retry created a second task: %s, %s", *first.Tasks[0].TaskArn, *retry.Tasks[0].TaskArn)
	}
	in.Count = aws.Int32(2)
	if _, err := c.RunTask(ctx, in); errorCode(err) != "ConflictException" {
		t.Fatalf("expected ConflictException, got %v", err)
	}
}
