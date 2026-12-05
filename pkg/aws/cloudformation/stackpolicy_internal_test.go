package cloudformation

import (
	"strings"
	"testing"
)

func TestStackPolicyRules(t *testing.T) {
	const policy = `{"Statement": [
	  {"Effect": "Allow", "Action": "Update:*", "Principal": "*", "NotResource": "LogicalResourceId/Db*"},
	  {"Effect": "Deny", "Action": "Update:Replace", "Principal": "*", "Resource": "*", "Condition": {"StringEquals": {"ResourceType": ["AWS::SQS::Queue"]}}},
	  {"Effect": "Allow", "Action": "Update:Modify", "Principal": "*", "Resource": "LogicalResourceId/Db?", "Condition": {"StringLike": {"ResourceType": ["AWS::Dynamo*"]}}}
	]}`
	p, err := parseStackPolicy(policy)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		action, id, kind, want string
	}{
		{"Update:Modify", "Web", "AWS::SQS::Queue", ""},
		{"Update:Replace", "Web", "AWS::SNS::Topic", ""},
		{"Update:Replace", "Web", "AWS::SQS::Queue", "Statement [#2] does not allow [Update:Replace] for resource [Web]"},
		{"Update:Delete", "Db1", "AWS::DynamoDB::Table", "Statement [#0] does not allow [Update:Delete] for resource [Db1]"},
		{"Update:Modify", "Db1", "AWS::DynamoDB::Table", ""},
		{"Update:Modify", "Db1", "AWS::SQS::Queue", "Statement [#0]"},
	} {
		err := p.check(test.action, test.id, test.kind)
		if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
			t.Errorf("%s %s (%s): error = %v, want %q", test.action, test.id, test.kind, err, test.want)
		}
	}
	var none *stackPolicy
	if err := none.check("Update:Delete", "Any", "AWS::SQS::Queue"); err != nil {
		t.Errorf("no policy denied an update: %v", err)
	}
}

func TestStackPolicyValidation(t *testing.T) {
	for name, body := range map[string]string{
		"not json":     "nope",
		"no statement": `{"Statement": []}`,
		"effect":       `{"Statement": [{"Effect": "Maybe", "Action": "Update:*", "Principal": "*", "Resource": "*"}]}`,
		"action":       `{"Statement": [{"Effect": "Allow", "Action": "Update:Everything", "Principal": "*", "Resource": "*"}]}`,
		"principal":    `{"Statement": [{"Effect": "Allow", "Action": "Update:*", "Principal": "me", "Resource": "*"}]}`,
		"resource":     `{"Statement": [{"Effect": "Allow", "Action": "Update:*", "Principal": "*"}]}`,
		"condition":    `{"Statement": [{"Effect": "Allow", "Action": "Update:*", "Principal": "*", "Resource": "*", "Condition": {"Bool": {"x": ["y"]}}}]}`,
	} {
		if _, err := parseStackPolicy(body); err == nil {
			t.Errorf("%s: accepted %s", name, body)
		}
	}
}
