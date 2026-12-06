package template

import (
	"encoding/json"
	"strings"
	"testing"
)

func transformed(t *testing.T, body string, opts TransformOptions) map[string]any {
	t.Helper()
	out, err := Transform(body, opts)
	if err != nil {
		t.Fatal(err)
	}
	if out == "" {
		t.Fatal("Transform returned the template unchanged")
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(out); err != nil {
		t.Fatalf("processed template doesn't parse: %v\n%s", err, out)
	}
	return doc
}

func resourceTypes(doc map[string]any) map[string]string {
	types := map[string]string{}
	for id, r := range doc["Resources"].(map[string]any) {
		types[id] = r.(map[string]any)["Type"].(string)
	}
	return types
}

const samTemplate = `
Transform: AWS::Serverless-2016-10-31
Globals:
  Function:
    Runtime: python3.12
    Timeout: 5
    Environment:
      Variables: {STAGE: test}
Resources:
  Hello:
    Type: AWS::Serverless::Function
    Properties:
      Handler: app.handler
      CodeUri: s3://code/hello.zip
      Environment:
        Variables: {TABLE: !Ref Table}
      Policies:
        - DynamoDBCrudPolicy: {TableName: !Ref Table}
        - AWSLambdaVPCAccessExecutionRole
      Events:
        Get:
          Type: Api
          Properties: {Path: /hello/, Method: get}
        Jobs:
          Type: SQS
          Properties: {Queue: !GetAtt Queue.Arn, BatchSize: 5}
        Tick:
          Type: Schedule
          Properties: {Schedule: rate(5 minutes)}
  Table:
    Type: AWS::Serverless::SimpleTable
  Queue:
    Type: AWS::SQS::Queue
  Layer:
    Type: AWS::Serverless::LayerVersion
    Properties: {ContentUri: s3://code/layer.zip}
  Other:
    Type: AWS::Serverless::Function
    Properties:
      Handler: app.other
      InlineCode: "def handler(e, c): return 1"
      Layers: [!Ref Layer]
      AutoPublishAlias: live
Outputs:
  Url: {Value: !Sub "https://${ServerlessRestApi}.execute-api.${AWS::Region}.amazonaws.com/Prod/"}
`

func TestSAMExpandsToTheTranslatorsLogicalIDs(t *testing.T) {
	doc := transformed(t, samTemplate, TransformOptions{})
	types := resourceTypes(doc)
	layer := ""
	for id, kind := range types {
		if kind == "AWS::Lambda::LayerVersion" {
			layer = id
		}
	}
	if !strings.HasPrefix(layer, "Layer") || len(layer) != len("Layer")+10 {
		t.Fatalf("layer logical ID = %q, want Layer plus a 10 character hash", layer)
	}
	want := map[string]string{
		"Hello": "AWS::Lambda::Function", "HelloRole": "AWS::IAM::Role", "Table": "AWS::DynamoDB::Table", "Queue": "AWS::SQS::Queue",
		"HelloGetPermissionProd": "AWS::Lambda::Permission", "HelloJobs": "AWS::Lambda::EventSourceMapping",
		"HelloTick": "AWS::Events::Rule", "HelloTickPermission": "AWS::Lambda::Permission",
		"ServerlessRestApi": "AWS::ApiGateway::RestApi", "ServerlessRestApiProdStage": "AWS::ApiGateway::Stage",
		"Other": "AWS::Lambda::Function", "OtherRole": "AWS::IAM::Role", "OtherAliaslive": "AWS::Lambda::Alias",
	}
	for id, kind := range want {
		if types[id] != kind {
			t.Errorf("%s = %q, want %q (have %v)", id, types[id], kind, types)
		}
	}
	deployments := 0
	for id, kind := range types {
		if kind == "AWS::ApiGateway::Deployment" && strings.HasPrefix(id, "ServerlessRestApiDeployment") && len(id) == len("ServerlessRestApiDeployment")+10 {
			deployments++
		}
		if _, ok := want[id]; !ok && id != layer && kind != "AWS::ApiGateway::Deployment" && kind != "AWS::Lambda::Version" {
			t.Errorf("unexpected resource %s (%s)", id, kind)
		}
	}
	if deployments != 1 {
		t.Errorf("found %d deployments named like ServerlessRestApiDeployment<hash>, want 1", deployments)
	}
	resources := doc["Resources"].(map[string]any)
	hello := resources["Hello"].(map[string]any)["Properties"].(map[string]any)
	if hello["Runtime"] != "python3.12" || hello["Timeout"].(float64) != 5 {
		t.Errorf("globals not applied: %v", hello)
	}
	env := hello["Environment"].(map[string]any)["Variables"].(map[string]any)
	if env["STAGE"] != "test" || env["TABLE"] == nil {
		t.Errorf("environment variables not merged: %v", env)
	}
	if code := hello["Code"].(map[string]any); code["S3Bucket"] != "code" || code["S3Key"] != "hello.zip" {
		t.Errorf("code = %v", code)
	}
	role := resources["HelloRole"].(map[string]any)["Properties"].(map[string]any)
	managed := role["ManagedPolicyArns"].([]any)
	if len(managed) != 3 || managed[2] != "arn:aws:iam::aws:policy/service-role/AWSLambdaSQSQueueExecutionRole" {
		t.Errorf("managed policies = %v", managed)
	}
	if inline := role["Policies"].([]any); inline[0].(map[string]any)["PolicyName"] != "HelloRolePolicy0" {
		t.Errorf("inline policies = %v", inline)
	}
	if _, ok := doc["Transform"]; ok {
		t.Error("the processed template keeps its Transform")
	}
	source := resources["HelloGetPermissionProd"].(map[string]any)["Properties"].(map[string]any)["SourceArn"].(map[string]any)["Fn::Sub"].([]any)
	if source[0] != "arn:${AWS::Partition}:execute-api:${AWS::Region}:${AWS::AccountId}:${__ApiId__}/${__Stage__}/GET/hello" {
		t.Errorf("permission source ARN = %v", source[0])
	}
	if other := resources["Other"].(map[string]any)["Properties"].(map[string]any); other["Layers"].([]any)[0].(map[string]any)["Ref"] != layer {
		t.Errorf("layer reference = %v, want %s", other["Layers"], layer)
	}
}

func TestSAMRejectsLocalCodePaths(t *testing.T) {
	_, err := Transform(`
Transform: AWS::Serverless-2016-10-31
Resources:
  Fn:
    Type: AWS::Serverless::Function
    Properties: {Handler: a.b, Runtime: python3.12, CodeUri: ./src}
`, TransformOptions{})
	if err == nil || !strings.Contains(err.Error(), "Package the template first") || !strings.Contains(err.Error(), "Resource with id [Fn]") {
		t.Fatalf("error = %v", err)
	}
}

func TestSAMRejectsWhatItDoesNotEmulate(t *testing.T) {
	for name, body := range map[string]string{
		"property": "Resources: {Fn: {Type: AWS::Serverless::Function, Properties: {Handler: a.b, Runtime: x, InlineCode: x, DeploymentPreference: {Type: Linear10PercentEvery1Minute}}}}",
		"unknown":  "Resources: {Fn: {Type: AWS::Serverless::Function, Properties: {Handler: a.b, Runtime: x, InlineCode: x, Nope: 1}}}",
		"event":    "Resources: {Fn: {Type: AWS::Serverless::Function, Properties: {Handler: a.b, Runtime: x, InlineCode: x, Events: {E: {Type: IoTRule, Properties: {}}}}}}",
		"type":     "Resources: {App: {Type: AWS::Serverless::Application, Properties: {Location: {ApplicationId: arn, SemanticVersion: 1.0.0}}}}",
		"api":      "Resources: {Api: {Type: AWS::Serverless::Api, Properties: {StageName: p, Auth: {DefaultAuthorizer: x}}}}",
	} {
		if _, err := Transform("Transform: AWS::Serverless-2016-10-31\n"+body, TransformOptions{}); err == nil || !strings.Contains(err.Error(), "Invalid Serverless Application Specification document") {
			t.Errorf("%s: error = %v", name, err)
		}
	}
}

func TestForEachCreatesOneResourcePerItem(t *testing.T) {
	doc := transformed(t, `
Transform: AWS::LanguageExtensions
Parameters:
  Names: {Type: CommaDelimitedList, Default: "a-b,c"}
  Keep: {Type: String, Default: Retain}
Resources:
  Fn::ForEach::Queues:
    - Name
    - !Ref Names
    - Queue&{Name}:
        Type: AWS::SQS::Queue
        DeletionPolicy: !Ref Keep
        Properties: {QueueName: !Sub "q-${Name}"}
Outputs:
  Count: {Value: !Length [x, y, z]}
`, TransformOptions{Values: map[string]string{"Names": "a-b,c"}})
	resources := doc["Resources"].(map[string]any)
	if len(resources) != 2 || resources["Queueab"] == nil || resources["Queuec"] == nil {
		t.Fatalf("resources = %v", resources)
	}
	queue := resources["Queueab"].(map[string]any)
	if queue["DeletionPolicy"] != "Retain" || queue["Properties"].(map[string]any)["QueueName"].(map[string]any)["Fn::Sub"] != "q-a-b" {
		t.Errorf("queue = %v", queue)
	}
}

func TestForEachRefusesDuplicateIDs(t *testing.T) {
	_, err := Transform(`
Transform: AWS::LanguageExtensions
Resources:
  Fn::ForEach::Q:
    - N
    - [a, b]
    - Same: {Type: AWS::SQS::Queue}
`, TransformOptions{})
	if err == nil || !strings.Contains(err.Error(), "more than once") {
		t.Fatalf("error = %v", err)
	}
}

func TestIncludeReadsTheSnippetFromS3(t *testing.T) {
	fetched := ""
	doc := transformed(t, `
Resources:
  Fn::Transform: {Name: AWS::Include, Parameters: {Location: s3://snippets/resources.yaml}}
  Queue: {Type: AWS::SQS::Queue}
`, TransformOptions{Fetch: func(location string) (string, error) {
		fetched = location
		return "Bucket: {Type: AWS::S3::Bucket}\n", nil
	}})
	resources := doc["Resources"].(map[string]any)
	if fetched != "s3://snippets/resources.yaml" || resources["Bucket"] == nil || resources["Queue"] == nil {
		t.Fatalf("fetched %q, resources %v", fetched, resources)
	}
}

func TestUnknownTransformIsRefused(t *testing.T) {
	_, err := Transform("Transform: MyMacro\nResources: {A: {Type: T}}", TransformOptions{})
	if err == nil || !strings.Contains(err.Error(), "doesn't run the MyMacro transform") {
		t.Fatalf("error = %v", err)
	}
}

func TestEvaluatorLanguageExtensions(t *testing.T) {
	tpl, err := Parse(`
Mappings: {M: {a: {b: found}}}
Resources: {A: {Type: T}}
`)
	if err != nil {
		t.Fatal(err)
	}
	env := Environment{Template: tpl}
	for name, test := range map[string]struct {
		in   any
		want any
	}{
		"length":  {Object{"Fn::Length": []any{"a", "b"}}, 2},
		"json":    {Object{"Fn::ToJsonString": Object{"b": []any{1, "<x>"}, "a": true}}, `{"a":true,"b":[1,"<x>"]}`},
		"default": {Object{"Fn::FindInMap": []any{"M", "a", "zz", Object{"DefaultValue": "fallback"}}}, "fallback"},
		"found":   {Object{"Fn::FindInMap": []any{"M", "a", "b", Object{"DefaultValue": "fallback"}}}, "found"},
	} {
		got, err := env.Eval(test.in)
		if err != nil || got != test.want {
			t.Errorf("%s = %v, %v, want %v", name, got, err, test.want)
		}
	}
}
