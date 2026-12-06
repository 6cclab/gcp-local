package stack_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	acm "github.com/aws/aws-sdk-go-v2/service/acm"
	ecs "github.com/aws/aws-sdk-go-v2/service/ecs"
	elb "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"

	"gcp-local/pkg/aws/awstest"
	"gcp-local/pkg/aws/elbv2"
	"gcp-local/pkg/aws/stack"
	"gcp-local/pkg/containers"
	"gcp-local/pkg/local"
)

func TestDockerELBHTTPSWithECSTasks(t *testing.T) {
	if os.Getenv("GCP_LOCAL_DOCKER_TESTS") != "1" {
		t.Skip("set GCP_LOCAL_DOCKER_TESTS=1 to run Docker tests")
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
	makeECSService(t, ecs.NewFromConfig(cfg), group, true)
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
