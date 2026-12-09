package stack_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	cfn "github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/sqs"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/cloudformation"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

const stackResources = `Resources:
  Queue:
    Type: AWS::SQS::Queue
    Properties:
      QueueName: stack-queue
  Topic:
    Type: AWS::SNS::Topic
    DependsOn: Queue
    Properties:
      TopicName: stack-topic
`

const stackPermissions = `{"Effect":"Allow","Action":["cloudformation:*","sqs:*"],"Resource":"*"}`

func cfnClient(e iamTest, cfg aws.Config) *cfn.Client {
	return cfn.NewFromConfig(cfg, func(o *cfn.Options) { o.HTTPSignerV4 = e.signer })
}

func checkStack(t *testing.T, service *stack.Stack, client *cfn.Client, id, status, denial string) {
	t.Helper()
	stack.Get[*cloudformation.Service](service, "cloudformation").Drain()
	got := mustOK[*cfn.DescribeStacksOutput](t)(client.DescribeStacks(t.Context(), &cfn.DescribeStacksInput{StackName: &id})).Stacks[0]
	if string(got.StackStatus) != status {
		t.Fatalf("stack status = %s (%s), want %s", got.StackStatus, aws.ToString(got.StackStatusReason), status)
	}
	if denial == "" {
		return
	}
	events := mustOK[*cfn.DescribeStackEventsOutput](t)(client.DescribeStackEvents(t.Context(), &cfn.DescribeStackEventsInput{StackName: &id})).StackEvents
	for _, event := range events {
		if aws.ToString(event.LogicalResourceId) == "Topic" && string(event.ResourceStatus) == "CREATE_FAILED" {
			if aws.ToString(event.ResourceStatusReason) != denial {
				t.Fatalf("topic status reason = %q, want %q", aws.ToString(event.ResourceStatusReason), denial)
			}
			return
		}
	}
	t.Fatal("missing CREATE_FAILED event for Topic")
}

func TestCloudFormationOperationAuthorization(t *testing.T) {
	e := openIAM(t, "enforce", nil)
	ctx := t.Context()
	admin := e.iam(e.edge.Config())
	role := func(name, principal string) *string {
		trust := fmt.Sprintf(`{"Statement":{"Effect":"Allow","Principal":{"Service":%q},"Action":"sts:AssumeRole"}}`, principal)
		return mustOK[*iam.CreateRoleOutput](t)(admin.CreateRole(ctx, &iam.CreateRoleInput{RoleName: &name, AssumeRolePolicyDocument: &trust})).Role.Arn
	}
	good, bad, unpassable := role("good", "cloudformation.amazonaws.com"), role("bad", "lambda.amazonaws.com"), role("unpassable", "cloudformation.amazonaws.com")
	mustOK[*iam.PutRolePolicyOutput](t)(admin.PutRolePolicy(ctx, &iam.PutRolePolicyInput{
		RoleName: aws.String("good"), PolicyName: aws.String("resources"),
		PolicyDocument: aws.String(`{"Statement":{"Effect":"Allow","Action":["sqs:*","sns:*"],"Resource":"*"}}`),
	}))
	arn, config := e.user(t, fmt.Sprintf(`{"Statement":[%s,{"Effect":"Allow","Action":"iam:PassRole","Resource":[%q,%q],"Condition":{"StringEquals":{"iam:PassedToService":"cloudformation.amazonaws.com"}}}]}`, stackPermissions, *good, *bad))
	client := cfnClient(e, config)
	create := func(name string, role *string) (*cfn.CreateStackOutput, error) {
		return client.CreateStack(ctx, &cfn.CreateStackInput{StackName: &name, TemplateBody: aws.String(stackResources), RoleARN: role})
	}
	out := mustOK[*cfn.CreateStackOutput](t)(create("no-role", nil))
	checkStack(t, e.stack, client, *out.StackId, "ROLLBACK_COMPLETE", denied(arn, "sns:CreateTopic", "arn:aws:sns:us-east-1:000000000000:stack-topic", "identity"))
	queues := mustOK[*sqs.ListQueuesOutput](t)(e.sqs(config).ListQueues(ctx, &sqs.ListQueuesInput{}))
	if len(queues.QueueUrls) != 0 {
		t.Fatalf("rollback left queues %v", queues.QueueUrls)
	}
	_, err := create("invalid-role", bad)
	wantAPI(t, err, "ValidationError", "Role "+*bad+" is invalid or cannot be assumed")
	_, err = create("no-pass-role", unpassable)
	wantAPI(t, err, "AccessDenied", denied(arn, "iam:PassRole", *unpassable, "identity"))
	out = mustOK[*cfn.CreateStackOutput](t)(create("with-role", good))
	checkStack(t, e.stack, client, *out.StackId, "CREATE_COMPLETE", "")
	updated := stackResources + "  OtherTopic:\n    Type: AWS::SNS::Topic\n"
	mustOK[*cfn.UpdateStackOutput](t)(client.UpdateStack(ctx, &cfn.UpdateStackInput{StackName: out.StackId, TemplateBody: &updated}))
	checkStack(t, e.stack, client, *out.StackId, "UPDATE_COMPLETE", "")
	mustOK[*cfn.DeleteStackOutput](t)(client.DeleteStack(ctx, &cfn.DeleteStackInput{StackName: out.StackId}))
	checkStack(t, e.stack, client, *out.StackId, "DELETE_COMPLETE", "")

	cs := mustOK[*cfn.CreateChangeSetOutput](t)(client.CreateChangeSet(ctx, &cfn.CreateChangeSetInput{
		StackName: aws.String("with-change-set"), ChangeSetName: aws.String("create"),
		ChangeSetType: "CREATE", TemplateBody: aws.String(stackResources), RoleARN: good,
	}))
	mustOK[*cfn.ExecuteChangeSetOutput](t)(client.ExecuteChangeSet(ctx, &cfn.ExecuteChangeSetInput{ChangeSetName: cs.Id}))
	checkStack(t, e.stack, client, *cs.StackId, "CREATE_COMPLETE", "")

	// The account root (a placeholder key) isn't limited by identity policies,
	// so its stacks create every resource without a role.
	rootClient := cfnClient(e, e.edge.Config())
	out = mustOK[*cfn.CreateStackOutput](t)(rootClient.CreateStack(ctx, &cfn.CreateStackInput{StackName: aws.String("as-root"), TemplateBody: aws.String(stackResources)}))
	checkStack(t, e.stack, rootClient, *out.StackId, "CREATE_COMPLETE", "")
}

func TestCloudFormationOperationAuthorizationAfterRestart(t *testing.T) {
	e := openIAM(t, "enforce", nil)
	ctx := t.Context()
	arn, config := e.user(t, `{"Statement":`+stackPermissions+`}`)
	creds := mustOK[aws.Credentials](t)(config.Credentials.Retrieve(ctx))
	// Pause the first provider request so shutdown happens during the operation.
	started := make(chan struct{})
	table := protocol.NewTable("sqs")
	protocol.Register(table, "CreateQueue", func(ctx context.Context, _ *struct{ QueueName string }) (*struct{}, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	e.stack.Tables["sqs"] = table
	out := mustOK[*cfn.CreateStackOutput](t)(cfnClient(e, config).CreateStack(ctx, &cfn.CreateStackInput{
		StackName: aws.String("resumed"), TemplateBody: aws.String(stackResources),
	}))
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	mustOK[struct{}](t)(struct{}{}, e.stack.Close())
	e.clock.Advance(time.Minute)
	reopened := mustOK[*stack.Stack](t)(stack.Open(&awslocal.Config{
		StateDir: e.edge.StateDir, DefaultRegion: awslocal.DefaultRegion, IAMEnforcement: "enforce", VerifySignatures: true,
	}, stack.Options{Runtime: containerstest.New(), Now: e.clock.Now}))
	t.Cleanup(func() { reopened.Close() })
	server := httptest.NewServer(reopened.Edge)
	t.Cleanup(server.Close)
	reopened.SetEndpoint(server.URL)
	e.edge.URL = server.URL
	client := cfnClient(e, e.edge.ConfigAs(creds.AccessKeyID, creds.SecretAccessKey, ""))
	checkStack(t, reopened, client, *out.StackId, "ROLLBACK_COMPLETE", denied(arn, "sns:CreateTopic", "arn:aws:sns:us-east-1:000000000000:stack-topic", "identity"))
}
