package stack_test

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	cfn "github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"

	"github.com/6cclab/stackyard/pkg/aws/cloudformation"
	"github.com/6cclab/stackyard/pkg/aws/stack"
)

const samTable = `
Transform: AWS::Serverless-2016-10-31
Resources:
  Table:
    Type: AWS::Serverless::SimpleTable
    Properties: {TableName: sam-table}
`

const samFunction = `
Transform: AWS::Serverless-2016-10-31
Resources:
  Fn:
    Type: AWS::Serverless::Function
    Properties:
      Handler: index.handler
      Runtime: python3.13
      InlineCode: "def handler(event, context): return event"
      Events:
        Get: {Type: Api, Properties: {Path: /hi, Method: get}}
`

// Resources a transform expands to are created as the stack's identity, so
// IAM decides on each of them.
func TestCloudFormationAuthorizesExpandedTransformResources(t *testing.T) {
	e := openIAM(t, "enforce", nil)
	ctx := t.Context()
	arn, config := e.user(t, `{"Statement":`+stackPermissions+`}`)
	client := cfnClient(e, config)
	out := mustOK[*cfn.CreateStackOutput](t)(client.CreateStack(ctx, &cfn.CreateStackInput{StackName: aws.String("sam-denied"), TemplateBody: aws.String(samTable),
		Capabilities: []cfntypes.Capability{cfntypes.CapabilityCapabilityAutoExpand}}))
	stack.Get[*cloudformation.Service](e.stack, "cloudformation").Drain()
	got := mustOK[*cfn.DescribeStacksOutput](t)(client.DescribeStacks(ctx, &cfn.DescribeStacksInput{StackName: out.StackId})).Stacks[0]
	if got.StackStatus != cfntypes.StackStatusRollbackComplete {
		t.Fatalf("stack status = %s (%s)", got.StackStatus, aws.ToString(got.StackStatusReason))
	}
	want := denied(arn, "dynamodb:CreateTable", "arn:aws:dynamodb:us-east-1:000000000000:table/sam-table", "identity")
	events := mustOK[*cfn.DescribeStackEventsOutput](t)(client.DescribeStackEvents(ctx, &cfn.DescribeStackEventsInput{StackName: out.StackId})).StackEvents
	reason := ""
	for _, event := range events {
		if aws.ToString(event.LogicalResourceId) == "Table" && event.ResourceStatus == cfntypes.ResourceStatusCreateFailed {
			reason = aws.ToString(event.ResourceStatusReason)
		}
	}
	if reason != want {
		t.Fatalf("Table status reason = %q, want %q", reason, want)
	}

	// The account root can create everything the SAM function expands to.
	root := cfnClient(e, e.edge.Config())
	out = mustOK[*cfn.CreateStackOutput](t)(root.CreateStack(ctx, &cfn.CreateStackInput{StackName: aws.String("sam-root"), TemplateBody: aws.String(samFunction),
		Capabilities: []cfntypes.Capability{cfntypes.CapabilityCapabilityIam, cfntypes.CapabilityCapabilityAutoExpand}}))
	checkStack(t, e.stack, root, *out.StackId, "CREATE_COMPLETE", "")
	resources := mustOK[*cfn.ListStackResourcesOutput](t)(root.ListStackResources(ctx, &cfn.ListStackResourcesInput{StackName: out.StackId}))
	if len(resources.StackResourceSummaries) != 6 {
		t.Errorf("stack has %d resources, want the function, its role and permission, and the API's three", len(resources.StackResourceSummaries))
	}
}

// A stack set instance deploys as the root of its account, so the caller
// needs no permission for the resources, only for the stack set operations.
func TestStackSetInstancesDeployAsTheAccountRoot(t *testing.T) {
	e := openIAM(t, "enforce", nil)
	ctx := t.Context()
	_, config := e.user(t, `{"Statement":{"Effect":"Allow","Action":"cloudformation:*","Resource":"*"}}`)
	client := cfnClient(e, config)
	mustOK[*cfn.CreateStackSetOutput](t)(client.CreateStackSet(ctx, &cfn.CreateStackSetInput{StackSetName: aws.String("fleet"), TemplateBody: aws.String(stackResources)}))
	created := mustOK[*cfn.CreateStackInstancesOutput](t)(client.CreateStackInstances(ctx, &cfn.CreateStackInstancesInput{StackSetName: aws.String("fleet"),
		Accounts: []string{"222222222222"}, Regions: []string{"us-east-1", "us-west-2"}}))
	stack.Get[*cloudformation.Service](e.stack, "cloudformation").Drain()
	op := mustOK[*cfn.DescribeStackSetOperationOutput](t)(client.DescribeStackSetOperation(ctx, &cfn.DescribeStackSetOperationInput{StackSetName: aws.String("fleet"), OperationId: created.OperationId})).StackSetOperation
	if op.Status != cfntypes.StackSetOperationStatusSucceeded {
		results := mustOK[*cfn.ListStackSetOperationResultsOutput](t)(client.ListStackSetOperationResults(ctx, &cfn.ListStackSetOperationResultsInput{StackSetName: aws.String("fleet"), OperationId: created.OperationId}))
		for _, r := range results.Summaries {
			t.Logf("%s %s %s %s", aws.ToString(r.Account), aws.ToString(r.Region), r.Status, aws.ToString(r.StatusReason))
		}
		t.Fatalf("operation = %s (%s)", op.Status, aws.ToString(op.StatusReason))
	}
}
