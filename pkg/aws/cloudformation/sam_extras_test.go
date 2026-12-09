package cloudformation_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/apigateway"
	cfn "github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	idptypes "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	route53types "github.com/aws/aws-sdk-go-v2/service/route53/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

var samCapabilities = []cfntypes.Capability{cfntypes.CapabilityCapabilityIam, cfntypes.CapabilityCapabilityAutoExpand}

const samAPIStack = `
Transform: AWS::Serverless-2016-10-31
Resources:
  Pool:
    Type: AWS::Cognito::UserPool
    Properties: {UserPoolName: sam-pool}
  Client:
    Type: AWS::Cognito::UserPoolClient
    Properties:
      UserPoolId: !Ref Pool
      ClientName: sam-client
      GenerateSecret: false
      ExplicitAuthFlows: [ALLOW_USER_PASSWORD_AUTH, ALLOW_REFRESH_TOKEN_AUTH]
  Hello:
    Type: AWS::Serverless::Function
    Properties:
      Runtime: python3.13
      Handler: index.handler
      InlineCode: "def handler(event, context): return {'statusCode': 200}"
      Events:
        Get:
          Type: Api
          Properties: {Path: /hello, Method: get, RestApiId: !Ref Api}
  Api:
    Type: AWS::Serverless::Api
    Properties:
      StageName: live
      Cors:
        AllowOrigin: "'https://app.example.com'"
        AllowHeaders: "'Content-Type,Authorization'"
      Auth:
        DefaultAuthorizer: PoolAuth
        AddDefaultAuthorizerToCorsPreflight: false
        AddApiKeyRequiredToCorsPreflight: false
        ApiKeyRequired: true
        Authorizers:
          PoolAuth:
            UserPoolArn: !GetAtt Pool.Arn
        UsagePlan:
          CreateUsagePlan: PER_API
          UsagePlanName: sam-plan
          Quota: {Limit: 1000, Period: DAY}
          Throttle: {BurstLimit: 10, RateLimit: 5}
`

func TestSAMAPIWithCognitoAuthCorsAndUsagePlan(t *testing.T) {
	fake := containerstest.New()
	fake.Handler = func(containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"statusCode":200,"body":"hello, caller"}`)
		})
	}
	f := setup(t, fake)
	ctx := t.Context()
	id := f.create(t, "sam-api", samAPIStack, samCapabilities...)
	f.describe(t, id, "CREATE_COMPLETE")
	resources := f.resources(t, "sam-api")
	for _, logical := range []string{"ApiUsagePlan", "ApiApiKey", "ApiUsagePlanKey", "ApiliveStage", "HelloGetPermissionlive"} {
		if resources[logical] == "" {
			t.Errorf("stack has no %s: %v", logical, resources)
		}
	}
	apiID := resources["Api"]

	// The usage plan allows the stage, with the quota and throttle from the template.
	gateway := apigateway.NewFromConfig(f.cfg)
	plan := checked[*apigateway.GetUsagePlanOutput](t)(gateway.GetUsagePlan(ctx, &apigateway.GetUsagePlanInput{UsagePlanId: aws.String(resources["ApiUsagePlan"])}))
	if aws.ToString(plan.Name) != "sam-plan" || plan.Quota == nil || plan.Quota.Limit != 1000 || plan.Throttle == nil || plan.Throttle.BurstLimit != 10 ||
		len(plan.ApiStages) != 1 || aws.ToString(plan.ApiStages[0].ApiId) != apiID || aws.ToString(plan.ApiStages[0].Stage) != "live" {
		t.Fatalf("usage plan = %+v", plan)
	}
	key := checked[*apigateway.GetApiKeyOutput](t)(gateway.GetApiKey(ctx, &apigateway.GetApiKeyInput{ApiKey: aws.String(resources["ApiApiKey"]), IncludeValue: aws.Bool(true)}))

	idp := cognitoidentityprovider.NewFromConfig(f.cfg)
	poolID, clientID := aws.String(resources["Pool"]), aws.String(resources["Client"])
	username, password := aws.String("caller"), aws.String("Test-password-123!")
	checked[*cognitoidentityprovider.SignUpOutput](t)(idp.SignUp(ctx, &cognitoidentityprovider.SignUpInput{ClientId: clientID, Username: username, Password: password}))
	checked[*cognitoidentityprovider.AdminConfirmSignUpOutput](t)(idp.AdminConfirmSignUp(ctx, &cognitoidentityprovider.AdminConfirmSignUpInput{UserPoolId: poolID, Username: username}))
	token := aws.ToString(checked[*cognitoidentityprovider.InitiateAuthOutput](t)(idp.InitiateAuth(ctx, &cognitoidentityprovider.InitiateAuthInput{
		ClientId: clientID, AuthFlow: idptypes.AuthFlowTypeUserPasswordAuth, AuthParameters: map[string]string{"USERNAME": *username, "PASSWORD": *password},
	})).AuthenticationResult.IdToken)

	call := func(method, path string, headers map[string]string) (int, string, http.Header) {
		t.Helper()
		req := checked[*http.Request](t)(http.NewRequestWithContext(ctx, method, aws.ToString(f.cfg.BaseEndpoint)+"/_aws-local/execute-api/"+apiID+"/live"+path, nil))
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		res := checked[*http.Response](t)(http.DefaultClient.Do(req))
		defer res.Body.Close()
		return res.StatusCode, string(checked[[]byte](t)(io.ReadAll(res.Body))), res.Header
	}
	if status, _, _ := call("GET", "/hello", nil); status != http.StatusUnauthorized {
		t.Errorf("without a token: %d, want 401", status)
	}
	if status, _, _ := call("GET", "/hello", map[string]string{"Authorization": token}); status != http.StatusForbidden {
		t.Errorf("with a token and no API key: %d, want 403", status)
	}
	if status, body, _ := call("GET", "/hello", map[string]string{"Authorization": token, "X-Api-Key": aws.ToString(key.Value)}); status != http.StatusOK || body != "hello, caller" {
		t.Errorf("with a token and the API key: %d %q", status, body)
	}
	// The preflight request needs neither, and answers from the mock integration.
	status, _, header := call("OPTIONS", "/hello", map[string]string{"Origin": "https://app.example.com"})
	if status != http.StatusOK || header.Get("Access-Control-Allow-Origin") != "https://app.example.com" ||
		header.Get("Access-Control-Allow-Methods") != "GET,OPTIONS" || header.Get("Access-Control-Allow-Headers") != "Content-Type,Authorization" {
		t.Errorf("preflight: %d %v", status, header)
	}
}

func TestSAMEventInvokeConfigSendsAFailedEventToItsQueue(t *testing.T) {
	fake := containerstest.New()
	fake.Handler = func(containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"errorMessage":"boom","errorType":"Error"}`)
		})
	}
	f := setup(t, fake)
	ctx := t.Context()
	id := f.create(t, "sam-destination", `
Transform: AWS::Serverless-2016-10-31
Resources:
  Failing:
    Type: AWS::Serverless::Function
    Properties:
      Runtime: python3.13
      Handler: index.handler
      InlineCode: "def handler(event, context): raise Exception('boom')"
      EventInvokeConfig:
        MaximumRetryAttempts: 0
        MaximumEventAgeInSeconds: 60
        DestinationConfig:
          OnFailure: {Type: SQS}
Outputs:
  Queue: {Value: !Ref FailingEventInvokeConfigOnFailureQueue}
`, samCapabilities...)
	stack := f.describe(t, id, "CREATE_COMPLETE")
	resources := f.resources(t, "sam-destination")
	client := lambda.NewFromConfig(f.cfg)
	config := checked[*lambda.GetFunctionEventInvokeConfigOutput](t)(client.GetFunctionEventInvokeConfig(ctx, &lambda.GetFunctionEventInvokeConfigInput{
		FunctionName: aws.String(resources["Failing"]), Qualifier: aws.String("$LATEST")}))
	if aws.ToInt32(config.MaximumRetryAttempts) != 0 || aws.ToInt32(config.MaximumEventAgeInSeconds) != 60 || config.DestinationConfig == nil || config.DestinationConfig.OnFailure == nil {
		t.Fatalf("event invoke config = %+v", config)
	}
	queueURL := outputValue(t, stack, "Queue")
	checked[*lambda.InvokeOutput](t)(client.Invoke(ctx, &lambda.InvokeInput{FunctionName: aws.String(resources["Failing"]), InvocationType: lambdatypes.InvocationTypeEvent, Payload: []byte(`{"order":7}`)}))
	// The failed event reaches the queue; the long poll returns when it does.
	received := checked[*sqs.ReceiveMessageOutput](t)(sqs.NewFromConfig(f.cfg).ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: aws.String(queueURL), WaitTimeSeconds: 20}))
	if len(received.Messages) != 1 {
		t.Fatalf("messages on the failure queue = %d", len(received.Messages))
	}
	body := aws.ToString(received.Messages[0].Body)
	if !strings.Contains(body, `"condition":"RetriesExhausted"`) || !strings.Contains(body, `"requestPayload":{"order":7}`) || !strings.Contains(body, "boom") {
		t.Errorf("failure record = %s", body)
	}
}

func TestSAMApplicationNestsATemplateFromS3(t *testing.T) {
	f := setup(t, nil)
	ctx := t.Context()
	store := s3.NewFromConfig(f.cfg, func(o *s3.Options) { o.UsePathStyle = true })
	checked[*s3.CreateBucketOutput](t)(store.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("templates")}))
	checked[*s3.PutObjectOutput](t)(store.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("templates"), Key: aws.String("child.yaml"), Body: strings.NewReader(`
Parameters:
  Visibility: {Type: Number, Default: 30}
Resources:
  Queue:
    Type: AWS::SQS::Queue
    Properties: {QueueName: nested-queue, VisibilityTimeout: !Ref Visibility}
Outputs:
  QueueName: {Value: !GetAtt Queue.QueueName}
`)}))
	id := f.create(t, "sam-parent", `
Transform: AWS::Serverless-2016-10-31
Resources:
  Child:
    Type: AWS::Serverless::Application
    Properties:
      Location: s3://templates/child.yaml
      Parameters: {Visibility: "75"}
      Tags: {team: platform}
Outputs:
  Name: {Value: !GetAtt Child.Outputs.QueueName}
`, samCapabilities...)
	stack := f.describe(t, id, "CREATE_COMPLETE")
	if got := outputValue(t, stack, "Name"); got != "nested-queue" {
		t.Fatalf("nested stack output = %q", got)
	}
	nested := f.resources(t, "sam-parent")["Child"]
	queue := f.resources(t, nested)["Queue"]
	attrs := checked[*sqs.GetQueueAttributesOutput](t)(sqs.NewFromConfig(f.cfg).GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{QueueUrl: aws.String(queue), AttributeNames: []sqstypes.QueueAttributeName{"VisibilityTimeout"}}))
	if attrs.Attributes["VisibilityTimeout"] != "75" {
		t.Errorf("the parameter didn't reach the nested stack: %v", attrs.Attributes)
	}
	described := checked[*cfn.DescribeStacksOutput](t)(f.client.DescribeStacks(ctx, &cfn.DescribeStacksInput{StackName: aws.String(nested)}))
	tags := map[string]string{}
	for _, tag := range described.Stacks[0].Tags {
		tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
	}
	if tags["lambda:createdBy"] != "SAM" || tags["team"] != "platform" || aws.ToString(described.Stacks[0].ParentId) != id {
		t.Errorf("nested stack tags = %v, parent %s", tags, aws.ToString(described.Stacks[0].ParentId))
	}
}

func TestSAMDomainMakesTheDomainMappingAndRecords(t *testing.T) {
	f := setup(t, nil)
	ctx := t.Context()
	dns := route53.NewFromConfig(f.cfg)
	zone := checked[*route53.CreateHostedZoneOutput](t)(dns.CreateHostedZone(ctx, &route53.CreateHostedZoneInput{Name: aws.String("example.com."), CallerReference: aws.String("sam")}))
	zoneID := strings.TrimPrefix(aws.ToString(zone.HostedZone.Id), "/hostedzone/")
	id := f.create(t, "sam-domain", `
Transform: AWS::Serverless-2016-10-31
Resources:
  Hello:
    Type: AWS::Serverless::Function
    Properties:
      Runtime: python3.13
      Handler: index.handler
      InlineCode: "def handler(event, context): return {'statusCode': 200}"
      Events:
        Get: {Type: Api, Properties: {Path: /hello, Method: get, RestApiId: !Ref Api}}
  Api:
    Type: AWS::Serverless::Api
    Properties:
      StageName: live
      Domain:
        DomainName: api.example.com
        CertificateArn: arn:aws:acm:us-east-1:000000000000:certificate/00000000-0000-0000-0000-000000000000
        BasePath: [/v1]
        Route53: {HostedZoneName: example.com.}
`, samCapabilities...)
	f.describe(t, id, "CREATE_COMPLETE")
	resources := f.resources(t, "sam-domain")
	gateway := apigateway.NewFromConfig(f.cfg)
	domain := checked[*apigateway.GetDomainNameOutput](t)(gateway.GetDomainName(ctx, &apigateway.GetDomainNameInput{DomainName: aws.String("api.example.com")}))
	mapping := checked[*apigateway.GetBasePathMappingOutput](t)(gateway.GetBasePathMapping(ctx, &apigateway.GetBasePathMappingInput{DomainName: aws.String("api.example.com"), BasePath: aws.String("v1")}))
	if aws.ToString(mapping.RestApiId) != resources["Api"] || aws.ToString(mapping.Stage) != "live" || aws.ToString(domain.RegionalDomainName) == "" {
		t.Fatalf("domain = %+v, mapping = %+v", domain, mapping)
	}
	records := checked[*route53.ListResourceRecordSetsOutput](t)(dns.ListResourceRecordSets(ctx, &route53.ListResourceRecordSetsInput{HostedZoneId: aws.String(zoneID)}))
	found := false
	for _, record := range records.ResourceRecordSets {
		if record.Type == route53types.RRTypeA && strings.TrimSuffix(aws.ToString(record.Name), ".") == "api.example.com" && record.AliasTarget != nil &&
			aws.ToString(record.AliasTarget.DNSName) != "" {
			found = strings.HasPrefix(strings.TrimSuffix(aws.ToString(record.AliasTarget.DNSName), "."), strings.TrimSuffix(aws.ToString(domain.RegionalDomainName), "."))
		}
	}
	if !found {
		t.Fatalf("no alias record to %s in %+v", aws.ToString(domain.RegionalDomainName), records.ResourceRecordSets)
	}
	checked[*cfn.DeleteStackOutput](t)(f.client.DeleteStack(ctx, &cfn.DeleteStackInput{StackName: aws.String("sam-domain")}))
	f.describe(t, id, "DELETE_COMPLETE")
	if _, err := gateway.GetDomainName(ctx, &apigateway.GetDomainNameInput{DomainName: aws.String("api.example.com")}); err == nil {
		t.Error("the domain name survived the stack")
	}
	after := checked[*route53.ListResourceRecordSetsOutput](t)(dns.ListResourceRecordSets(ctx, &route53.ListResourceRecordSetsInput{HostedZoneId: aws.String(zoneID)}))
	for _, record := range after.ResourceRecordSets {
		if record.Type == route53types.RRTypeA {
			t.Errorf("record %s survived the stack", aws.ToString(record.Name))
		}
	}
}
