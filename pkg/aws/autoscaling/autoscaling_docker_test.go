package autoscaling_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/aws/aws-sdk-go-v2/aws"
)

func TestAutoScalingDocker(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to boot Auto Scaling instances in Docker")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	docker := &containers.Docker{}
	if err := docker.Available(ctx); err != nil {
		t.Fatal(err)
	}
	e := openTest(t, docker)
	e.ctx = ctx
	e.create(2)
	e.tick(2)
	before := e.ready(2)
	for _, m := range before {
		if !dockerHasInstance(t, ctx, docker, aws.ToString(m.InstanceId)) {
			t.Fatalf("no running container for %s", aws.ToString(m.InstanceId))
		}
	}
	e.desired(1)
	e.tick(2)
	after := e.ready(1)
	for _, m := range before {
		shouldRun := aws.ToString(m.InstanceId) == aws.ToString(after[0].InstanceId)
		if running := dockerHasInstance(t, ctx, docker, aws.ToString(m.InstanceId)); running != shouldRun {
			t.Fatalf("container for %s running = %v, want %v", aws.ToString(m.InstanceId), running, shouldRun)
		}
	}
}

func dockerHasInstance(t *testing.T, ctx context.Context, docker *containers.Docker, id string) bool {
	t.Helper()
	names := must(docker.Running(ctx, nil))(t)
	for _, name := range names {
		if strings.HasPrefix(name, "aws-local-ec2-") && strings.HasSuffix(name, "-"+id) {
			return true
		}
	}
	return false
}
