package authorization

import (
	"reflect"
	"testing"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func TestSSMResourceAliases(t *testing.T) {
	caller := protocol.Caller{Account: "000000000000", Region: "us-east-1"}
	for _, test := range []struct {
		action string
		fields map[string]any
		want   []string
	}{
		{"ssm:SendCommand", map[string]any{"DocumentName": "AWS-RunShellScript", "InstanceIds": []string{"i-one"}}, []string{
			"arn:aws:ec2:us-east-1:000000000000:instance/i-one",
			"arn:aws:ssm:us-east-1::document/AWS-RunShellScript",
		}},
		{"ssm:CreateAssociation", map[string]any{"Name": "example", "Targets": []any{map[string]any{
			"Key": "InstanceIds", "Values": []any{"i-two", "mi-three"},
		}}}, []string{
			"arn:aws:ec2:us-east-1:000000000000:instance/i-two",
			"arn:aws:ssm:us-east-1:000000000000:document/example",
			"arn:aws:ssm:us-east-1:000000000000:managed-instance/mi-three",
		}},
		{"ssm:StartSession", map[string]any{"Target": "i-one"}, []string{"arn:aws:ec2:us-east-1:000000000000:instance/i-one"}},
	} {
		if got := Resources(test.action, caller, test.fields); !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s resources = %v, want %v", test.action, got, test.want)
		}
	}
}
