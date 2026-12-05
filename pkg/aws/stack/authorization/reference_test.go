package authorization

import (
	"reflect"
	"strings"
	"testing"

	"gcp-local/pkg/aws/protocol"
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
	for service, operations := range apiGatewayMethods {
		for operation, method := range operations {
			if _, ok := reference["apigateway"][method]; !ok {
				t.Errorf("%s.%s maps to apigateway:%s, which isn't in the service reference", service, operation, method)
			}
		}
	}
}
