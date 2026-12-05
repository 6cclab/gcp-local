package cloudformation_test

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	cfn "github.com/aws/aws-sdk-go-v2/service/cloudformation"
)

const protectedPolicy = `{"Statement": [
  {"Effect": "Allow", "Action": "Update:*", "Principal": "*", "Resource": "*"},
  {"Effect": "Deny", "Action": ["Update:Replace", "Update:Delete", "Update:Modify"], "Principal": "*", "Resource": "LogicalResourceId/Protected"}
]}`

const policyTemplate = `
Resources:
  Protected: {Type: AWS::SQS::Queue, Properties: {VisibilityTimeout: 30}}
  Free: {Type: AWS::SQS::Queue, Properties: {VisibilityTimeout: 30}}
`

func updateFailure(t *testing.T, f fixture, name string) string {
	t.Helper()
	events := checked[*cfn.DescribeStackEventsOutput](t)(f.client.DescribeStackEvents(t.Context(), &cfn.DescribeStackEventsInput{StackName: aws.String(name)}))
	for _, e := range events.StackEvents {
		if e.ResourceStatus == "UPDATE_FAILED" {
			return aws.ToString(e.ResourceStatusReason)
		}
	}
	return ""
}

func TestStackPolicyBlocksAnUpdateAndRollsBack(t *testing.T) {
	f := setup(t, nil)
	ctx := t.Context()
	checked[*cfn.CreateStackOutput](t)(f.client.CreateStack(ctx, &cfn.CreateStackInput{StackName: aws.String("guarded"), TemplateBody: aws.String(policyTemplate), StackPolicyBody: aws.String(protectedPolicy)}))
	f.describe(t, "guarded", "CREATE_COMPLETE")
	got := checked[*cfn.GetStackPolicyOutput](t)(f.client.GetStackPolicy(ctx, &cfn.GetStackPolicyInput{StackName: aws.String("guarded")}))
	if aws.ToString(got.StackPolicyBody) != protectedPolicy {
		t.Fatalf("GetStackPolicy = %s", aws.ToString(got.StackPolicyBody))
	}
	before := f.resources(t, "guarded")

	// The unprotected queue changes first in the same update; the rollback puts it back.
	changed := strings.NewReplacer("VisibilityTimeout: 30", "VisibilityTimeout: 31").Replace(policyTemplate)
	checked[*cfn.UpdateStackOutput](t)(f.client.UpdateStack(ctx, &cfn.UpdateStackInput{StackName: aws.String("guarded"), TemplateBody: aws.String(changed)}))
	f.describe(t, "guarded", "UPDATE_ROLLBACK_COMPLETE")
	reason := updateFailure(t, f, "guarded")
	if !strings.Contains(reason, "Action denied by stack policy: Statement [#2] does not allow [Update:Modify] for resource [Protected]") {
		t.Errorf("failure reason = %q", reason)
	}
	if after := f.resources(t, "guarded"); after["Protected"] != before["Protected"] || after["Free"] != before["Free"] {
		t.Errorf("rollback changed resources: %v -> %v", before, after)
	}

	// Replacing needs Update:Replace, and dropping the queue needs Update:Delete.
	checked[*cfn.UpdateStackOutput](t)(f.client.UpdateStack(ctx, &cfn.UpdateStackInput{StackName: aws.String("guarded"), TemplateBody: aws.String("Resources: {Free: {Type: AWS::SQS::Queue, Properties: {VisibilityTimeout: 30}}}")}))
	f.describe(t, "guarded", "UPDATE_ROLLBACK_COMPLETE")
	if reason := updateFailure(t, f, "guarded"); !strings.Contains(reason, "[Update:Delete] for resource [Protected]") {
		t.Errorf("delete failure reason = %q", reason)
	}
	if len(f.resources(t, "guarded")) != 2 {
		t.Error("a denied delete removed a resource")
	}

	// The unprotected queue alone can change.
	free := strings.Replace(policyTemplate, "Free: {Type: AWS::SQS::Queue, Properties: {VisibilityTimeout: 30}}", "Free: {Type: AWS::SQS::Queue, Properties: {VisibilityTimeout: 35}}", 1)
	checked[*cfn.UpdateStackOutput](t)(f.client.UpdateStack(ctx, &cfn.UpdateStackInput{StackName: aws.String("guarded"), TemplateBody: aws.String(free)}))
	f.describe(t, "guarded", "UPDATE_COMPLETE")

	// A temporary policy replaces the stack policy for one update.
	checked[*cfn.UpdateStackOutput](t)(f.client.UpdateStack(ctx, &cfn.UpdateStackInput{StackName: aws.String("guarded"), TemplateBody: aws.String(changed),
		StackPolicyDuringUpdateBody: aws.String(`{"Statement": [{"Effect": "Allow", "Action": "Update:*", "Principal": "*", "Resource": "*"}]}`)}))
	f.describe(t, "guarded", "UPDATE_COMPLETE")
	got = checked[*cfn.GetStackPolicyOutput](t)(f.client.GetStackPolicy(ctx, &cfn.GetStackPolicyInput{StackName: aws.String("guarded")}))
	if aws.ToString(got.StackPolicyBody) != protectedPolicy {
		t.Error("the temporary policy replaced the stack's policy")
	}
}

func TestSetStackPolicyAppliesToTheNextUpdate(t *testing.T) {
	f := setup(t, nil)
	ctx := t.Context()
	f.create(t, "open", policyTemplate)
	f.describe(t, "open", "CREATE_COMPLETE")
	checked[*cfn.UpdateStackOutput](t)(f.client.UpdateStack(ctx, &cfn.UpdateStackInput{StackName: aws.String("open"), TemplateBody: aws.String(strings.Replace(policyTemplate, "30", "31", 1))}))
	f.describe(t, "open", "UPDATE_COMPLETE")
	checked[*cfn.SetStackPolicyOutput](t)(f.client.SetStackPolicy(ctx, &cfn.SetStackPolicyInput{StackName: aws.String("open"), StackPolicyBody: aws.String(`{"Statement": [{"Effect": "Deny", "Action": "Update:*", "Principal": "*", "Resource": "*"}]}`)}))
	checked[*cfn.UpdateStackOutput](t)(f.client.UpdateStack(ctx, &cfn.UpdateStackInput{StackName: aws.String("open"), TemplateBody: aws.String(strings.Replace(policyTemplate, "30", "32", 1))}))
	f.describe(t, "open", "UPDATE_ROLLBACK_COMPLETE")
	// With no statement that allows it, the update is denied.
	if reason := updateFailure(t, f, "open"); !strings.Contains(reason, "Action denied by stack policy") {
		t.Errorf("failure reason = %q", reason)
	}
	_, err := f.client.SetStackPolicy(ctx, &cfn.SetStackPolicyInput{StackName: aws.String("open"), StackPolicyBody: aws.String(`{"Statement": [{"Effect": "Maybe"}]}`)})
	if err == nil || !strings.Contains(err.Error(), "Error validating stack policy") {
		t.Errorf("invalid policy error = %v", err)
	}
}
