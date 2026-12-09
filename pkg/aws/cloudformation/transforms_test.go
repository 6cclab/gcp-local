package cloudformation_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	cfn "github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

const samStack = `
Transform: AWS::Serverless-2016-10-31
Globals:
  Function:
    Runtime: python3.13
    Timeout: 10
Resources:
  Hello:
    Type: AWS::Serverless::Function
    Properties:
      Handler: index.handler
      InlineCode: "def handler(event, context): return {'statusCode': 200}"
      Environment:
        Variables: {TABLE: !Ref Table}
      Policies:
        - DynamoDBCrudPolicy: {TableName: !Ref Table}
      Events:
        Get:
          Type: Api
          Properties: {Path: /hello, Method: get}
        Jobs:
          Type: SQS
          Properties: {Queue: !GetAtt Jobs.Arn, BatchSize: 5}
  Table:
    Type: AWS::Serverless::SimpleTable
  Jobs:
    Type: AWS::SQS::Queue
Outputs:
  ApiId: {Value: !Ref ServerlessRestApi}
`

func TestSAMStackExpandsAndServesTheAPI(t *testing.T) {
	fake := containerstest.New()
	fake.Handler = func(containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var event struct {
				HTTPMethod, Path, Resource string
			}
			if err := json.NewDecoder(r.Body).Decode(&event); err != nil || event.HTTPMethod != "GET" || event.Path != "/hello" {
				io.WriteString(w, `{"statusCode":500,"body":"unexpected proxy event"}`)
				return
			}
			io.WriteString(w, `{"statusCode":200,"body":"hello from SAM"}`)
		})
	}
	f := setup(t, fake)
	ctx := t.Context()
	id := f.create(t, "sam", samStack, cfntypes.CapabilityCapabilityIam, cfntypes.CapabilityCapabilityAutoExpand)
	stack := f.describe(t, id, "CREATE_COMPLETE")

	listed := checked[*cfn.ListStackResourcesOutput](t)(f.client.ListStackResources(ctx, &cfn.ListStackResourcesInput{StackName: aws.String(id)}))
	types := map[string]string{}
	for _, r := range listed.StackResourceSummaries {
		types[aws.ToString(r.LogicalResourceId)] = aws.ToString(r.ResourceType)
	}
	deployment := ""
	for logical, kind := range types {
		if kind == "AWS::ApiGateway::Deployment" {
			deployment = logical
		}
	}
	if !strings.HasPrefix(deployment, "ServerlessRestApiDeployment") || len(deployment) != len("ServerlessRestApiDeployment")+10 {
		t.Errorf("deployment logical ID = %q, want ServerlessRestApiDeployment plus 10 hex characters", deployment)
	}
	want := map[string]string{
		"Hello": "AWS::Lambda::Function", "HelloRole": "AWS::IAM::Role", "HelloGetPermissionProd": "AWS::Lambda::Permission",
		"HelloJobs": "AWS::Lambda::EventSourceMapping", "ServerlessRestApi": "AWS::ApiGateway::RestApi",
		"ServerlessRestApiProdStage": "AWS::ApiGateway::Stage", "Table": "AWS::DynamoDB::Table", "Jobs": "AWS::SQS::Queue",
	}
	for logical, kind := range want {
		if types[logical] != kind {
			t.Errorf("%s = %q, want %q", logical, types[logical], kind)
		}
	}
	if len(types) != len(want)+1 {
		t.Errorf("stack has %d resources, want %d plus the deployment: %v", len(types), len(want), types)
	}

	original := checked[*cfn.GetTemplateOutput](t)(f.client.GetTemplate(ctx, &cfn.GetTemplateInput{StackName: aws.String(id), TemplateStage: cfntypes.TemplateStageOriginal}))
	processed := checked[*cfn.GetTemplateOutput](t)(f.client.GetTemplate(ctx, &cfn.GetTemplateInput{StackName: aws.String(id), TemplateStage: cfntypes.TemplateStageProcessed}))
	if aws.ToString(original.TemplateBody) != samStack {
		t.Error("the Original stage is not the template the caller sent")
	}
	var doc struct {
		Transform any
		Resources map[string]struct{ Type string }
	}
	if err := json.Unmarshal([]byte(aws.ToString(processed.TemplateBody)), &doc); err != nil || doc.Transform != nil || doc.Resources["HelloRole"].Type != "AWS::IAM::Role" {
		t.Errorf("Processed stage = %v (%v)", aws.ToString(processed.TemplateBody), err)
	}

	apiID := f.resources(t, id)["ServerlessRestApi"]
	if outputValue(t, stack, "ApiId") != apiID {
		t.Errorf("output ApiId = %q, want %q", outputValue(t, stack, "ApiId"), apiID)
	}
	response := checked[*http.Response](t)(http.Get(aws.ToString(f.cfg.BaseEndpoint) + "/_aws-local/execute-api/" + apiID + "/Prod/hello"))
	defer response.Body.Close()
	payload := checked[[]byte](t)(io.ReadAll(response.Body))
	if response.StatusCode != http.StatusOK || string(payload) != "hello from SAM" {
		t.Fatalf("GET /Prod/hello = %d %s", response.StatusCode, payload)
	}

	function := checked[*lambda.GetFunctionOutput](t)(lambda.NewFromConfig(f.cfg).GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(f.resources(t, id)["Hello"])}))
	if function.Configuration.Timeout == nil || *function.Configuration.Timeout != 10 || function.Configuration.Environment.Variables["TABLE"] != f.resources(t, id)["Table"] {
		t.Errorf("function configuration = %+v", function.Configuration)
	}
	mapping := checked[*lambda.ListEventSourceMappingsOutput](t)(lambda.NewFromConfig(f.cfg).ListEventSourceMappings(ctx, &lambda.ListEventSourceMappingsInput{}))
	if len(mapping.EventSourceMappings) != 1 || aws.ToInt32(mapping.EventSourceMappings[0].BatchSize) != 5 {
		t.Errorf("event source mappings = %+v", mapping.EventSourceMappings)
	}

	// A change set lists the expanded resources, not the SAM ones.
	next := strings.Replace(samStack, "Timeout: 10", "Timeout: 11", 1)
	change := checked[*cfn.CreateChangeSetOutput](t)(f.client.CreateChangeSet(ctx, &cfn.CreateChangeSetInput{StackName: aws.String(id), ChangeSetName: aws.String("timeout"),
		TemplateBody: aws.String(next), Capabilities: []cfntypes.Capability{cfntypes.CapabilityCapabilityIam}}))
	described := checked[*cfn.DescribeChangeSetOutput](t)(f.client.DescribeChangeSet(ctx, &cfn.DescribeChangeSetInput{ChangeSetName: change.Id}))
	if len(described.Changes) != 1 || aws.ToString(described.Changes[0].ResourceChange.LogicalResourceId) != "Hello" || described.Changes[0].ResourceChange.Action != "Modify" {
		t.Errorf("change set = %+v", described.Changes)
	}
}

func TestSAMErrorsReachTheCaller(t *testing.T) {
	f := setup(t, nil)
	_, err := f.client.CreateStack(t.Context(), &cfn.CreateStackInput{StackName: aws.String("local-path"), TemplateBody: aws.String(`
Transform: AWS::Serverless-2016-10-31
Resources:
  Fn:
    Type: AWS::Serverless::Function
    Properties: {Handler: a.b, Runtime: python3.13, CodeUri: ./src}
`)})
	if err == nil || !strings.Contains(err.Error(), "Package the template first") {
		t.Fatalf("error = %v", err)
	}
}

func TestIncludeReadsASnippetFromS3(t *testing.T) {
	f := setup(t, nil)
	ctx := t.Context()
	s3api := s3.NewFromConfig(f.cfg, func(o *s3.Options) { o.UsePathStyle = true })
	checked[*s3.CreateBucketOutput](t)(s3api.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("snippets")}))
	checked[*s3.PutObjectOutput](t)(s3api.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("snippets"), Key: aws.String("queue.yaml"), Body: strings.NewReader(`
Type: AWS::SQS::Queue
Properties: {VisibilityTimeout: 33}
`)}))
	id := f.create(t, "include", `
Resources:
  Included:
    Fn::Transform: {Name: AWS::Include, Parameters: {Location: s3://snippets/queue.yaml}}
`, cfntypes.CapabilityCapabilityAutoExpand)
	f.describe(t, id, "CREATE_COMPLETE")
	attributes := checked[*sqs.GetQueueAttributesOutput](t)(sqs.NewFromConfig(f.cfg).GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{
		QueueUrl: aws.String(f.resources(t, id)["Included"]), AttributeNames: []sqstypes.QueueAttributeName{"VisibilityTimeout"}}))
	if attributes.Attributes["VisibilityTimeout"] != "33" {
		t.Fatalf("queue attributes = %v", attributes.Attributes)
	}
}

func TestForEachCreatesThreeQueues(t *testing.T) {
	f := setup(t, nil)
	id := f.create(t, "loop", `
Transform: AWS::LanguageExtensions
Parameters:
  Names: {Type: CommaDelimitedList, Default: "alpha,beta,gamma"}
Resources:
  Fn::ForEach::Queues:
    - Name
    - !Ref Names
    - Queue${Name}:
        Type: AWS::SQS::Queue
        Properties: {QueueName: !Sub "loop-${Name}"}
Outputs:
  Count: {Value: !Length {Ref: Names}}
`, cfntypes.CapabilityCapabilityAutoExpand)
	stack := f.describe(t, id, "CREATE_COMPLETE")
	resources := f.resources(t, id)
	if len(resources) != 3 || resources["Queuealpha"] == "" || resources["Queuebeta"] == "" || resources["Queuegamma"] == "" {
		t.Fatalf("resources = %v", resources)
	}
	if !strings.HasSuffix(resources["Queuebeta"], "/loop-beta") {
		t.Errorf("queue URL = %s", resources["Queuebeta"])
	}
	if outputValue(t, stack, "Count") != "3" {
		t.Errorf("Count = %s", outputValue(t, stack, "Count"))
	}
}

func TestTransformedStacksNeedAutoExpand(t *testing.T) {
	f := setup(t, nil)
	ctx := t.Context()
	for name, body := range map[string]string{"sam": samStack, "foreach": "Transform: AWS::LanguageExtensions\nResources: {Fn::ForEach::Q: [N, [a], {'Q${N}': {Type: 'AWS::SQS::Queue'}}]}"} {
		_, err := f.client.CreateStack(ctx, &cfn.CreateStackInput{StackName: aws.String(name), TemplateBody: aws.String(body), Capabilities: []cfntypes.Capability{cfntypes.CapabilityCapabilityIam}})
		if err == nil || !strings.Contains(err.Error(), "InsufficientCapabilitiesException") || !strings.Contains(err.Error(), "Requires capabilities : [CAPABILITY_AUTO_EXPAND]") {
			t.Errorf("%s: CreateStack without the capability error = %v", name, err)
		}
	}
	f.create(t, "plain", "Resources: {Q: {Type: 'AWS::SQS::Queue'}}")
	f.describe(t, "plain", "CREATE_COMPLETE")
	_, err := f.client.UpdateStack(ctx, &cfn.UpdateStackInput{StackName: aws.String("plain"), TemplateBody: aws.String("Transform: AWS::LanguageExtensions\nResources: {Q: {Type: 'AWS::SQS::Queue', Properties: {VisibilityTimeout: 5}}}")})
	if err == nil || !strings.Contains(err.Error(), "CAPABILITY_AUTO_EXPAND") {
		t.Errorf("UpdateStack without the capability error = %v", err)
	}
	// A change set doesn't need it, and neither does executing it.
	change := checked[*cfn.CreateChangeSetOutput](t)(f.client.CreateChangeSet(ctx, &cfn.CreateChangeSetInput{StackName: aws.String("viaset"), ChangeSetName: aws.String("create"),
		ChangeSetType: cfntypes.ChangeSetTypeCreate, TemplateBody: aws.String("Transform: AWS::LanguageExtensions\nResources: {Q: {Type: 'AWS::SQS::Queue'}}")}))
	checked[*cfn.ExecuteChangeSetOutput](t)(f.client.ExecuteChangeSet(ctx, &cfn.ExecuteChangeSetInput{ChangeSetName: change.Id}))
	f.describe(t, "viaset", "CREATE_COMPLETE")
}
