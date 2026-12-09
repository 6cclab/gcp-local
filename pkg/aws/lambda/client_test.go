package lambda_test

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	kin "github.com/aws/aws-sdk-go-v2/service/kinesis"
	sdk "github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
	s3sdk "github.com/aws/aws-sdk-go-v2/service/s3"
	sqssdk "github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/smithy-go"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/kinesis"
	"github.com/6cclab/stackyard/pkg/aws/lambda"
	"github.com/6cclab/stackyard/pkg/aws/s3"
	"github.com/6cclab/stackyard/pkg/aws/sqs"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

const role = "arn:aws:iam::000000000000:role/function"

func must[T any](t *testing.T) func(T, error) T {
	t.Helper()
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func checkError(t *testing.T, err error, code string) {
	t.Helper()
	var api smithy.APIError
	if !errors.As(err, &api) || api.ErrorCode() != code {
		t.Fatalf("error = %v, want %s", err, code)
	}
}

func archive(t *testing.T, file, source string) []byte {
	t.Helper()
	var data bytes.Buffer
	w := zip.NewWriter(&data)
	if _, err := io.WriteString(must[io.Writer](t)(w.Create(file)), source); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func input(name string, code *types.FunctionCode) *sdk.CreateFunctionInput {
	return &sdk.CreateFunctionInput{FunctionName: aws.String(name), Role: aws.String(role), Code: code, Runtime: types.RuntimePython313, Handler: aws.String("main.handler")}
}

func setup(t *testing.T, opts lambda.Options) (*awstest.Stack, *lambda.Service, *sdk.Client) {
	t.Helper()
	edge := awstest.New(t)
	if opts.Endpoint == nil {
		opts.Endpoint = func() string { return edge.URL }
	}
	svc := must[*lambda.Service](t)(lambda.Open(edge.StateDir, opts))
	t.Cleanup(func() {
		if err := svc.Close(); err != nil {
			t.Error(err)
		}
	})
	edge.Edge.Handle("lambda", svc.Handler())
	svc.RegisterHTTP(edge.Edge)
	return edge, svc, sdk.NewFromConfig(edge.Config())
}

func controlPlaneEdge(t *testing.T) (*awstest.Stack, aws.Config) {
	t.Helper()
	edge := awstest.New(t)
	return edge, edge.Config()
}

func TestClientFunctions(t *testing.T) {
	ctx := t.Context()
	fake := containerstest.New()
	edge, cfg := controlPlaneEdge(t)
	objects := must[*s3.Service](t)(s3.Open(edge.StateDir, awslocal.NewTargets(), nil))
	t.Cleanup(func() { objects.Close() })
	edge.Edge.Handle("s3", objects.Handler())
	svc := must[*lambda.Service](t)(lambda.Open(edge.StateDir, lambda.Options{Runtime: fake, Objects: objects}))
	t.Cleanup(func() { svc.Close() })
	edge.Edge.Handle("lambda", svc.Handler())
	c := sdk.NewFromConfig(cfg)
	objectClient := s3sdk.NewFromConfig(cfg, func(o *s3sdk.Options) { o.UsePathStyle = true })
	code := archive(t, "main.py", "def handler(event, context): return event")
	zipHash := func(z []byte) string {
		sum := sha256.Sum256(z)
		return base64.StdEncoding.EncodeToString(sum[:])
	}
	created := must[*sdk.CreateFunctionOutput](t)(c.CreateFunction(ctx, input("alpha", &types.FunctionCode{ZipFile: code})))
	if aws.ToString(created.CodeSha256) != zipHash(code) || created.CodeSize != int64(len(code)) || created.State != types.StateActive {
		t.Fatalf("create = %+v", created)
	}
	must[*s3sdk.CreateBucketOutput](t)(objectClient.CreateBucket(ctx, &s3sdk.CreateBucketInput{Bucket: aws.String("lambda-code")}))
	must[*s3sdk.PutObjectOutput](t)(objectClient.PutObject(ctx, &s3sdk.PutObjectInput{Bucket: aws.String("lambda-code"), Key: aws.String("archive.zip"), Body: bytes.NewReader(code)}))
	second := must[*sdk.CreateFunctionOutput](t)(c.CreateFunction(ctx, input("beta", &types.FunctionCode{S3Bucket: aws.String("lambda-code"), S3Key: aws.String("archive.zip")})))
	if aws.ToString(second.CodeSha256) != zipHash(code) {
		t.Fatalf("S3 hash = %v", second.CodeSha256)
	}
	first := must[*sdk.ListFunctionsOutput](t)(c.ListFunctions(ctx, &sdk.ListFunctionsInput{MaxItems: aws.Int32(1)}))
	next := must[*sdk.ListFunctionsOutput](t)(c.ListFunctions(ctx, &sdk.ListFunctionsInput{Marker: first.NextMarker}))
	if len(first.Functions) != 1 || first.NextMarker == nil || len(next.Functions) != 1 || aws.ToString(next.Functions[0].FunctionName) != "beta" {
		t.Fatalf("pages: %+v, %+v", first, next)
	}
	update := archive(t, "main.py", "def handler(event, context): return 2")
	updated := must[*sdk.UpdateFunctionCodeOutput](t)(c.UpdateFunctionCode(ctx, &sdk.UpdateFunctionCodeInput{FunctionName: created.FunctionArn, ZipFile: update}))
	if aws.ToString(updated.CodeSha256) != zipHash(update) {
		t.Fatalf("updated hash = %v", updated.CodeSha256)
	}
	configured := must[*sdk.UpdateFunctionConfigurationOutput](t)(c.UpdateFunctionConfiguration(ctx, &sdk.UpdateFunctionConfigurationInput{
		FunctionName: aws.String("alpha"), Timeout: aws.Int32(12), Environment: &types.Environment{Variables: map[string]string{"STAGE": "local"}},
	}))
	if aws.ToInt32(configured.Timeout) != 12 || configured.LastUpdateStatus != types.LastUpdateStatusSuccessful {
		t.Fatalf("update = %+v", configured)
	}
	version := must[*sdk.PublishVersionOutput](t)(c.PublishVersion(ctx, &sdk.PublishVersionInput{FunctionName: aws.String("alpha")}))
	// The AWS provider sends an empty routing config; AWS answers with none.
	alias := must[*sdk.CreateAliasOutput](t)(c.CreateAlias(ctx, &sdk.CreateAliasInput{FunctionName: aws.String("alpha"), FunctionVersion: version.Version, Name: aws.String("live"),
		RoutingConfig: &types.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{}}}))
	if alias.RoutingConfig != nil {
		t.Errorf("alias with no weighted versions has routing config %+v", alias.RoutingConfig)
	}
	for _, name := range []string{"alpha:live", "000000000000:function:alpha:live", aws.ToString(alias.AliasArn)} {
		out := must[*sdk.GetFunctionOutput](t)(c.GetFunction(ctx, &sdk.GetFunctionInput{FunctionName: aws.String(name)}))
		if aws.ToString(out.Configuration.Version) != "1" || out.Configuration.Environment.Variables["STAGE"] != "local" {
			t.Fatalf("get %s = %+v", name, out)
		}
	}
	versions := must[*sdk.ListVersionsByFunctionOutput](t)(c.ListVersionsByFunction(ctx, &sdk.ListVersionsByFunctionInput{FunctionName: aws.String("alpha")}))
	if len(versions.Versions) != 2 {
		t.Fatalf("versions = %+v", versions)
	}
	must[*sdk.UpdateAliasOutput](t)(c.UpdateAlias(ctx, &sdk.UpdateAliasInput{FunctionName: aws.String("alpha"), Name: aws.String("live"), Description: aws.String("Production")}))
	list := must[*sdk.ListAliasesOutput](t)(c.ListAliases(ctx, &sdk.ListAliasesInput{FunctionName: aws.String("alpha")}))
	if len(list.Aliases) != 1 || aws.ToString(list.Aliases[0].Description) != "Production" {
		t.Fatalf("aliases = %+v", list)
	}
	_, err := c.DeleteFunction(ctx, &sdk.DeleteFunctionInput{FunctionName: aws.String("alpha"), Qualifier: version.Version})
	checkError(t, err, "ResourceConflictException")
	must[*sdk.DeleteAliasOutput](t)(c.DeleteAlias(ctx, &sdk.DeleteAliasInput{FunctionName: aws.String("alpha"), Name: aws.String("live")}))
	must[*sdk.DeleteFunctionOutput](t)(c.DeleteFunction(ctx, &sdk.DeleteFunctionInput{FunctionName: aws.String("alpha"), Qualifier: version.Version}))
	must[*sdk.GetFunctionConfigurationOutput](t)(c.GetFunctionConfiguration(ctx, &sdk.GetFunctionConfigurationInput{FunctionName: aws.String("alpha")}))
	signing := must[*sdk.GetFunctionCodeSigningConfigOutput](t)(c.GetFunctionCodeSigningConfig(ctx, &sdk.GetFunctionCodeSigningConfigInput{FunctionName: created.FunctionArn}))
	if signing.CodeSigningConfigArn != nil {
		t.Fatalf("unsigned function returned a code signing config: %+v", signing)
	}
	dry := must[*sdk.InvokeOutput](t)(c.Invoke(ctx, &sdk.InvokeInput{FunctionName: created.FunctionArn, InvocationType: types.InvocationTypeDryRun}))
	if dry.StatusCode != 204 {
		t.Fatalf("DryRun = %d", dry.StatusCode)
	}
	if len(fake.Started) != 0 || len(fake.Pulls) != 0 {
		t.Fatalf("control plane started or pulled an image")
	}
}

func TestClientSettings(t *testing.T) {
	ctx := t.Context()
	edge, cfg := controlPlaneEdge(t)
	svc := must[*lambda.Service](t)(lambda.Open(edge.StateDir, lambda.Options{Runtime: containerstest.New()}))
	t.Cleanup(func() { svc.Close() })
	edge.Edge.Handle("lambda", svc.Handler())
	c := sdk.NewFromConfig(cfg)
	name := aws.String("worker")
	created := must[*sdk.CreateFunctionOutput](t)(c.CreateFunction(ctx, input(*name, &types.FunctionCode{ZipFile: archive(t, "main.py", "pass")})))
	permission := &sdk.AddPermissionInput{FunctionName: name, StatementId: aws.String("s3"), Action: aws.String("lambda:InvokeFunction"), Principal: aws.String("s3.amazonaws.com"), SourceArn: aws.String("arn:aws:s3:::input")}
	must[*sdk.AddPermissionOutput](t)(c.AddPermission(ctx, permission))
	_, err := c.AddPermission(ctx, permission)
	checkError(t, err, "ResourceConflictException")
	policy := must[*sdk.GetPolicyOutput](t)(c.GetPolicy(ctx, &sdk.GetPolicyInput{FunctionName: name}))
	if !strings.Contains(aws.ToString(policy.Policy), `"Service":"s3.amazonaws.com"`) {
		t.Fatalf("policy = %s", aws.ToString(policy.Policy))
	}
	must[*sdk.RemovePermissionOutput](t)(c.RemovePermission(ctx, &sdk.RemovePermissionInput{FunctionName: name, StatementId: permission.StatementId, RevisionId: policy.RevisionId}))
	_, err = c.GetPolicy(ctx, &sdk.GetPolicyInput{FunctionName: name})
	checkError(t, err, "ResourceNotFoundException")
	must[*sdk.TagResourceOutput](t)(c.TagResource(ctx, &sdk.TagResourceInput{Resource: created.FunctionArn, Tags: map[string]string{"team": "platform", "stage": "local"}}))
	must[*sdk.UntagResourceOutput](t)(c.UntagResource(ctx, &sdk.UntagResourceInput{Resource: created.FunctionArn, TagKeys: []string{"stage"}}))
	tags := must[*sdk.ListTagsOutput](t)(c.ListTags(ctx, &sdk.ListTagsInput{Resource: created.FunctionArn}))
	if len(tags.Tags) != 1 || tags.Tags["team"] != "platform" {
		t.Fatalf("tags = %v", tags.Tags)
	}
	must[*sdk.PutFunctionConcurrencyOutput](t)(c.PutFunctionConcurrency(ctx, &sdk.PutFunctionConcurrencyInput{FunctionName: name, ReservedConcurrentExecutions: aws.Int32(4)}))
	limits := must[*sdk.GetFunctionConcurrencyOutput](t)(c.GetFunctionConcurrency(ctx, &sdk.GetFunctionConcurrencyInput{FunctionName: name}))
	if aws.ToInt32(limits.ReservedConcurrentExecutions) != 4 {
		t.Fatalf("concurrency = %+v", limits)
	}
	must[*sdk.DeleteFunctionConcurrencyOutput](t)(c.DeleteFunctionConcurrency(ctx, &sdk.DeleteFunctionConcurrencyInput{FunctionName: name}))
	account := must[*sdk.GetAccountSettingsOutput](t)(c.GetAccountSettings(ctx, &sdk.GetAccountSettingsInput{}))
	if account.AccountUsage.FunctionCount != 1 {
		t.Fatalf("account = %+v", account.AccountUsage)
	}
	must[*sdk.PutFunctionEventInvokeConfigOutput](t)(c.PutFunctionEventInvokeConfig(ctx, &sdk.PutFunctionEventInvokeConfigInput{FunctionName: name, MaximumRetryAttempts: aws.Int32(1)}))
	must[*sdk.UpdateFunctionEventInvokeConfigOutput](t)(c.UpdateFunctionEventInvokeConfig(ctx, &sdk.UpdateFunctionEventInvokeConfigInput{FunctionName: name, MaximumEventAgeInSeconds: aws.Int32(600)}))
	event := must[*sdk.GetFunctionEventInvokeConfigOutput](t)(c.GetFunctionEventInvokeConfig(ctx, &sdk.GetFunctionEventInvokeConfigInput{FunctionName: name}))
	if aws.ToInt32(event.MaximumRetryAttempts) != 1 || aws.ToInt32(event.MaximumEventAgeInSeconds) != 600 {
		t.Fatalf("invoke config = %+v", event)
	}
	must[*sdk.DeleteFunctionEventInvokeConfigOutput](t)(c.DeleteFunctionEventInvokeConfig(ctx, &sdk.DeleteFunctionEventInvokeConfigInput{FunctionName: name}))
}

func TestClientInvoke(t *testing.T) {
	ctx := t.Context()
	fake := containerstest.New()
	received := make(chan string, 10)
	fake.Handler = func(c containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data, _ := io.ReadAll(r.Body)
			if r.URL.Path != "/2015-03-31/functions/function/invocations" || r.Method != "POST" {
				http.NotFound(w, r)
				return
			}
			fmt.Fprintln(c.Stdout, strings.Repeat("x", 4096)+" END")
			received <- string(data)
			if string(data) == `"error"` {
				w.Header().Set("X-Amz-Function-Error", "Unhandled")
			}
			w.Write(data)
		})
	}
	_, svc, c := setup(t, lambda.Options{Runtime: fake, Endpoint: func() string { return "http://localhost:4566" }})
	name := aws.String("worker")
	created := must[*sdk.CreateFunctionOutput](t)(c.CreateFunction(ctx, &sdk.CreateFunctionInput{
		FunctionName: name, Role: aws.String(role), PackageType: types.PackageTypeImage, Code: &types.FunctionCode{ImageUri: aws.String("worker:test")},
		ImageConfig: &types.ImageConfig{Command: []string{"main.handler"}},
	}))
	dry := must[*sdk.InvokeOutput](t)(c.Invoke(ctx, &sdk.InvokeInput{FunctionName: name, InvocationType: types.InvocationTypeDryRun}))
	if dry.StatusCode != 204 || len(fake.Started) != 0 {
		t.Fatalf("dry run = %+v, started %d", dry, len(fake.Started))
	}
	out := must[*sdk.InvokeOutput](t)(c.Invoke(ctx, &sdk.InvokeInput{FunctionName: name, Payload: []byte(`{"value":1}`), LogType: types.LogTypeTail}))
	log := must[[]byte](t)(base64.StdEncoding.DecodeString(aws.ToString(out.LogResult)))
	if string(out.Payload) != `{"value":1}` || out.StatusCode != 200 || aws.ToString(out.ExecutedVersion) != "$LATEST" || len(log) != 4096 || !bytes.HasSuffix(log, []byte(" END\n")) {
		t.Fatalf("invoke = %+v, log size %d", out, len(log))
	}
	if got := fake.Started[0]; got.Image != "worker:test" || got.Args[0] != "main.handler" || got.Env["AWS_ENDPOINT_URL"] != "http://host.docker.internal:4566" {
		t.Fatalf("container = %+v", got)
	}
	failure := must[*sdk.InvokeOutput](t)(c.Invoke(ctx, &sdk.InvokeInput{FunctionName: name, Payload: []byte(`"error"`)}))
	if aws.ToString(failure.FunctionError) != "Unhandled" || failure.StatusCode != 200 {
		t.Fatalf("failure = %+v", failure)
	}
	event := must[*sdk.InvokeOutput](t)(c.Invoke(ctx, &sdk.InvokeInput{FunctionName: name, InvocationType: types.InvocationTypeEvent, Payload: []byte(`"async"`)}))
	if event.StatusCode != 202 {
		t.Fatalf("event = %+v", event)
	}
	targets := awslocal.NewTargets()
	targets.Register("lambda", svc)
	if err := targets.Send(ctx, aws.ToString(created.FunctionArn), awslocal.Message{Body: []byte(`"target"`)}); err != nil {
		t.Fatal(err)
	}
	pending := map[string]bool{`{"value":1}`: true, `"error"`: true, `"async"`: true, `"target"`: true}
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for len(pending) > 0 {
		select {
		case msg := <-received:
			delete(pending, msg)
		case <-timer.C:
			t.Fatalf("pending invocations = %v", pending)
		}
	}
}

func TestClientQueueMapping(t *testing.T) {
	ctx := t.Context()
	edge := awstest.New(t)
	clock := awstest.NewClock()
	queues := sqs.Open(edge.StateDir, clock.Now)
	t.Cleanup(func() { queues.Close() })
	edge.Edge.Handle("sqs", queues.Handler(), sqs.TargetPrefix)
	fake := containerstest.New()
	svc := must[*lambda.Service](t)(lambda.Open(edge.StateDir, lambda.Options{Runtime: fake, Now: clock.Now, Queues: queues}))
	t.Cleanup(func() { svc.Close() })
	edge.Edge.Handle("lambda", svc.Handler())
	c := sdk.NewFromConfig(edge.Config())
	q := sqssdk.NewFromConfig(edge.Config())
	created := must[*sqssdk.CreateQueueOutput](t)(q.CreateQueue(ctx, &sqssdk.CreateQueueInput{QueueName: aws.String("worker")}))
	arn := "arn:aws:sqs:" + edge.Config().Region + ":000000000000:worker"
	name := aws.String("worker")
	must[*sdk.CreateFunctionOutput](t)(c.CreateFunction(ctx, input(*name, &types.FunctionCode{ZipFile: archive(t, "main.py", "pass")})))
	mapping := must[*sdk.CreateEventSourceMappingOutput](t)(c.CreateEventSourceMapping(ctx, &sdk.CreateEventSourceMappingInput{
		FunctionName: name, EventSourceArn: aws.String(arn), Enabled: aws.Bool(false),
	}))
	if aws.ToString(mapping.State) != "Disabled" {
		t.Fatalf("mapping = %+v", mapping)
	}
	must[*sqssdk.SendMessageOutput](t)(q.SendMessage(ctx, &sqssdk.SendMessageInput{QueueUrl: created.QueueUrl, MessageBody: aws.String("hello")}))
	svc.Tick(ctx)
	if len(fake.Started) != 0 {
		t.Fatal("disabled mapping was invoked")
	}
	must[*sdk.UpdateEventSourceMappingOutput](t)(c.UpdateEventSourceMapping(ctx, &sdk.UpdateEventSourceMappingInput{UUID: mapping.UUID, Enabled: aws.Bool(true), BatchSize: aws.Int32(3)}))
	get := must[*sdk.GetEventSourceMappingOutput](t)(c.GetEventSourceMapping(ctx, &sdk.GetEventSourceMappingInput{UUID: mapping.UUID}))
	if aws.ToString(get.State) != "Enabled" || aws.ToInt32(get.BatchSize) != 3 {
		t.Fatalf("updated mapping = %+v", get)
	}
	all := must[*sdk.ListEventSourceMappingsOutput](t)(c.ListEventSourceMappings(ctx, &sdk.ListEventSourceMappingsInput{FunctionName: name, EventSourceArn: aws.String(arn)}))
	if len(all.EventSourceMappings) != 1 {
		t.Fatalf("mappings = %+v", all)
	}
	fake.Handler = func(_ containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var event struct {
				Records []struct {
					Body           string
					EventSourceARN string
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&event); err != nil || len(event.Records) != 1 || event.Records[0].Body != "hello" || event.Records[0].EventSourceARN != arn {
				t.Errorf("queue event = %+v: %v", event, err)
			}
			fmt.Fprint(w, `{}`)
		})
	}
	clock.Advance(time.Second)
	svc.Tick(ctx)
	if len(fake.Started) != 1 {
		t.Fatalf("started %d containers", len(fake.Started))
	}
	clock.Advance(time.Minute)
	if messages := must[[]sqs.QueueMessage](t)(queues.ReceiveBatch(ctx, arn, 10, 0)); len(messages) != 0 {
		t.Fatalf("messages not deleted: %+v", messages)
	}
	must[*sdk.DeleteEventSourceMappingOutput](t)(c.DeleteEventSourceMapping(ctx, &sdk.DeleteEventSourceMappingInput{UUID: mapping.UUID}))
	_, err := c.GetEventSourceMapping(ctx, &sdk.GetEventSourceMappingInput{UUID: mapping.UUID})
	checkError(t, err, "ResourceNotFoundException")
}

func TestClientMappingConfiguration(t *testing.T) {
	ctx := t.Context()
	edge, cfg := controlPlaneEdge(t)
	svc := must[*lambda.Service](t)(lambda.Open(edge.StateDir, lambda.Options{Runtime: containerstest.New()}))
	t.Cleanup(func() { svc.Close() })
	edge.Edge.Handle("lambda", svc.Handler())
	c := sdk.NewFromConfig(cfg)
	name := aws.String("worker")
	fn := input(*name, &types.FunctionCode{ZipFile: archive(t, "main.py", "pass")})
	fn.Publish = true
	published := must[*sdk.CreateFunctionOutput](t)(c.CreateFunction(ctx, fn))
	must[*sdk.CreateAliasOutput](t)(c.CreateAlias(ctx, &sdk.CreateAliasInput{
		FunctionName: name, Name: aws.String("live"), FunctionVersion: published.Version,
	}))
	qualified := aws.String("worker:live")
	source := aws.String("arn:aws:dynamodb:" + cfg.Region + ":000000000000:table/orders/stream/2026-12-04T12:00:00.000")
	created := must[*sdk.CreateEventSourceMappingOutput](t)(c.CreateEventSourceMapping(ctx, &sdk.CreateEventSourceMappingInput{
		EventSourceArn: source, FunctionName: qualified, StartingPosition: types.EventSourcePositionTrimHorizon,
		Tags: map[string]string{"team": "orders"},
	}))
	if aws.ToString(created.State) != "Enabled" || aws.ToInt32(created.BatchSize) != 100 || !strings.HasSuffix(aws.ToString(created.FunctionArn), ":worker:live") {
		t.Fatalf("created = %+v", created)
	}
	listed := must[*sdk.ListEventSourceMappingsOutput](t)(c.ListEventSourceMappings(ctx, &sdk.ListEventSourceMappingsInput{
		EventSourceArn: source, FunctionName: qualified,
	}))
	if len(listed.EventSourceMappings) != 1 || aws.ToString(listed.EventSourceMappings[0].UUID) != aws.ToString(created.UUID) {
		t.Fatalf("listed = %+v", listed)
	}
	must[*sdk.UpdateEventSourceMappingOutput](t)(c.UpdateEventSourceMapping(ctx, &sdk.UpdateEventSourceMappingInput{
		UUID: created.UUID, BatchSize: aws.Int32(3), Enabled: aws.Bool(false),
	}))
	updated := must[*sdk.GetEventSourceMappingOutput](t)(c.GetEventSourceMapping(ctx, &sdk.GetEventSourceMappingInput{UUID: created.UUID}))
	if aws.ToString(updated.State) != "Disabled" || aws.ToInt32(updated.BatchSize) != 3 || updated.StartingPosition != types.EventSourcePositionTrimHorizon {
		t.Fatalf("updated = %+v", updated)
	}
	// Mappings take tags, by their ARN, like functions.
	mappingArn := created.EventSourceMappingArn
	must[*sdk.TagResourceOutput](t)(c.TagResource(ctx, &sdk.TagResourceInput{Resource: mappingArn, Tags: map[string]string{"env": "dev"}}))
	tags := must[*sdk.ListTagsOutput](t)(c.ListTags(ctx, &sdk.ListTagsInput{Resource: mappingArn}))
	if len(tags.Tags) != 2 || tags.Tags["team"] != "orders" || tags.Tags["env"] != "dev" {
		t.Fatalf("mapping tags = %v", tags.Tags)
	}
	must[*sdk.DeleteEventSourceMappingOutput](t)(c.DeleteEventSourceMapping(ctx, &sdk.DeleteEventSourceMappingInput{UUID: created.UUID}))
	_, err := c.GetEventSourceMapping(ctx, &sdk.GetEventSourceMappingInput{UUID: created.UUID})
	checkError(t, err, "ResourceNotFoundException")
	_, err = c.ListTags(ctx, &sdk.ListTagsInput{Resource: mappingArn})
	checkError(t, err, "ResourceNotFoundException")
}

func TestClientKinesisMapping(t *testing.T) {
	ctx := t.Context()
	edge := awstest.New(t)
	clock := awstest.NewClock()
	streams := kinesis.Open(edge.StateDir, clock.Now)
	t.Cleanup(func() { streams.Close() })
	edge.Edge.Handle("kinesis", streams.Handler(), kinesis.TargetPrefix)
	fake := containerstest.New()
	svc := must[*lambda.Service](t)(lambda.Open(edge.StateDir, lambda.Options{Runtime: fake, Now: clock.Now, Kinesis: streams}))
	t.Cleanup(func() { svc.Close() })
	edge.Edge.Handle("lambda", svc.Handler())
	c := sdk.NewFromConfig(edge.Config())
	k := kin.NewFromConfig(edge.Config())
	name := aws.String("worker")
	must[*kin.CreateStreamOutput](t)(k.CreateStream(ctx, &kin.CreateStreamInput{StreamName: name, ShardCount: aws.Int32(1)}))
	arn := "arn:aws:kinesis:" + edge.Config().Region + ":000000000000:stream/worker"
	must[*sdk.CreateFunctionOutput](t)(c.CreateFunction(ctx, input(*name, &types.FunctionCode{ZipFile: archive(t, "main.py", "pass")})))
	mapping := &sdk.CreateEventSourceMappingInput{FunctionName: name, EventSourceArn: aws.String(arn), StartingPosition: types.EventSourcePositionAtTimestamp}
	_, err := c.CreateEventSourceMapping(ctx, mapping)
	checkError(t, err, "InvalidParameterValueException")
	mapping.StartingPosition = types.EventSourcePositionTrimHorizon
	created := must[*sdk.CreateEventSourceMappingOutput](t)(c.CreateEventSourceMapping(ctx, mapping))
	if aws.ToInt32(created.BatchSize) != 100 {
		t.Fatalf("default batch size = %v", created.BatchSize)
	}
	data := [][]byte{[]byte("one"), {0, 255}}
	var puts []*kin.PutRecordOutput
	for _, payload := range data {
		puts = append(puts, must[*kin.PutRecordOutput](t)(k.PutRecord(ctx, &kin.PutRecordInput{
			StreamARN: aws.String(arn), PartitionKey: aws.String("key"), Data: payload,
		})))
	}
	arrival := float64(clock.Now().UnixMilli()) / 1000
	events := make(chan []byte, 3)
	fake.Handler = func(_ containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			events <- body
			fmt.Fprint(w, `{}`)
		})
	}
	clock.Advance(time.Second)
	svc.Tick(ctx)
	svc.Tick(ctx)
	if len(events) != 1 {
		t.Fatalf("received %d events, want 1", len(events))
	}
	var event struct {
		Records []struct {
			Kinesis struct {
				KinesisSchemaVersion, PartitionKey, SequenceNumber, Data string
				ApproximateArrivalTimestamp                              float64
			}
			EventSource, EventVersion, EventID, EventName, InvokeIdentityArn, AWSRegion, EventSourceARN string
		}
	}
	body := <-events
	if err := json.Unmarshal(body, &event); err != nil || len(event.Records) != len(data) {
		t.Fatalf("event = %s: %v", body, err)
	}
	for i, rec := range event.Records {
		seq := aws.ToString(puts[i].SequenceNumber)
		if rec.EventSource != "aws:kinesis" || rec.EventVersion != "1.0" ||
			rec.EventID != aws.ToString(puts[i].ShardId)+":"+seq || rec.EventName != "aws:kinesis:record" ||
			rec.InvokeIdentityArn != role || rec.AWSRegion != edge.Config().Region || rec.EventSourceARN != arn ||
			rec.Kinesis.KinesisSchemaVersion != "1.0" || rec.Kinesis.PartitionKey != "key" || rec.Kinesis.SequenceNumber != seq ||
			rec.Kinesis.Data != base64.StdEncoding.EncodeToString(data[i]) || rec.Kinesis.ApproximateArrivalTimestamp != arrival {
			t.Errorf("record %d = %+v", i, rec)
		}
	}
	must[*kin.SplitShardOutput](t)(k.SplitShard(ctx, &kin.SplitShardInput{
		StreamARN: aws.String(arn), ShardToSplit: puts[0].ShardId,
		NewStartingHashKey: aws.String("170141183460469231731687303715884105728"),
	}))
	child := must[*kin.PutRecordOutput](t)(k.PutRecord(ctx, &kin.PutRecordInput{
		StreamARN: aws.String(arn), PartitionKey: aws.String("key"), Data: []byte("child"),
	}))
	svc.Tick(ctx)
	svc.Tick(ctx)
	if len(events) != 1 {
		t.Fatalf("received %d child shard events, want 1", len(events))
	}
	body = <-events
	if err := json.Unmarshal(body, &event); err != nil || len(event.Records) != 1 ||
		event.Records[0].EventID != aws.ToString(child.ShardId)+":"+aws.ToString(child.SequenceNumber) {
		t.Fatalf("child shard event = %s: %v", body, err)
	}

	must[*sdk.DeleteEventSourceMappingOutput](t)(c.DeleteEventSourceMapping(ctx, &sdk.DeleteEventSourceMappingInput{UUID: created.UUID}))
	mapping.StartingPosition = types.EventSourcePositionAtTimestamp
	mapping.StartingPositionTimestamp = aws.Time(clock.Now())
	atTimestamp := must[*sdk.CreateEventSourceMappingOutput](t)(c.CreateEventSourceMapping(ctx, mapping))
	svc.Tick(ctx)
	svc.Tick(ctx)
	if len(events) != 1 {
		t.Fatalf("received %d AT_TIMESTAMP events, want 1", len(events))
	}
	body = <-events
	if err := json.Unmarshal(body, &event); err != nil || len(event.Records) != 1 ||
		event.Records[0].EventID != aws.ToString(child.ShardId)+":"+aws.ToString(child.SequenceNumber) {
		t.Fatalf("AT_TIMESTAMP event = %s: %v", body, err)
	}

	// LATEST skips what the stream already holds, and delivers what comes next.
	must[*sdk.DeleteEventSourceMappingOutput](t)(c.DeleteEventSourceMapping(ctx, &sdk.DeleteEventSourceMappingInput{UUID: atTimestamp.UUID}))
	mapping.StartingPosition, mapping.StartingPositionTimestamp = types.EventSourcePositionLatest, nil
	must[*sdk.CreateEventSourceMappingOutput](t)(c.CreateEventSourceMapping(ctx, mapping))
	svc.Tick(ctx)
	if len(events) != 0 {
		t.Fatalf("LATEST delivered %d events of records already in the stream", len(events))
	}
	next := must[*kin.PutRecordOutput](t)(k.PutRecord(ctx, &kin.PutRecordInput{
		StreamARN: aws.String(arn), PartitionKey: aws.String("key"), Data: []byte("next"),
	}))
	svc.Tick(ctx)
	svc.Tick(ctx)
	if len(events) != 1 {
		t.Fatalf("received %d LATEST events, want 1", len(events))
	}
	body = <-events
	if err := json.Unmarshal(body, &event); err != nil || len(event.Records) != 1 ||
		event.Records[0].EventID != aws.ToString(next.ShardId)+":"+aws.ToString(next.SequenceNumber) {
		t.Fatalf("LATEST event = %s: %v", body, err)
	}
}
