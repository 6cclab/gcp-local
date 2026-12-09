package cloudformation_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	cfn "github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/kinesis"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/cloudformation"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

func checked[T any](t *testing.T) func(T, error) T {
	t.Helper()
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

type fixture struct {
	cfg     aws.Config
	client  *cfn.Client
	service *cloudformation.Service
	stack   *stack.Stack
	clock   *awstest.Clock
}

func setup(t *testing.T, runtime containers.Runtime) fixture {
	t.Helper()
	if runtime == nil {
		runtime = containerstest.New()
	}
	clock := awstest.NewClock()
	st := checked[*stack.Stack](t)(stack.Open(&awslocal.Config{StateDir: t.TempDir(), DefaultRegion: "us-east-1"}, stack.Options{
		Now: clock.Now, Runtime: runtime, CloudFormationRandom: rand.New(rand.NewSource(42)),
	}))
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	server := httptest.NewServer(st.Edge)
	t.Cleanup(server.Close)
	st.SetEndpoint(server.URL)
	cfg := (&awstest.Stack{URL: server.URL}).Config()
	return fixture{cfg, cfn.NewFromConfig(cfg), stack.Get[*cloudformation.Service](st, "cloudformation"), st, clock}
}

func (f fixture) describe(t *testing.T, name, status string) cfntypes.Stack {
	t.Helper()
	f.service.Drain()
	result := checked[*cfn.DescribeStacksOutput](t)(f.client.DescribeStacks(t.Context(), &cfn.DescribeStacksInput{StackName: aws.String(name)}))
	if len(result.Stacks) != 1 {
		t.Fatalf("DescribeStacks returned %d stacks", len(result.Stacks))
	}
	r := result.Stacks[0]
	if string(r.StackStatus) != status {
		events, _ := f.client.DescribeStackEvents(t.Context(), &cfn.DescribeStackEventsInput{StackName: aws.String(name)})
		if events != nil {
			for _, e := range events.StackEvents {
				t.Logf("%s %s %s", aws.ToString(e.LogicalResourceId), e.ResourceStatus, aws.ToString(e.ResourceStatusReason))
			}
		}
		t.Fatalf("stack %s = %s (%s), want %s", name, r.StackStatus, aws.ToString(r.StackStatusReason), status)
	}
	return r
}

func (f fixture) create(t *testing.T, name, body string, caps ...cfntypes.Capability) string {
	t.Helper()
	r := checked[*cfn.CreateStackOutput](t)(f.client.CreateStack(t.Context(), &cfn.CreateStackInput{StackName: aws.String(name), TemplateBody: aws.String(body), Capabilities: caps}))
	return aws.ToString(r.StackId)
}

func (f fixture) resources(t *testing.T, name string) map[string]string {
	t.Helper()
	all := checked[*cfn.ListStackResourcesOutput](t)(f.client.ListStackResources(t.Context(), &cfn.ListStackResourcesInput{StackName: aws.String(name)}))
	items := map[string]string{}
	for _, r := range all.StackResourceSummaries {
		items[aws.ToString(r.LogicalResourceId)] = aws.ToString(r.PhysicalResourceId)
	}
	return items
}

func outputValue(t *testing.T, r cfntypes.Stack, key string) string {
	t.Helper()
	for _, o := range r.Outputs {
		if aws.ToString(o.OutputKey) == key {
			return aws.ToString(o.OutputValue)
		}
	}
	t.Fatalf("missing output %s", key)
	return ""
}

const broadTemplate = `
Description: Twelve services
Parameters:
  Private: {Type: String, Default: hidden, NoEcho: true}
Resources:
  Queue:
    Type: AWS::SQS::Queue
    Properties: {VisibilityTimeout: 45}
  Retained:
    Type: AWS::SQS::Queue
    DeletionPolicy: Retain
  Topic:
    Type: AWS::SNS::Topic
    Properties: {TopicName: sample-topic}
  Subscription:
    Type: AWS::SNS::Subscription
    Properties: {TopicArn: !Ref Topic, Protocol: sqs, Endpoint: !GetAtt Queue.Arn}
  Bucket:
    Type: AWS::S3::Bucket
    Properties:
      BucketName: sample-stack-bucket
      VersioningConfiguration: {Status: Enabled}
      CorsConfiguration:
        CorsRules:
          - AllowedMethods: [GET]
            AllowedOrigins: ['*']
      BucketEncryption:
        ServerSideEncryptionConfiguration:
          - ServerSideEncryptionByDefault: {SSEAlgorithm: AES256}
      LifecycleConfiguration:
        Rules:
          - {Id: expire, Status: Enabled, ExpirationInDays: 30}
  Role:
    Type: AWS::IAM::Role
    Properties:
      AssumeRolePolicyDocument:
        Version: '2012-10-17'
        Statement:
          - {Effect: Allow, Principal: {Service: lambda.amazonaws.com}, Action: sts:AssumeRole}
  Function:
    Type: AWS::Lambda::Function
    Properties:
      Runtime: python3.13
      Handler: index.handler
      Role: !GetAtt Role.Arn
      Code: {ZipFile: 'def handler(event, context): return event'}
  Group:
    Type: AWS::Logs::LogGroup
    Properties: {LogGroupName: /example/group, RetentionInDays: 7}
  Copy:
    Type: AWS::SSM::Parameter
    Properties: {Name: /example/copy, Type: String, Value: !Ref Topic}
  Key:
    Type: AWS::KMS::Key
    Properties: {Description: local example}
  Secret:
    Type: AWS::SecretsManager::Secret
    Properties:
      Name: local-example
      GenerateSecretString: {PasswordLength: 16, ExcludePunctuation: true}
  Stream:
    Type: AWS::Kinesis::Stream
    Properties: {Name: example-stream, ShardCount: 1}
  Bus:
    Type: AWS::Events::EventBus
    Properties: {Name: example-bus}
  Repo:
    Type: AWS::ECR::Repository
    Properties: {RepositoryName: example-repo}
  Activity:
    Type: AWS::StepFunctions::Activity
    Properties: {Name: example-activity}
Outputs:
  QueueUrl: {Value: !Ref Queue}
  QueueArn: {Value: !GetAtt [Queue, Arn]}
`

func TestStackProvidersUpdateDriftRetain(t *testing.T) {
	f := setup(t, nil)
	ctx := t.Context()
	id := f.create(t, "broad", broadTemplate, cfntypes.CapabilityCapabilityIam)
	r := f.describe(t, id, "CREATE_COMPLETE")
	if len(r.Parameters) != 1 || aws.ToString(r.Parameters[0].ParameterValue) != "*****" || !r.CreationTime.Equal(f.clock.Now()) {
		t.Fatalf("parameters or timestamp: %+v", r)
	}
	res := f.resources(t, id)
	if len(res) != 15 {
		t.Fatalf("resources = %v", res)
	}
	queue := sqs.NewFromConfig(f.cfg)
	checkQueue := func(url string, timeout string) {
		t.Helper()
		out := checked[*sqs.GetQueueAttributesOutput](t)(queue.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{QueueUrl: aws.String(url), AttributeNames: []sqstypes.QueueAttributeName{sqstypes.QueueAttributeNameVisibilityTimeout}}))
		if out.Attributes["VisibilityTimeout"] != timeout {
			t.Fatalf("queue %s: %v", url, out.Attributes)
		}
	}
	checkQueue(res["Queue"], "45")
	checked[*sns.GetTopicAttributesOutput](t)(sns.NewFromConfig(f.cfg).GetTopicAttributes(ctx, &sns.GetTopicAttributesInput{TopicArn: aws.String(res["Topic"])}))
	buckets := s3.NewFromConfig(f.cfg, func(o *s3.Options) { o.UsePathStyle = true })
	bucket := aws.String(res["Bucket"])
	checked[*s3.HeadBucketOutput](t)(buckets.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: bucket}))
	checked[*s3.GetBucketCorsOutput](t)(buckets.GetBucketCors(ctx, &s3.GetBucketCorsInput{Bucket: bucket}))
	checked[*s3.GetBucketEncryptionOutput](t)(buckets.GetBucketEncryption(ctx, &s3.GetBucketEncryptionInput{Bucket: bucket}))
	checked[*s3.GetBucketLifecycleConfigurationOutput](t)(buckets.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: bucket}))
	checked[*iam.GetRoleOutput](t)(iam.NewFromConfig(f.cfg).GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(res["Role"])}))
	checked[*lambda.GetFunctionOutput](t)(lambda.NewFromConfig(f.cfg).GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(res["Function"])}))
	logs := checked[*cloudwatchlogs.DescribeLogGroupsOutput](t)(cloudwatchlogs.NewFromConfig(f.cfg).DescribeLogGroups(ctx, &cloudwatchlogs.DescribeLogGroupsInput{LogGroupNamePrefix: aws.String(res["Group"])}))
	if len(logs.LogGroups) != 1 || aws.ToInt32(logs.LogGroups[0].RetentionInDays) != 7 {
		t.Fatalf("log groups: %+v", logs)
	}
	checked[*ssm.GetParameterOutput](t)(ssm.NewFromConfig(f.cfg).GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(res["Copy"])}))
	checked[*kms.DescribeKeyOutput](t)(kms.NewFromConfig(f.cfg).DescribeKey(ctx, &kms.DescribeKeyInput{KeyId: aws.String(res["Key"])}))
	secret := checked[*secretsmanager.GetSecretValueOutput](t)(secretsmanager.NewFromConfig(f.cfg).GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: aws.String(res["Secret"])}))
	if len(aws.ToString(secret.SecretString)) != 16 {
		t.Fatal("generated secret length is not 16")
	}
	checked[*kinesis.DescribeStreamSummaryOutput](t)(kinesis.NewFromConfig(f.cfg).DescribeStreamSummary(ctx, &kinesis.DescribeStreamSummaryInput{StreamName: aws.String(res["Stream"])}))
	checked[*eventbridge.DescribeEventBusOutput](t)(eventbridge.NewFromConfig(f.cfg).DescribeEventBus(ctx, &eventbridge.DescribeEventBusInput{Name: aws.String(res["Bus"])}))
	checked[*ecr.DescribeRepositoriesOutput](t)(ecr.NewFromConfig(f.cfg).DescribeRepositories(ctx, &ecr.DescribeRepositoriesInput{RepositoryNames: []string{res["Repo"]}}))
	checked[*sfn.DescribeActivityOutput](t)(sfn.NewFromConfig(f.cfg).DescribeActivity(ctx, &sfn.DescribeActivityInput{ActivityArn: aws.String(res["Activity"])}))
	next := strings.NewReplacer("VisibilityTimeout: 45", "VisibilityTimeout: 60", "sample-topic", "replacement-topic").Replace(broadTemplate)
	f.clock.Advance(time.Minute)
	f.stack.Tick(ctx)
	checked[*cfn.UpdateStackOutput](t)(f.client.UpdateStack(ctx, &cfn.UpdateStackInput{StackName: aws.String(id), TemplateBody: aws.String(next), Capabilities: []cfntypes.Capability{cfntypes.CapabilityCapabilityIam}}))
	f.describe(t, id, "UPDATE_COMPLETE")
	after := f.resources(t, id)
	if after["Queue"] != res["Queue"] || after["Topic"] == res["Topic"] {
		t.Fatalf("unexpected update result: %v", after)
	}
	checkQueue(res["Queue"], "60")
	if _, err := sns.NewFromConfig(f.cfg).GetTopicAttributes(ctx, &sns.GetTopicAttributesInput{TopicArn: aws.String(res["Topic"])}); err == nil {
		t.Fatal("replaced topic still exists")
	}
	checked[*sqs.SetQueueAttributesOutput](t)(queue.SetQueueAttributes(ctx, &sqs.SetQueueAttributesInput{QueueUrl: aws.String(res["Queue"]), Attributes: map[string]string{"VisibilityTimeout": "90"}}))
	drift := checked[*cfn.DetectStackResourceDriftOutput](t)(f.client.DetectStackResourceDrift(ctx, &cfn.DetectStackResourceDriftInput{StackName: aws.String(id), LogicalResourceId: aws.String("Queue")}))
	if drift.StackResourceDrift.StackResourceDriftStatus != "MODIFIED" || len(drift.StackResourceDrift.PropertyDifferences) != 1 {
		t.Fatalf("drift = %+v", drift.StackResourceDrift)
	}
	checked[*cfn.DeleteStackOutput](t)(f.client.DeleteStack(ctx, &cfn.DeleteStackInput{StackName: aws.String(id)}))
	f.describe(t, id, "DELETE_COMPLETE")
	checkQueue(res["Retained"], "30")
}

func TestRollbackAndChanges(t *testing.T) {
	f := setup(t, nil)
	ctx := t.Context()
	const basic = "Resources: {Queue: {Type: 'AWS::SQS::Queue', Properties: {VisibilityTimeout: 41}}}"
	bad := basic[:len(basic)-1] + ", Failure: {Type: 'AWS::X::Y', DependsOn: Queue}}"
	id := f.create(t, "broken", bad)
	f.describe(t, id, "ROLLBACK_COMPLETE")
	if len(f.resources(t, id)) != 0 {
		t.Fatal("rollback left resources")
	}
	change := func(name, template string, kind cfntypes.ChangeSetType) *cfn.DescribeChangeSetOutput {
		t.Helper()
		next := checked[*cfn.CreateChangeSetOutput](t)(f.client.CreateChangeSet(ctx, &cfn.CreateChangeSetInput{StackName: aws.String("deploy"), ChangeSetName: aws.String(name), TemplateBody: aws.String(template), ChangeSetType: kind}))
		return checked[*cfn.DescribeChangeSetOutput](t)(f.client.DescribeChangeSet(ctx, &cfn.DescribeChangeSetInput{ChangeSetName: next.Id}))
	}
	first := change("first", basic, cfntypes.ChangeSetTypeCreate)
	if len(first.Changes) != 1 || first.Changes[0].ResourceChange.Action != "Add" {
		t.Fatalf("create change set = %+v", first)
	}
	checked[*cfn.ExecuteChangeSetOutput](t)(f.client.ExecuteChangeSet(ctx, &cfn.ExecuteChangeSetInput{ChangeSetName: first.ChangeSetId}))
	f.describe(t, "deploy", "CREATE_COMPLETE")
	empty := change("empty", basic, cfntypes.ChangeSetTypeUpdate)
	if empty.Status != "FAILED" || !strings.Contains(aws.ToString(empty.StatusReason), "didn't contain changes") {
		t.Fatalf("empty change set = %+v", empty)
	}
	update := change("update", strings.Replace(basic, "41", "42", 1), cfntypes.ChangeSetTypeUpdate)
	if len(update.Changes) != 1 || update.Changes[0].ResourceChange.Replacement != "False" {
		t.Fatalf("update change set = %+v", update)
	}
	checked[*cfn.ExecuteChangeSetOutput](t)(f.client.ExecuteChangeSet(ctx, &cfn.ExecuteChangeSetInput{ChangeSetName: update.ChangeSetId}))
	f.describe(t, "deploy", "UPDATE_COMPLETE")
	checked[*cfn.UpdateStackOutput](t)(f.client.UpdateStack(ctx, &cfn.UpdateStackInput{StackName: aws.String("deploy"), TemplateBody: aws.String(strings.Replace(bad, "41", "43", 1))}))
	f.describe(t, "deploy", "UPDATE_ROLLBACK_COMPLETE")
	queue := sqs.NewFromConfig(f.cfg)
	attrs := checked[*sqs.GetQueueAttributesOutput](t)(queue.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{QueueUrl: aws.String(f.resources(t, "deploy")["Queue"]), AttributeNames: []sqstypes.QueueAttributeName{"VisibilityTimeout"}}))
	if attrs.Attributes["VisibilityTimeout"] != "42" {
		t.Fatalf("rollback queue attrs = %v", attrs.Attributes)
	}
}

func TestNestedExportsAndImports(t *testing.T) {
	f := setup(t, nil)
	ctx := t.Context()
	s3api := s3.NewFromConfig(f.cfg, func(o *s3.Options) { o.UsePathStyle = true })
	bucket := aws.String("templates")
	checked[*s3.CreateBucketOutput](t)(s3api.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: bucket}))
	checked[*s3.PutObjectOutput](t)(s3api.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: aws.String("child.yml"), Body: strings.NewReader(`
Resources: {ChildQueue: {Type: 'AWS::SQS::Queue'}}
Outputs: {Queue: {Value: !Ref ChildQueue}}
`)}))
	id := f.create(t, "parent", `
Resources:
  Child:
    Type: AWS::CloudFormation::Stack
    Properties: {TemplateURL: 'https://templates.s3.amazonaws.com/child.yml'}
Outputs:
  Exported:
    Value: !GetAtt Child.Outputs.Queue
    Export: {Name: test-queue}
`)
	parent := f.describe(t, id, "CREATE_COMPLETE")
	url := outputValue(t, parent, "Exported")
	child := f.resources(t, id)["Child"]
	f.describe(t, child, "CREATE_COMPLETE")
	consumerID := f.create(t, "consumer", `
Resources:
  Value:
    Type: AWS::SSM::Parameter
    Properties: {Type: String, Value: !ImportValue test-queue}
Outputs:
  Queue: {Value: !ImportValue test-queue}
`)
	consumer := f.describe(t, consumerID, "CREATE_COMPLETE")
	if outputValue(t, consumer, "Queue") != url {
		t.Fatal("import did not resolve")
	}
	imports := checked[*cfn.ListImportsOutput](t)(f.client.ListImports(ctx, &cfn.ListImportsInput{ExportName: aws.String("test-queue")}))
	if len(imports.Imports) != 1 || imports.Imports[0] != "consumer" {
		t.Fatalf("imports = %v", imports.Imports)
	}
	if _, err := f.client.DeleteStack(ctx, &cfn.DeleteStackInput{StackName: aws.String(id)}); err == nil || !strings.Contains(err.Error(), "in use by consumer") {
		t.Fatalf("delete exporting stack = %v", err)
	}
	checked[*cfn.DeleteStackOutput](t)(f.client.DeleteStack(ctx, &cfn.DeleteStackInput{StackName: aws.String(consumerID)}))
	f.describe(t, consumerID, "DELETE_COMPLETE")
	checked[*cfn.DeleteStackOutput](t)(f.client.DeleteStack(ctx, &cfn.DeleteStackInput{StackName: aws.String(id)}))
	f.describe(t, id, "DELETE_COMPLETE")
	f.describe(t, child, "DELETE_COMPLETE")
}

func TestCustomResource(t *testing.T) {
	fake := containerstest.New()
	requests := make(chan string, 3)
	fake.Handler = func(containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload struct {
				RequestType, ResponseURL, StackId, RequestId, LogicalResourceId, PhysicalResourceId string
				ResourceProperties, OldResourceProperties                                           map[string]any
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			if payload.LogicalResourceId != "Custom" || payload.StackId == "" || payload.RequestId == "" || payload.ResourceProperties["Name"] == nil {
				http.Error(w, fmt.Sprintf("invalid cloudformation request %+v", payload), 400)
				return
			}
			if payload.RequestType != "Create" && payload.PhysicalResourceId != "custom-id" {
				http.Error(w, "missing physical ID", 400)
				return
			}
			if payload.RequestType == "Update" && payload.OldResourceProperties["Name"] != "first" {
				http.Error(w, "missing old properties", 400)
				return
			}
			body, _ := json.Marshal(map[string]any{"Status": "SUCCESS", "PhysicalResourceId": "custom-id", "Data": map[string]any{"Result": payload.ResourceProperties["Name"]}})
			req, err := http.NewRequestWithContext(r.Context(), http.MethodPut, payload.ResponseURL, bytes.NewReader(body))
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			out, err := http.DefaultClient.Do(req)
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			defer out.Body.Close()
			if out.StatusCode != http.StatusOK {
				data, _ := io.ReadAll(out.Body)
				http.Error(w, string(data), 500)
				return
			}
			requests <- payload.RequestType
			fmt.Fprint(w, "{}")
		})
	}
	f := setup(t, fake)
	body := `
Resources:
  Handler:
    Type: AWS::Lambda::Function
    Properties:
      Runtime: python3.13
      Handler: index.handler
      Role: arn:aws:iam::000000000000:role/example
      Code: {ZipFile: 'def handler(event, context): return event'}
  Custom:
    Type: Custom::Echo
    Properties: {ServiceToken: !GetAtt Handler.Arn, Name: first}
Outputs:
  Result: {Value: !GetAtt Custom.Result}
`
	id := f.create(t, "custom", body)
	if got := outputValue(t, f.describe(t, id, "CREATE_COMPLETE"), "Result"); got != "first" {
		t.Fatal(got)
	}
	ctx := context.Background()
	checked[*cfn.UpdateStackOutput](t)(f.client.UpdateStack(ctx, &cfn.UpdateStackInput{StackName: aws.String(id), TemplateBody: aws.String(strings.Replace(body, "Name: first", "Name: second", 1))}))
	if got := outputValue(t, f.describe(t, id, "UPDATE_COMPLETE"), "Result"); got != "second" {
		t.Fatal(got)
	}
	checked[*cfn.DeleteStackOutput](t)(f.client.DeleteStack(ctx, &cfn.DeleteStackInput{StackName: aws.String(id)}))
	f.describe(t, id, "DELETE_COMPLETE")
	close(requests)
	var actions []string
	for request := range requests {
		actions = append(actions, request)
	}
	if strings.Join(actions, ",") != "Create,Update,Delete" {
		t.Fatalf("requests: %v", actions)
	}
}

func TestWaitConditionSignals(t *testing.T) {
	f := setup(t, nil)
	ctx := t.Context()
	handleID := f.create(t, "handle", `
Resources:
  Handle: {Type: 'AWS::CloudFormation::WaitConditionHandle'}
Outputs:
  URL: {Value: !Ref Handle}
`)
	handle := outputValue(t, f.describe(t, handleID, "CREATE_COMPLETE"), "URL")
	for _, sample := range []struct{ id, data string }{{"a", "first"}, {"a", "retry"}, {"b", "second"}} {
		body, err := json.Marshal(map[string]string{"Status": "SUCCESS", "UniqueId": sample.id, "Data": sample.data})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, handle, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res := checked[*http.Response](t)(http.DefaultClient.Do(req))
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("signal returned %s", res.Status)
		}
	}
	id := f.create(t, "waiter", fmt.Sprintf(`
Resources:
  Wait:
    Type: AWS::CloudFormation::WaitCondition
    Properties: {Handle: %q, Timeout: '60', Count: 2}
Outputs:
  Signals: {Value: !GetAtt Wait.Data}
`, handle))
	r := f.describe(t, id, "CREATE_COMPLETE")
	var results map[string]string
	if err := json.Unmarshal([]byte(outputValue(t, r, "Signals")), &results); err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 || results["a"] != "first" || results["b"] != "second" {
		t.Fatalf("signals = %v", results)
	}
	checked[*cfn.DeleteStackOutput](t)(f.client.DeleteStack(ctx, &cfn.DeleteStackInput{StackName: aws.String(handleID)}))
	f.describe(t, handleID, "DELETE_COMPLETE")
}

func TestImportChangeSet(t *testing.T) {
	f := setup(t, nil)
	ctx := t.Context()
	queue := sqs.NewFromConfig(f.cfg)
	created := checked[*sqs.CreateQueueOutput](t)(queue.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("external")}))
	template := `{
		"Resources": {"Queue": {
			"Type": "AWS::SQS::Queue",
			"DeletionPolicy": "Retain",
			"Properties": {"QueueName": "external"}
		}},
		"Outputs": {"Arn": {"Value": {"Fn::GetAtt": ["Queue", "Arn"]}}}
	}`
	next := checked[*cfn.CreateChangeSetOutput](t)(f.client.CreateChangeSet(ctx, &cfn.CreateChangeSetInput{
		StackName: aws.String("adopt"), ChangeSetName: aws.String("adoption"), TemplateBody: aws.String(template), ChangeSetType: cfntypes.ChangeSetTypeImport,
		ResourcesToImport: []cfntypes.ResourceToImport{{LogicalResourceId: aws.String("Queue"), ResourceType: aws.String("AWS::SQS::Queue"), ResourceIdentifier: map[string]string{"QueueUrl": aws.ToString(created.QueueUrl)}}},
	}))
	checked[*cfn.ExecuteChangeSetOutput](t)(f.client.ExecuteChangeSet(ctx, &cfn.ExecuteChangeSetInput{ChangeSetName: next.Id}))
	r := f.describe(t, aws.ToString(next.StackId), "IMPORT_COMPLETE")
	if got := outputValue(t, r, "Arn"); got != "arn:aws:sqs:us-east-1:000000000000:external" {
		t.Fatalf("queue ARN = %s", got)
	}
	if got := f.resources(t, aws.ToString(next.StackId))["Queue"]; got != aws.ToString(created.QueueUrl) {
		t.Fatalf("imported %s, want %s", got, aws.ToString(created.QueueUrl))
	}
}
