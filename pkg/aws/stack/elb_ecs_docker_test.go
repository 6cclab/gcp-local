package stack_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	acm "github.com/aws/aws-sdk-go-v2/service/acm"
	ecs "github.com/aws/aws-sdk-go-v2/service/ecs"
	elb "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"

	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/elbv2"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/local"
)

func TestDockerELBHTTPSWithECSTasks(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to run Docker tests")
	}
	ctx := t.Context()
	docker := &containers.Docker{}
	if err := docker.Pull(ctx, "node:22-alpine", &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	clock := awstest.NewClock()
	st, edge := openELBStack(t, clock, docker, "")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		key := local.StateKey(edge.StateDir)
		if err := docker.StopAll(ctx, map[string]string{containers.LabelState: key, containers.LabelKind: "ecs"}); err != nil {
			t.Error(err)
		}
		if err := docker.RemoveNetworks(ctx, key); err != nil {
			t.Error(err)
		}
	})
	cfg := edge.Config()
	ac := acm.NewFromConfig(cfg)
	c := elb.NewFromConfig(cfg)
	group := makeTargetGroup(t, c, "ecs-docker", "ip", 8080)
	const domain = "ecs.example.test"
	cert := requestELBCert(t, ac, domain)
	makeTargetListener(t, c, "ecs-docker", group, cert)
	ec := ecs.NewFromConfig(cfg)
	makeECSService(t, ec, group, true)
	waitForTaskServers(t, st, clock, ec, 2)
	for range 12 {
		clock.Advance(time.Second)
		st.Tick(ctx)
	}
	health := targetHealth(t, c, group)
	if len(health) != 2 || health[0].TargetHealth.State != "healthy" || health[1].TargetHealth.State != "healthy" {
		t.Fatalf("expected two healthy tasks: %s", describeStates(health))
	}
	endpoint := stack.Get[*elbv2.Service](st, elbv2.Name).Endpoints()[0].URL
	client := &http.Client{Transport: trustedELBTransport(t, ac, cert, domain, clock), Timeout: 5 * time.Second}
	tasks := map[string]bool{}
	for range 2 {
		res := mustOK[*http.Response](t)(client.Get(endpoint))
		body := mustOK[[]byte](t)(io.ReadAll(res.Body))
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("task returned %d: %s", res.StatusCode, body)
		}
		tasks[strings.TrimSpace(string(body))] = true
	}
	if len(tasks) != 2 {
		t.Fatalf("expected responses from two tasks, got %v", tasks)
	}
}

// waitForTaskServers waits until the service's tasks answer on their published
// ports. The containers start on the wall clock while health checks run on the
// stepped one, so stepping before both servers listen fails their checks. The
// clock moves only until the tasks are RUNNING, which is when their targets
// register; after that the stack ticks with the clock held.
func waitForTaskServers(t *testing.T, st *stack.Stack, clock *awstest.Clock, c *ecs.Client, want int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute) // backstop
	defer cancel()
	poll := time.NewTicker(250 * time.Millisecond)
	defer poll.Stop()
	for {
		running, serving := taskServers(ctx, c)
		if serving >= want {
			return
		}
		if running < want {
			clock.Advance(time.Second)
		}
		st.Tick(ctx)
		select {
		case <-ctx.Done():
			t.Fatalf("%d ECS tasks did not start serving: %d running, %d serving", want, running, serving)
		case <-poll.C:
		}
	}
}

// taskServers counts the service's RUNNING tasks and those answering on their
// published ports.
func taskServers(ctx context.Context, c *ecs.Client) (running, serving int) {
	cluster := aws.String("elb-tasks")
	list, err := c.ListTasks(ctx, &ecs.ListTasksInput{Cluster: cluster})
	if err != nil || len(list.TaskArns) == 0 {
		return 0, 0
	}
	tasks, err := c.DescribeTasks(ctx, &ecs.DescribeTasksInput{Cluster: cluster, Tasks: list.TaskArns})
	if err != nil {
		return 0, 0
	}
	client := &http.Client{Timeout: 2 * time.Second}
	for _, task := range tasks.Tasks {
		if aws.ToString(task.LastStatus) != "RUNNING" {
			continue
		}
		running++
		for _, container := range task.Containers {
			for _, binding := range container.NetworkBindings {
				res, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/", aws.ToInt32(binding.HostPort)))
				if err != nil {
					continue
				}
				res.Body.Close()
				if res.StatusCode == http.StatusOK {
					serving++
				}
			}
		}
	}
	return running, serving
}
