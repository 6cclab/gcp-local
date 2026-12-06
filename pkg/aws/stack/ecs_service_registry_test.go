package stack_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ecs "github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	sd "github.com/aws/aws-sdk-go-v2/service/servicediscovery"
)

// A task of an ECS service with a serviceRegistries entry is an instance of
// the Cloud Map service while it runs.
func TestECSServiceRegistryRegistersTasks(t *testing.T) {
	st, edge, clock := open(t)
	ctx := t.Context()
	c := ecs.NewFromConfig(edge.Config())
	m := sd.NewFromConfig(edge.Config())

	op := mustOK[*sd.CreateHttpNamespaceOutput](t)(m.CreateHttpNamespace(ctx, &sd.CreateHttpNamespaceInput{Name: aws.String("apps")}))
	ns := mustOK[*sd.GetOperationOutput](t)(m.GetOperation(ctx, &sd.GetOperationInput{OperationId: op.OperationId})).Operation.Targets["NAMESPACE"]
	registry := mustOK[*sd.CreateServiceOutput](t)(m.CreateService(ctx, &sd.CreateServiceInput{Name: aws.String("web"), NamespaceId: aws.String(ns)})).Service

	cluster := mustOK[*ecs.CreateClusterOutput](t)(c.CreateCluster(ctx, &ecs.CreateClusterInput{ClusterName: aws.String("demo")})).Cluster.ClusterArn
	definition := mustOK[*ecs.RegisterTaskDefinitionOutput](t)(c.RegisterTaskDefinition(ctx, &ecs.RegisterTaskDefinitionInput{
		Family: aws.String("web"), NetworkMode: ecstypes.NetworkModeAwsvpc, RequiresCompatibilities: []ecstypes.Compatibility{ecstypes.CompatibilityFargate},
		Cpu: aws.String("256"), Memory: aws.String("512"),
		ContainerDefinitions: []ecstypes.ContainerDefinition{{Name: aws.String("app"), Image: aws.String("web:v1"), PortMappings: []ecstypes.PortMapping{{ContainerPort: aws.Int32(8080)}}}},
	})).TaskDefinition.TaskDefinitionArn
	mustOK[*ecs.CreateServiceOutput](t)(c.CreateService(ctx, &ecs.CreateServiceInput{
		Cluster: cluster, TaskDefinition: definition, ServiceName: aws.String("web"), DesiredCount: aws.Int32(2),
		ServiceRegistries: []ecstypes.ServiceRegistry{{RegistryArn: registry.Arn, ContainerName: aws.String("app"), ContainerPort: aws.Int32(8080)}},
	}))
	tick := func(n int) {
		for range n {
			clock.Advance(time.Second)
			st.Tick(ctx)
		}
	}
	instances := func() []string {
		var ids []string
		for _, i := range mustOK[*sd.ListInstancesOutput](t)(m.ListInstances(ctx, &sd.ListInstancesInput{ServiceId: registry.Id})).Instances {
			ids = append(ids, aws.ToString(i.Id))
		}
		slices.Sort(ids)
		return ids
	}
	tick(4)
	tasks := mustOK[*ecs.ListTasksOutput](t)(c.ListTasks(ctx, &ecs.ListTasksInput{Cluster: cluster, ServiceName: aws.String("web")})).TaskArns
	var want []string
	for _, arn := range tasks {
		want = append(want, arn[strings.LastIndex(arn, "/")+1:])
	}
	slices.Sort(want)
	if len(want) != 2 || !slices.Equal(instances(), want) {
		t.Fatalf("instances %v, tasks %v", instances(), want)
	}
	got := mustOK[*sd.GetInstanceOutput](t)(m.GetInstance(ctx, &sd.GetInstanceInput{ServiceId: registry.Id, InstanceId: aws.String(want[0])})).Instance.Attributes
	if got["AWS_INSTANCE_IPV4"] == "" || got["AWS_INSTANCE_PORT"] == "" || got["ECS_CLUSTER_NAME"] != "demo" || got["ECS_SERVICE_NAME"] != "web" || got["ECS_TASK_DEFINITION_FAMILY"] != "web" {
		t.Errorf("instance attributes = %v", got)
	}

	// A stopped task leaves, and the task that replaces it joins.
	mustOK[*ecs.StopTaskOutput](t)(c.StopTask(ctx, &ecs.StopTaskInput{Cluster: cluster, Task: aws.String(tasks[0])}))
	tick(4)
	stopped := tasks[0][strings.LastIndex(tasks[0], "/")+1:]
	if now := instances(); len(now) != 2 || slices.Contains(now, stopped) {
		t.Errorf("instances after stopping %s = %v", stopped, now)
	}
	// With no tasks, no instances.
	mustOK[*ecs.UpdateServiceOutput](t)(c.UpdateService(ctx, &ecs.UpdateServiceInput{Cluster: cluster, Service: aws.String("web"), DesiredCount: aws.Int32(0)}))
	tick(6)
	if now := instances(); len(now) != 0 {
		t.Errorf("instances with no tasks = %v", now)
	}
}
