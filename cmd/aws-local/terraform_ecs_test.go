package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	logs "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
)

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "ecs", resources: 5, check: checkECS,
		imports: []importCheck{
			{"aws_ecs_cluster.demo", "ecs-demo", []string{"ecs-demo"}},
			{"aws_ecs_task_definition.demo", "output:task_definition_arn", []string{"ecs-demo", "awslogs"}},
			{"aws_ecs_service.demo", "ecs-demo/ecs-demo", []string{"FARGATE", "ecs-demo"}},
		},
	})
}

func checkECS(t *testing.T, inst *instance, _ func(...string) string) {
	t.Helper()
	if os.Getenv("GCP_LOCAL_DOCKER_TESTS") != "1" {
		return
	}
	cfg := aws.Config{
		Region: "eu-west-1", BaseEndpoint: aws.String(inst.url),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cluster, name := aws.String("ecs-demo"), aws.String("ecs-demo")
	client, log := ecs.NewFromConfig(cfg), logs.NewFromConfig(cfg)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		err := checkECSTasks(ctx, client, log, cluster, name)
		if err == nil {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(err)
		case <-tick.C:
		}
	}
}

func checkECSTasks(ctx context.Context, client *ecs.Client, log *logs.Client, cluster, name *string) error {
	tasks, err := client.ListTasks(ctx, &ecs.ListTasksInput{Cluster: cluster, ServiceName: name})
	if err != nil {
		return err
	}
	if len(tasks.TaskArns) != 2 {
		return fmt.Errorf("expected two ECS tasks, got %v", tasks.TaskArns)
	}
	status, err := client.DescribeTasks(ctx, &ecs.DescribeTasksInput{Cluster: cluster, Tasks: tasks.TaskArns})
	if err != nil {
		return err
	}
	if len(status.Tasks) != 2 {
		return fmt.Errorf("expected two described tasks, got %v", status.Failures)
	}
	for _, task := range status.Tasks {
		if aws.ToString(task.LastStatus) != "RUNNING" {
			return fmt.Errorf("task %s is %s", aws.ToString(task.TaskArn), aws.ToString(task.LastStatus))
		}
	}
	for _, arn := range tasks.TaskArns {
		taskID := arn[strings.LastIndex(arn, "/")+1:]
		events, err := log.GetLogEvents(ctx, &logs.GetLogEventsInput{
			LogGroupName: aws.String("/ecs/ecs-demo"), LogStreamName: aws.String("demo/client/" + taskID), StartFromHead: aws.Bool(true),
		})
		if err != nil {
			return err
		}
		for _, event := range events.Events {
			if aws.ToString(event.Message) == "ecs-demo-ready" {
				return nil
			}
		}
	}
	return fmt.Errorf("no ecs-demo-ready log line from tasks %v", tasks.TaskArns)
}
