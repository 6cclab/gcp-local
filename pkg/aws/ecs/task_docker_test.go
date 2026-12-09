package ecs_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/local"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	logs "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	sdk "github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/aws/aws-sdk-go-v2/service/ecs/types"
	iam "github.com/aws/aws-sdk-go-v2/service/iam"
	secrets "github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

func TestDockerTaskNamespaceCredentialsAndLogs(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to run Docker tests")
	}
	ctx := t.Context()
	runtime := &containers.Docker{}
	if err := runtime.Pull(ctx, "alpine:latest", &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	clock := awstest.NewClock()
	dir := t.TempDir()
	st := require[*stack.Stack](t)(stack.Open(&awslocal.Config{StateDir: dir, DefaultRegion: "us-east-1", IAMEnforcement: "enforce"}, stack.Options{Now: clock.Now, Runtime: runtime}))
	server := httptest.NewServer(st.Edge)
	t.Cleanup(func() {
		server.Close()
		st.Close()
		cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := runtime.StopAll(cleanup, map[string]string{containers.LabelState: local.StateKey(dir), containers.LabelKind: "ecs"}); err != nil {
			t.Error(err)
		}
		if err := runtime.RemoveNetworks(cleanup, local.StateKey(dir)); err != nil {
			t.Error(err)
		}
	})
	st.SetEndpoint(server.URL)
	cfg := aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(server.URL), Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")}
	c := sdk.NewFromConfig(cfg)
	log := logs.NewFromConfig(cfg)
	const name = "docker-test"
	group := aws.String("/ecs/" + name)
	require[*logs.CreateLogGroupOutput](t)(log.CreateLogGroup(ctx, &logs.CreateLogGroupInput{LogGroupName: group}))
	iamClient := iam.NewFromConfig(cfg)
	trust := aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ecs-tasks.amazonaws.com"},"Action":"sts:AssumeRole"}]}`)
	taskRole := require[*iam.CreateRoleOutput](t)(iamClient.CreateRole(ctx, &iam.CreateRoleInput{RoleName: aws.String("task"), AssumeRolePolicyDocument: trust}))
	execRole := require[*iam.CreateRoleOutput](t)(iamClient.CreateRole(ctx, &iam.CreateRoleInput{RoleName: aws.String("execution"), AssumeRolePolicyDocument: trust}))
	require[*iam.PutRolePolicyOutput](t)(iamClient.PutRolePolicy(ctx, &iam.PutRolePolicyInput{
		RoleName: execRole.Role.RoleName, PolicyName: aws.String("task-start"),
		PolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Resource":"*","Action":["ecr:GetAuthorizationToken","ecr:BatchGetImage","ecr:GetDownloadUrlForLayer","ecr:BatchCheckLayerAvailability","logs:CreateLogStream","logs:PutLogEvents","ssm:GetParameter","secretsmanager:GetSecretValue"]}]}`),
	}))
	ecrClient := ecr.NewFromConfig(cfg)
	repo := require[*ecr.CreateRepositoryOutput](t)(ecrClient.CreateRepository(ctx, &ecr.CreateRepositoryInput{
		RepositoryName: aws.String("docker-test-client"),
	})).Repository
	registryImage := aws.ToString(repo.RepositoryUri) + ":v1"
	dockerCommand(t, "tag", "alpine:latest", registryImage)
	t.Cleanup(func() {
		if err := runtime.RemoveImage(context.Background(), registryImage); err != nil {
			t.Error(err)
		}
	})
	dockerCommand(t, "push", registryImage)
	dockerCommand(t, "image", "rm", registryImage)
	taskImage := aws.ToString(repo.RegistryId) + ".dkr.ecr.us-east-1.amazonaws.com/docker-test-client:v1"
	sc := secrets.NewFromConfig(cfg)
	secret := require[*secrets.CreateSecretOutput](t)(sc.CreateSecret(ctx, &secrets.CreateSecretInput{Name: aws.String("test-secret"), SecretString: aws.String(`{"password":"expected"}`)}))
	parameter := aws.String("test-parameter")
	parameterARN := aws.String("arn:aws:ssm:us-east-1:000000000000:parameter/test-parameter")
	require[*ssm.PutParameterOutput](t)(ssm.NewFromConfig(cfg).PutParameter(ctx, &ssm.PutParameterInput{Name: parameter, Value: aws.String("parameter-value"), Type: ssmtypes.ParameterTypeString}))
	cluster := require[*sdk.CreateClusterOutput](t)(c.CreateCluster(ctx, &sdk.CreateClusterInput{ClusterName: aws.String(name)})).Cluster.ClusterArn
	def := require[*sdk.RegisterTaskDefinitionOutput](t)(c.RegisterTaskDefinition(ctx, &sdk.RegisterTaskDefinitionInput{
		Family: aws.String(name), NetworkMode: types.NetworkModeAwsvpc, RequiresCompatibilities: []types.Compatibility{types.CompatibilityFargate},
		Cpu: aws.String("256"), Memory: aws.String("512"), TaskRoleArn: taskRole.Role.Arn, ExecutionRoleArn: execRole.Role.Arn,
		Volumes: []types.Volume{{Name: aws.String("shared")}},
		ContainerDefinitions: []types.ContainerDefinition{
			{
				Name: aws.String("server"), Image: aws.String("python:3.13-slim"), EntryPoint: []string{"/bin/sh", "-c"},
				Command:      []string{"echo shared-namespace > /shared/index.html; exec python -m http.server 8080 --directory /shared"},
				PortMappings: []types.PortMapping{{ContainerPort: aws.Int32(8080)}},
				MountPoints:  []types.MountPoint{{SourceVolume: aws.String("shared"), ContainerPath: aws.String("/shared")}},
				HealthCheck: &types.HealthCheck{Command: []string{"CMD-SHELL", "python -c \"import urllib.request; urllib.request.urlopen('http://127.0.0.1:8080/')\""},
					Interval: aws.Int32(1), Timeout: aws.Int32(1), Retries: aws.Int32(3)},
			},
			{
				Name: aws.String("client"), Image: aws.String(taskImage), EntryPoint: []string{"/bin/sh", "-ec"}, Essential: aws.Bool(false),
				Command: []string{`test "$PASSWORD" = expected
test "$PARAMETER" = parameter-value
test "$(cat /shared/index.html)" = shared-namespace
echo "peer=$(wget -qO- http://127.0.0.1:8080/)"
case "$AWS_CONTAINER_CREDENTIALS_FULL_URI" in http://127.0.0.1:*) ;; *) exit 2;; esac
credentials=$(wget -qO- "$AWS_CONTAINER_CREDENTIALS_FULL_URI")
case "$credentials" in *'"AccessKeyId":"ASIA'*'"Token":'*) echo role-credentials-received;; *) exit 1;; esac`},
				DependsOn:        []types.ContainerDependency{{ContainerName: aws.String("server"), Condition: types.ContainerConditionHealthy}},
				Secrets:          []types.Secret{{Name: aws.String("PASSWORD"), ValueFrom: aws.String(*secret.ARN + ":password::")}, {Name: aws.String("PARAMETER"), ValueFrom: parameterARN}},
				MountPoints:      []types.MountPoint{{SourceVolume: aws.String("shared"), ContainerPath: aws.String("/shared"), ReadOnly: aws.Bool(true)}},
				LogConfiguration: &types.LogConfiguration{LogDriver: types.LogDriverAwslogs, Options: map[string]string{"awslogs-group": *group, "awslogs-stream-prefix": "test"}},
			},
		},
	})).TaskDefinition.TaskDefinitionArn
	run := require[*sdk.RunTaskOutput](t)(c.RunTask(ctx, &sdk.RunTaskInput{Cluster: cluster, TaskDefinition: def, LaunchType: types.LaunchTypeFargate}))
	task := run.Tasks[0].TaskArn
	describe := func() types.Task {
		return require[*sdk.DescribeTasksOutput](t)(c.DescribeTasks(ctx, &sdk.DescribeTasksInput{Cluster: cluster, Tasks: []string{*task}})).Tasks[0]
	}
	tick := func() {
		clock.Advance(time.Second)
		st.Tick(ctx)
	}
	var state types.Task
	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		tick()
		state = describe()
		if aws.ToString(state.DesiredStatus) == "STOPPED" {
			t.Fatalf("task stopped with %s: %s", state.StopCode, aws.ToString(state.StoppedReason))
		}
		if state.Containers[1].ExitCode != nil {
			break
		}
	}
	if aws.ToString(state.LastStatus) != "RUNNING" || state.Containers[1].ExitCode == nil || *state.Containers[1].ExitCode != 0 {
		t.Fatalf("expected an essential server and a successful exited client: %+v", state)
	}
	bindings := state.Containers[0].NetworkBindings
	if len(bindings) != 1 || aws.ToString(bindings[0].BindIP) != "127.0.0.1" || aws.ToInt32(bindings[0].HostPort) <= 0 {
		t.Fatalf("network bindings: %+v", bindings)
	}
	response := require[*http.Response](t)(http.Get(fmt.Sprintf("http://127.0.0.1:%d/", *bindings[0].HostPort)))
	defer response.Body.Close()
	if body := require[[]byte](t)(io.ReadAll(response.Body)); strings.TrimSpace(string(body)) != "shared-namespace" {
		t.Fatalf("published port: %q", body)
	}
	parts := strings.Split(*task, "/")
	stream := "test/client/" + parts[len(parts)-1]
	events := require[*logs.GetLogEventsOutput](t)(log.GetLogEvents(ctx, &logs.GetLogEventsInput{LogGroupName: group, LogStreamName: &stream}))
	var messages []string
	for _, event := range events.Events {
		messages = append(messages, aws.ToString(event.Message))
	}
	if got := strings.Join(messages, "\n"); got != "peer=shared-namespace\nrole-credentials-received" {
		t.Fatalf("logs: %q", got)
	}
	require[*sdk.StopTaskOutput](t)(c.StopTask(ctx, &sdk.StopTaskInput{Cluster: cluster, Task: task}))
	for range 3 {
		tick()
	}
	checkTaskWaiter(t, c, cluster, task, false)

	failedDef := require[*sdk.RegisterTaskDefinitionOutput](t)(c.RegisterTaskDefinition(ctx, &sdk.RegisterTaskDefinitionInput{
		Family: aws.String("one-shot"),
		ContainerDefinitions: []types.ContainerDefinition{
			{Name: aws.String("job"), Image: aws.String("alpine:latest"), Command: []string{"sh", "-c", "exit 42"}},
		},
	})).TaskDefinition.TaskDefinitionArn
	failed := require[*sdk.RunTaskOutput](t)(c.RunTask(ctx, &sdk.RunTaskInput{
		Cluster: cluster, TaskDefinition: failedDef, LaunchType: types.LaunchTypeEc2,
	})).Tasks[0].TaskArn
	for range 12 {
		tick()
		out := require[*sdk.DescribeTasksOutput](t)(c.DescribeTasks(ctx, &sdk.DescribeTasksInput{Cluster: cluster, Tasks: []string{*failed}}))
		state = out.Tasks[0]
		if aws.ToString(state.LastStatus) == "STOPPED" {
			break
		}
	}
	if aws.ToString(state.LastStatus) != "STOPPED" || state.StopCode != types.TaskStopCodeEssentialContainerExited ||
		aws.ToInt32(state.Containers[0].ExitCode) != 42 {
		t.Fatalf("essential container exit: status=%s stopCode=%s exitCode=%v", aws.ToString(state.LastStatus), state.StopCode, state.Containers[0].ExitCode)
	}
}

func dockerCommand(t *testing.T, args ...string) {
	t.Helper()
	if output, err := exec.CommandContext(t.Context(), "docker", args...).CombinedOutput(); err != nil {
		t.Fatalf("docker %s: %v\n%s", args[0], err, output)
	}
}
