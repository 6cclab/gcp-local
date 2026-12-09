package ec2_test

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/6cclab/stackyard/pkg/containers"
)

func TestEC2BootDocker(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to boot EC2 instances in Docker")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	docker := &containers.Docker{}
	if err := docker.Available(ctx); err != nil {
		t.Fatal(err)
	}
	e := openClient(t, docker)
	e.profile("docker-guest")
	script := checked(os.ReadFile(filepath.Join("..", "..", "..", "examples", "aws", "terraform", "ec2", "user-data.sh")))(t)
	out := e.launch(string(script), "docker-guest")
	id := aws.ToString(out.Instances[0].InstanceId)
	e.advance(time.Second)
	e.state(id, types.InstanceStateNameRunning)
	t.Cleanup(func() {
		checked(e.client.TerminateInstances(context.Background(), &ec2.TerminateInstancesInput{InstanceIds: []string{id}}))(t)
		e.clock.Advance(time.Second)
		e.stack.Tick(context.Background())
	})
	for {
		out := checked(e.client.GetConsoleOutput(ctx, &ec2.GetConsoleOutputInput{InstanceId: &id}))(t)
		data := checked(base64.StdEncoding.DecodeString(aws.ToString(out.Output)))(t)
		if strings.Contains(string(data), "EC2 user data ran") && strings.Contains(string(data), "EC2 received role credentials for docker-guest") {
			t.Log(string(data))
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("guest console:\n%s", data)
		case <-time.After(100 * time.Millisecond):
		}
	}
}
