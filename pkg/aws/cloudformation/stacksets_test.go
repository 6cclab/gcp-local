package cloudformation_test

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	cfn "github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
)

const fleetTemplate = `
Parameters:
  Timeout: {Type: Number, Default: 30}
Resources:
  Queue:
    Type: AWS::SQS::Queue
    Properties: {QueueName: fleet-queue, VisibilityTimeout: !Ref Timeout}
Outputs:
  Url: {Value: !Ref Queue}
`

func (f fixture) operation(t *testing.T, set, id string) *cfntypes.StackSetOperation {
	t.Helper()
	f.service.Drain()
	return checked[*cfn.DescribeStackSetOperationOutput](t)(f.client.DescribeStackSetOperation(t.Context(), &cfn.DescribeStackSetOperationInput{StackSetName: aws.String(set), OperationId: aws.String(id)})).StackSetOperation
}

func TestStackSetDeploysToTwoRegions(t *testing.T) {
	f := setup(t, nil)
	ctx := t.Context()
	const account = "111111111111"
	checked[*cfn.CreateStackSetOutput](t)(f.client.CreateStackSet(ctx, &cfn.CreateStackSetInput{StackSetName: aws.String("fleet"), TemplateBody: aws.String(fleetTemplate),
		Parameters: []cfntypes.Parameter{{ParameterKey: aws.String("Timeout"), ParameterValue: aws.String("30")}}}))
	_, err := f.client.CreateStackSet(ctx, &cfn.CreateStackSetInput{StackSetName: aws.String("fleet"), TemplateBody: aws.String(fleetTemplate)})
	if err == nil || !strings.Contains(err.Error(), "NameAlreadyExistsException") {
		t.Fatalf("second CreateStackSet error = %v", err)
	}

	created := checked[*cfn.CreateStackInstancesOutput](t)(f.client.CreateStackInstances(ctx, &cfn.CreateStackInstancesInput{StackSetName: aws.String("fleet"),
		Accounts: []string{account}, Regions: []string{"us-east-1", "eu-west-1"}}))
	op := f.operation(t, "fleet", aws.ToString(created.OperationId))
	if op.Status != cfntypes.StackSetOperationStatusSucceeded || op.Action != cfntypes.StackSetOperationActionCreate {
		t.Fatalf("operation = %s %s", op.Action, op.Status)
	}
	results := checked[*cfn.ListStackSetOperationResultsOutput](t)(f.client.ListStackSetOperationResults(ctx, &cfn.ListStackSetOperationResultsInput{StackSetName: aws.String("fleet"), OperationId: created.OperationId}))
	if len(results.Summaries) != 2 || results.Summaries[0].Status != cfntypes.StackSetOperationResultStatusSucceeded {
		t.Fatalf("operation results = %+v", results.Summaries)
	}
	instances := checked[*cfn.ListStackInstancesOutput](t)(f.client.ListStackInstances(ctx, &cfn.ListStackInstancesInput{StackSetName: aws.String("fleet")}))
	if len(instances.Summaries) != 2 {
		t.Fatalf("stack instances = %+v", instances.Summaries)
	}

	// Each instance is a stack in its own account and region.
	inRegion := func(region string) aws.Config {
		cfg := f.cfg
		cfg.Region = region
		cfg.Credentials = credentials.NewStaticCredentialsProvider(account, "secret", "")
		return cfg
	}
	stackIDs := map[string]*string{}
	for _, instance := range instances.Summaries {
		stackIDs[aws.ToString(instance.Region)] = instance.StackId
		if instance.Status != cfntypes.StackInstanceStatusCurrent || instance.StackInstanceStatus.DetailedStatus != cfntypes.StackInstanceDetailedStatusSucceeded ||
			aws.ToString(instance.Account) != account {
			t.Errorf("instance = %+v", instance)
		}
		region := aws.ToString(instance.Region)
		stacks := checked[*cfn.DescribeStacksOutput](t)(cfn.NewFromConfig(inRegion(region)).DescribeStacks(ctx, &cfn.DescribeStacksInput{StackName: instance.StackId}))
		if len(stacks.Stacks) != 1 || stacks.Stacks[0].StackStatus != cfntypes.StackStatusCreateComplete || !strings.HasPrefix(aws.ToString(stacks.Stacks[0].StackName), "StackSet-fleet-") ||
			!strings.Contains(aws.ToString(instance.StackId), ":"+region+":"+account+":stack/") {
			t.Errorf("stack of the %s instance = %+v", region, stacks.Stacks)
		}
	}
	timeout := func(region string) string {
		t.Helper()
		client := sqs.NewFromConfig(inRegion(region))
		url := checked[*sqs.GetQueueUrlOutput](t)(client.GetQueueUrl(ctx, &sqs.GetQueueUrlInput{QueueName: aws.String("fleet-queue")})).QueueUrl
		return checked[*sqs.GetQueueAttributesOutput](t)(client.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{QueueUrl: url,
			AttributeNames: []sqstypes.QueueAttributeName{"VisibilityTimeout"}})).Attributes["VisibilityTimeout"]
	}
	if timeout("us-east-1") != "30" || timeout("eu-west-1") != "30" {
		t.Fatal("the queues are missing from one of the regions")
	}

	// A new template version updates every instance.
	updated := checked[*cfn.UpdateStackSetOutput](t)(f.client.UpdateStackSet(ctx, &cfn.UpdateStackSetInput{StackSetName: aws.String("fleet"), TemplateBody: aws.String(fleetTemplate),
		Parameters: []cfntypes.Parameter{{ParameterKey: aws.String("Timeout"), ParameterValue: aws.String("45")}}}))
	if op := f.operation(t, "fleet", aws.ToString(updated.OperationId)); op.Status != cfntypes.StackSetOperationStatusSucceeded {
		t.Fatalf("update operation = %s (%s)", op.Status, aws.ToString(op.StatusReason))
	}
	if timeout("us-east-1") != "45" || timeout("eu-west-1") != "45" {
		t.Error("the update didn't reach the regions")
	}
	// An override changes one instance only.
	checked[*cfn.UpdateStackInstancesOutput](t)(f.client.UpdateStackInstances(ctx, &cfn.UpdateStackInstancesInput{StackSetName: aws.String("fleet"), Accounts: []string{account}, Regions: []string{"eu-west-1"},
		ParameterOverrides: []cfntypes.Parameter{{ParameterKey: aws.String("Timeout"), ParameterValue: aws.String("60")}}}))
	f.service.Drain()
	if timeout("us-east-1") != "45" || timeout("eu-west-1") != "60" {
		t.Errorf("override: us-east-1 %s, eu-west-1 %s", timeout("us-east-1"), timeout("eu-west-1"))
	}
	operations := checked[*cfn.ListStackSetOperationsOutput](t)(f.client.ListStackSetOperations(ctx, &cfn.ListStackSetOperationsInput{StackSetName: aws.String("fleet")}))
	if len(operations.Summaries) != 3 || operations.Summaries[0].Action != cfntypes.StackSetOperationActionUpdate {
		t.Errorf("operations = %+v", operations.Summaries)
	}

	_, err = f.client.DeleteStackSet(ctx, &cfn.DeleteStackSetInput{StackSetName: aws.String("fleet")})
	if err == nil || !strings.Contains(err.Error(), "StackSetNotEmptyException") {
		t.Fatalf("DeleteStackSet with instances error = %v", err)
	}
	removed := checked[*cfn.DeleteStackInstancesOutput](t)(f.client.DeleteStackInstances(ctx, &cfn.DeleteStackInstancesInput{StackSetName: aws.String("fleet"),
		Accounts: []string{account}, Regions: []string{"us-east-1", "eu-west-1"}, RetainStacks: aws.Bool(false)}))
	if op := f.operation(t, "fleet", aws.ToString(removed.OperationId)); op.Status != cfntypes.StackSetOperationStatusSucceeded {
		t.Fatalf("delete operation = %s", op.Status)
	}
	stacks := checked[*cfn.DescribeStacksOutput](t)(cfn.NewFromConfig(inRegion("eu-west-1")).DescribeStacks(ctx, &cfn.DescribeStacksInput{StackName: stackIDs["eu-west-1"]}))
	if stacks.Stacks[0].StackStatus != cfntypes.StackStatusDeleteComplete {
		t.Errorf("deleted instance's stack = %s", stacks.Stacks[0].StackStatus)
	}
	checked[*cfn.DeleteStackSetOutput](t)(f.client.DeleteStackSet(ctx, &cfn.DeleteStackSetInput{StackSetName: aws.String("fleet")}))
	if _, err := f.client.DescribeStackSet(ctx, &cfn.DescribeStackSetInput{StackSetName: aws.String("fleet")}); err == nil || !strings.Contains(err.Error(), "StackSetNotFoundException") {
		t.Errorf("DescribeStackSet after delete error = %v", err)
	}
}

func TestStackSetOperationReportsAFailedInstance(t *testing.T) {
	f := setup(t, nil)
	ctx := t.Context()
	checked[*cfn.CreateStackSetOutput](t)(f.client.CreateStackSet(ctx, &cfn.CreateStackSetInput{StackSetName: aws.String("broken"), TemplateBody: aws.String(
		"Resources: {Bad: {Type: 'AWS::X::Y'}}")}))
	created := checked[*cfn.CreateStackInstancesOutput](t)(f.client.CreateStackInstances(ctx, &cfn.CreateStackInstancesInput{StackSetName: aws.String("broken"),
		Accounts: []string{"111111111111"}, Regions: []string{"us-east-1", "us-west-2"}}))
	op := f.operation(t, "broken", aws.ToString(created.OperationId))
	if op.Status != cfntypes.StackSetOperationStatusFailed {
		t.Fatalf("operation = %s", op.Status)
	}
	results := checked[*cfn.ListStackSetOperationResultsOutput](t)(f.client.ListStackSetOperationResults(ctx, &cfn.ListStackSetOperationResultsInput{StackSetName: aws.String("broken"), OperationId: created.OperationId}))
	// With no failure tolerance the first failure cancels the other region.
	if len(results.Summaries) != 2 || results.Summaries[0].Status != cfntypes.StackSetOperationResultStatusFailed || results.Summaries[1].Status != cfntypes.StackSetOperationResultStatusCancelled {
		t.Fatalf("results = %+v", results.Summaries)
	}
	instance := checked[*cfn.DescribeStackInstanceOutput](t)(f.client.DescribeStackInstance(ctx, &cfn.DescribeStackInstanceInput{StackSetName: aws.String("broken"),
		StackInstanceAccount: aws.String("111111111111"), StackInstanceRegion: aws.String("us-east-1")})).StackInstance
	if instance.Status != cfntypes.StackInstanceStatusOutdated || instance.StackInstanceStatus.DetailedStatus != cfntypes.StackInstanceDetailedStatusFailed ||
		!strings.Contains(aws.ToString(instance.StatusReason), "aws-local doesn't support resource type AWS::X::Y") {
		t.Errorf("instance = %+v", instance)
	}
}
