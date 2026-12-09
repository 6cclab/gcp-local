package authorization

import (
	"reflect"
	"strings"
	"testing"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func TestResolvedResources(t *testing.T) {
	tests := []struct {
		service, operation, action string
		input                      map[string]any
		resources                  []string
	}{
		{"s3", "ListObjectsV2", "s3:ListBucket", map[string]any{"Bucket": "data"}, []string{"arn:aws:s3:::data"}},
		{"s3", "HeadObject", "s3:GetObject", map[string]any{"Bucket": "data", "Key": "objects/item"}, []string{"arn:aws:s3:::data/objects/item"}},
		{"sqs", "SendMessageBatch", "sqs:SendMessage", map[string]any{"QueueUrl": "http://localhost:4566/111111111111/jobs"}, []string{"arn:aws:sqs:us-east-1:111111111111:jobs"}},
		{"lambda", "Invoke", "lambda:InvokeFunction", map[string]any{"FunctionName": "arn:aws:lambda:us-east-1:111111111111:function:render", "Qualifier": "prod"}, []string{"arn:aws:lambda:us-east-1:111111111111:function:render:prod"}},
		{"dynamodb", "BatchGetItem", "dynamodb:BatchGetItem", map[string]any{"RequestItems": map[string]any{"example": nil, "other": nil}}, []string{"arn:aws:dynamodb:us-east-1:000000000000:table/example", "arn:aws:dynamodb:us-east-1:000000000000:table/other"}},
		{"events", "PutTargets", "events:PutTargets", map[string]any{"Rule": "weekly", "EventBusName": "custom"}, []string{"arn:aws:events:us-east-1:000000000000:rule/custom/weekly"}},
		{"monitoring", "DeleteAlarms", "cloudwatch:DeleteAlarms", map[string]any{"AlarmNames": []string{"one", "two"}}, []string{"arn:aws:cloudwatch:us-east-1:000000000000:alarm:one", "arn:aws:cloudwatch:us-east-1:000000000000:alarm:two"}},
	}
	caller := protocol.Caller{Account: "000000000000", Region: "us-east-1"}
	for _, tt := range tests {
		t.Run(tt.service+"/"+tt.operation, func(t *testing.T) {
			action, ok := Action(tt.service, tt.operation)
			if !ok || action != tt.action {
				t.Fatalf("action = %s, %t, want %s", action, ok, tt.action)
			}
			if got := Resources(action, caller, tt.input); !reflect.DeepEqual(got, tt.resources) {
				t.Errorf("resources = %v, want %v", got, tt.resources)
			}
		})
	}
}

func TestPartiQLResources(t *testing.T) {
	for _, tt := range []struct{ statement, action, table, index string }{
		{`SELECT note, 'words FROM elsewhere' FROM "records"."created-index" WHERE id=1`, "dynamodb:PartiQLSelect", "records", "created-index"},
		{`INSERT INTO "records" VALUE {'id':1}`, "dynamodb:PartiQLInsert", "records", ""},
		{`UPDATE records SET value='new' WHERE id=1;`, "dynamodb:PartiQLUpdate", "records", ""},
		{`DELETE FROM records WHERE id=1`, "dynamodb:PartiQLDelete", "records", ""},
	} {
		check, ok := partiQLCheck(tt.statement)
		if !ok || check.Action != tt.action || check.Fields["TableName"] != tt.table {
			t.Errorf("%q: %+v, %t", tt.statement, check, ok)
		}
		if tt.index != "" && check.Fields["IndexName"] != tt.index {
			t.Errorf("%q: index = %v", tt.statement, check.Fields["IndexName"])
		}
	}
	for _, statement := range []string{"SELECT * FROM", "SELECT * FROM A JOIN B", "UPDATE A SET n=1; DELETE FROM B"} {
		if _, ok := partiQLCheck(statement); ok {
			t.Errorf("accepted ambiguous or incomplete statement %q", statement)
		}
	}
}

// Every hand-written alias and API Gateway method names an action AWS's
// service reference lists, so a typo can't grant or deny the wrong thing.
func TestAliasesNameRealActions(t *testing.T) {
	for service, operations := range aliases {
		for operation, action := range operations {
			prefix, name, _ := strings.Cut(action, ":")
			if _, ok := reference[prefix][name]; !ok {
				t.Errorf("%s.%s maps to %s, which isn't in the service reference", service, operation, action)
			}
		}
	}
	for service, operations := range apiGatewayRoutes {
		for operation, route := range operations {
			if _, ok := reference["apigateway"][route.Method]; !ok {
				t.Errorf("%s.%s maps to apigateway:%s, which isn't in the service reference", service, operation, route.Method)
			}
		}
	}
}

func TestAPIGatewayResource(t *testing.T) {
	caller := protocol.Caller{Account: "000000000000", Region: "eu-west-1"}
	for _, test := range []struct {
		service, operation string
		fields             map[string]any
		want               string
	}{
		{"apigateway", "GetRestApis", nil, "arn:aws:apigateway:eu-west-1::/restapis"},
		{"apigateway", "GetResource", map[string]any{"restApiId": "abc123", "resourceId": "r1"}, "arn:aws:apigateway:eu-west-1::/restapis/abc123/resources/r1"},
		{"apigatewayv2", "GetRoute", map[string]any{"ApiId": "h7", "RouteId": "x9"}, "arn:aws:apigateway:eu-west-1::/v2/apis/h7/routes/x9"},
		{"apigateway", "TagResource", map[string]any{"resourceArn": "arn:aws:apigateway:eu-west-1::/restapis/abc123"}, "arn:aws:apigateway:eu-west-1::/restapis/abc123"},
		{"apigateway", "GetRestApi", map[string]any{}, "arn:aws:apigateway:eu-west-1::/restapis/*"},
	} {
		got, ok := APIGatewayResource(test.service, test.operation, caller, test.fields)
		if !ok || got != test.want {
			t.Errorf("%s.%s = %q, %v; want %q", test.service, test.operation, got, ok, test.want)
		}
	}
	if _, ok := APIGatewayResource("sqs", "SendMessage", caller, nil); ok {
		t.Error("an SQS operation got an API Gateway resource")
	}
}

// A CloudFormation call naming a stack acts on stack/NAME/*; one naming
// none (a list) acts on *.
func TestCloudFormationStackResource(t *testing.T) {
	caller := protocol.Caller{Account: "000000000000", Region: "us-east-1"}
	if got := Resources("cloudformation:CreateStack", caller, map[string]any{"StackName": "app"}); !reflect.DeepEqual(got, []string{"arn:aws:cloudformation:us-east-1:000000000000:stack/app/*"}) {
		t.Errorf("CreateStack resources = %v", got)
	}
	if got := Resources("cloudformation:DescribeStacks", caller, map[string]any{}); !reflect.DeepEqual(got, []string{"*"}) {
		t.Errorf("DescribeStacks without a name = %v", got)
	}
}

// RDS requests name resources by their API fields; the service reference
// uses its own placeholder names, which the aliases bridge.
func TestRDSResources(t *testing.T) {
	caller := protocol.Caller{Account: "000000000000", Region: "us-east-1"}
	got := Resources("rds:CreateDBInstance", caller, map[string]any{"DBInstanceIdentifier": "orders", "DBParameterGroupName": "tuned"})
	want := []string{"arn:aws:rds:us-east-1:000000000000:db:orders", "arn:aws:rds:us-east-1:000000000000:pg:tuned"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("CreateDBInstance resources = %v, want %v", got, want)
	}
	got = Resources("rds:CopyDBSnapshot", caller, map[string]any{"SourceDBSnapshotIdentifier": "a", "TargetDBSnapshotIdentifier": "b"})
	if !reflect.DeepEqual(got, []string{"arn:aws:rds:us-east-1:000000000000:snapshot:b"}) {
		t.Errorf("CopyDBSnapshot resources = %v", got)
	}
}

// ECS names task definitions as family, family:revision or an ARN, and
// tasks by ID or ARN, while the service reference splits them.
func TestECSResources(t *testing.T) {
	caller := protocol.Caller{Account: "000000000000", Region: "us-east-1"}
	got := Resources("ecs:RunTask", caller, map[string]any{"taskDefinition": "web:3", "cluster": "prod"})
	if !reflect.DeepEqual(got, []string{"arn:aws:ecs:us-east-1:000000000000:task-definition/web:3"}) {
		t.Errorf("RunTask resources = %v", got)
	}
	got = Resources("ecs:StopTask", caller, map[string]any{"task": "arn:aws:ecs:us-east-1:000000000000:task/prod/abc123", "cluster": "prod"})
	if !reflect.DeepEqual(got, []string{"arn:aws:ecs:us-east-1:000000000000:task/prod/abc123"}) {
		t.Errorf("StopTask resources = %v", got)
	}
}

// EC2 requests take ID lists where the service reference names singular IDs.
func TestEC2Resources(t *testing.T) {
	caller := protocol.Caller{Account: "000000000000", Region: "us-east-1"}
	got := Resources("ec2:TerminateInstances", caller, map[string]any{"InstanceIds": []any{"i-0123456789abcdef0", "i-0fedcba9876543210"}})
	want := []string{"arn:aws:ec2:us-east-1:000000000000:instance/i-0123456789abcdef0", "arn:aws:ec2:us-east-1:000000000000:instance/i-0fedcba9876543210"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("TerminateInstances resources = %v, want %v", got, want)
	}
	got = Resources("ec2:AuthorizeSecurityGroupIngress", caller, map[string]any{"GroupId": "sg-1"})
	if !reflect.DeepEqual(got, []string{"arn:aws:ec2:us-east-1:000000000000:security-group/sg-1"}) {
		t.Errorf("AuthorizeSecurityGroupIngress resources = %v", got)
	}
}

// Route 53 IDs arrive with a "/hostedzone/" style prefix, and tag operations
// name the resource type, so only that type's ARN is checked.
func TestRoute53Resources(t *testing.T) {
	caller := protocol.Caller{Account: "000000000000", Region: "us-east-1"}
	in := map[string]any{"Id": "/hostedzone/Z123"}
	if got := Resources("route53:GetHostedZone", caller, resourceFields("route53", "GetHostedZone", in)); !reflect.DeepEqual(got, []string{"arn:aws:route53:::hostedzone/Z123"}) {
		t.Errorf("GetHostedZone resources = %v", got)
	}
	tags := map[string]any{"ResourceType": "healthcheck", "ResourceId": "hc-1"}
	if got := Resources("route53:ChangeTagsForResource", caller, resourceFields("route53", "ChangeTagsForResource", tags)); !reflect.DeepEqual(got, []string{"arn:aws:route53:::healthcheck/hc-1"}) {
		t.Errorf("ChangeTagsForResource resources = %v", got)
	}
}
