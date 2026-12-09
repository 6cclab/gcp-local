package lambda_test

import (
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	logssdk "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	sdk "github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
	s3sdk "github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	sqssdk "github.com/aws/aws-sdk-go-v2/service/sqs"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"github.com/6cclab/stackyard/pkg/containers"
)

func TestDockerLambda(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	docker := &containers.Docker{}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	if err := docker.Available(ctx); err != nil {
		t.Skipf("Docker unavailable: %v", err)
	}
	clock := awstest.NewClock()
	st := must[*stack.Stack](t)(stack.Open(&awslocal.Config{StateDir: t.TempDir(), DefaultRegion: "us-east-1"}, stack.Options{Runtime: docker, Now: clock.Now}))
	defer st.Close()
	srv := httptest.NewUnstartedServer(st.Edge)
	srv.Listener.Close()
	// Docker's Linux host gateway needs an address beyond the loopback interface.
	srv.Listener = must[net.Listener](t)(net.Listen("tcp4", "0.0.0.0:0"))
	srv.Start()
	defer srv.Close()
	endpoint := "http://127.0.0.1:" + strings.Split(srv.Listener.Addr().String(), ":")[1]
	st.SetEndpoint(endpoint)
	const account = "123456789012"
	cfg := (&awstest.Stack{URL: endpoint}).ConfigAs(account, "test", "")
	c := sdk.NewFromConfig(cfg)
	create := func(name, file, source, handler string, rt types.Runtime) {
		config := input(name, &types.FunctionCode{ZipFile: archive(t, file, source)})
		config.Handler, config.Runtime, config.Timeout = aws.String(handler), rt, aws.Int32(30)
		config.Role = aws.String("arn:aws:iam::" + account + ":role/lambda")
		must[*sdk.CreateFunctionOutput](t)(c.CreateFunction(ctx, config))
	}
	create("account", "main.py", `import boto3
def handler(event, context):
    print("checking local STS", flush=True)
    return boto3.client("sts").get_caller_identity()["Account"]
`, "main.handler", types.RuntimePython313)
	out := must[*sdk.InvokeOutput](t)(c.Invoke(ctx, &sdk.InvokeInput{FunctionName: aws.String("account"), LogType: types.LogTypeTail}))
	tail := must[[]byte](t)(base64.StdEncoding.DecodeString(aws.ToString(out.LogResult)))
	if string(out.Payload) != `"`+account+`"` || aws.ToString(out.ExecutedVersion) != "$LATEST" || !strings.Contains(string(tail), "checking local STS") {
		t.Fatalf("account invocation payload = %s, version = %s, tail = %s", out.Payload, aws.ToString(out.ExecutedVersion), tail)
	}
	lc := logssdk.NewFromConfig(cfg)
	events := must[*logssdk.FilterLogEventsOutput](t)(lc.FilterLogEvents(ctx, &logssdk.FilterLogEventsInput{LogGroupName: aws.String("/aws/lambda/account")}))
	var lines strings.Builder
	for _, e := range events.Events {
		lines.WriteString(aws.ToString(e.Message) + "\n")
	}
	for _, line := range []string{"checking local STS", "START RequestId:", "END RequestId:", "REPORT RequestId:"} {
		if !strings.Contains(lines.String(), line) {
			t.Errorf("logs missing %q: %s", line, lines.String())
		}
	}
	create("echo", "main.mjs", "export const handler = async (event) => event;", "main.handler", types.RuntimeNodejs22x)
	echo := must[*sdk.InvokeOutput](t)(c.Invoke(ctx, &sdk.InvokeInput{FunctionName: aws.String("echo"), Payload: []byte(`{"hello":"node"}`)}))
	if string(echo.Payload) != `{"hello":"node"}` {
		t.Fatalf("echo = %s", echo.Payload)
	}
	create("fail", "main.py", "def handler(event, context):\n    raise ValueError('intentional failure')\n", "main.handler", types.RuntimePython313)
	failure := must[*sdk.InvokeOutput](t)(c.Invoke(ctx, &sdk.InvokeInput{FunctionName: aws.String("fail")}))
	if failure.StatusCode != 200 || aws.ToString(failure.FunctionError) != "Unhandled" || !strings.Contains(string(failure.Payload), "intentional failure") {
		t.Fatalf("error invocation = %+v, payload %s", failure, failure.Payload)
	}

	s3c := s3sdk.NewFromConfig(cfg, func(o *s3sdk.Options) { o.UsePathStyle = true })
	qc := sqssdk.NewFromConfig(cfg)
	for _, bucket := range []string{"lambda-input", "lambda-output"} {
		must[*s3sdk.CreateBucketOutput](t)(s3c.CreateBucket(ctx, &s3sdk.CreateBucketInput{Bucket: aws.String(bucket)}))
	}
	queue := must[*sqssdk.CreateQueueOutput](t)(qc.CreateQueue(ctx, &sqssdk.CreateQueueInput{QueueName: aws.String("uploads")}))
	if queue.QueueUrl == nil {
		t.Fatal("no queue URL")
	}
	arn := "arn:aws:sqs:us-east-1:" + account + ":uploads"
	must[*s3sdk.PutBucketNotificationConfigurationOutput](t)(s3c.PutBucketNotificationConfiguration(ctx, &s3sdk.PutBucketNotificationConfigurationInput{
		Bucket: aws.String("lambda-input"), NotificationConfiguration: &s3types.NotificationConfiguration{
			QueueConfigurations: []s3types.QueueConfiguration{{QueueArn: aws.String(arn), Events: []s3types.Event{s3types.Event("s3:ObjectCreated:*")}}},
		},
	}))
	create("copy", "main.py", `import boto3, json
from botocore.config import Config
def handler(event, context):
    s3 = boto3.client("s3", config=Config(s3={"addressing_style": "path"}))
    for record in event["Records"]:
        # S3 sends an s3:TestEvent, with no Records, when notifications are set up.
        for upload in json.loads(record["body"]).get("Records", []):
            s3.put_object(Bucket="lambda-output", Key=upload["s3"]["object"]["key"], Body=b"delivered")
`, "main.handler", types.RuntimePython313)
	must[*sdk.CreateEventSourceMappingOutput](t)(c.CreateEventSourceMapping(ctx, &sdk.CreateEventSourceMappingInput{FunctionName: aws.String("copy"), EventSourceArn: aws.String(arn)}))
	must[*s3sdk.PutObjectOutput](t)(s3c.PutObject(ctx, &s3sdk.PutObjectInput{Bucket: aws.String("lambda-input"), Key: aws.String("hello"), Body: strings.NewReader("upload")}))
	clock.Advance(time.Second)
	st.Tick(ctx)
	result := must[*s3sdk.GetObjectOutput](t)(s3c.GetObject(ctx, &s3sdk.GetObjectInput{Bucket: aws.String("lambda-output"), Key: aws.String("hello")}))
	defer result.Body.Close()
	if value := must[[]byte](t)(io.ReadAll(result.Body)); string(value) != "delivered" {
		t.Fatalf("object = %q", value)
	}
}
