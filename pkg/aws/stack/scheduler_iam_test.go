package stack_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
	"github.com/aws/aws-sdk-go-v2/service/scheduler/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
)

func TestSchedulerPassRoleAndDelivery(t *testing.T) {
	e := openIAM(t, "enforce", nil)
	ctx := t.Context()
	admin := e.edge.Config()
	queue := e.sqs(admin)
	url := mustOK[*sqs.CreateQueueOutput](t)(queue.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("scheduled")})).QueueUrl
	const queueARN = "arn:aws:sqs:us-east-1:000000000000:scheduled"
	const scheduleGroup = "arn:aws:scheduler:us-east-1:000000000000:schedule-group/default"

	iamClient := e.iam(admin)
	role := mustOK[*iam.CreateRoleOutput](t)(iamClient.CreateRole(ctx, &iam.CreateRoleInput{
		RoleName: aws.String("scheduler-delivery"),
		AssumeRolePolicyDocument: aws.String(fmt.Sprintf(`{
			"Statement":{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"scheduler.amazonaws.com"},
			"Condition":{"ArnEquals":{"aws:SourceArn":%q}}}
		}`, scheduleGroup)),
	})).Role
	const scheduleWrites = `{"Effect":"Allow","Action":"scheduler:CreateSchedule","Resource":"arn:aws:scheduler:us-east-1:000000000000:schedule/default/*"}`
	arn, user := e.user(t, `{"Statement":`+scheduleWrites+`}`)
	client := func(cfg aws.Config) *scheduler.Client {
		return scheduler.NewFromConfig(cfg, func(o *scheduler.Options) { o.HTTPSignerV4 = e.signer })
	}
	create := func(cfg aws.Config, name, target, input string) (*scheduler.CreateScheduleOutput, error) {
		at := e.clock.Now().Add(time.Second)
		return client(cfg).CreateSchedule(ctx, &scheduler.CreateScheduleInput{
			Name:               aws.String(name),
			ScheduleExpression: aws.String("at(" + at.Format("2006-01-02T15:04:05") + ")"),
			FlexibleTimeWindow: &types.FlexibleTimeWindow{Mode: types.FlexibleTimeWindowModeOff},
			Target: &types.Target{Arn: aws.String(target), RoleArn: role.Arn, Input: aws.String(input),
				RetryPolicy: &types.RetryPolicy{MaximumRetryAttempts: aws.Int32(0)}},
		})
	}
	_, err := create(user, "no-pass", queueARN, "forbidden")
	wantAPI(t, err, "AccessDeniedException", denied(arn, "iam:PassRole", *role.Arn, "identity"))

	mustOK[*iam.PutUserPolicyOutput](t)(iamClient.PutUserPolicy(ctx, &iam.PutUserPolicyInput{
		UserName: aws.String("alice"), PolicyName: aws.String("pass-scheduler"),
		PolicyDocument: aws.String(fmt.Sprintf(`{"Statement":
			{"Effect":"Allow","Action":"iam:PassRole","Resource":%q,"Condition":{"StringEquals":{"iam:PassedToService":"scheduler.amazonaws.com"}}}
		}`, *role.Arn)),
	}))
	universalInput := fmt.Sprintf(`{"QueueUrl":%q,"MessageBody":"universal"}`, *url)
	mustOK[*scheduler.CreateScheduleOutput](t)(create(user, "no-target-permission", "arn:aws:scheduler:::aws-sdk:sqs:sendMessage", universalInput))
	e.clock.Advance(time.Second)
	e.stack.Tick(ctx)
	receive := func() *sqs.ReceiveMessageOutput {
		return mustOK[*sqs.ReceiveMessageOutput](t)(queue.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: url, MaxNumberOfMessages: 10}))
	}
	if messages := receive().Messages; len(messages) != 0 {
		t.Fatalf("unauthorized delivery: %+v", messages)
	}

	mustOK[*iam.PutRolePolicyOutput](t)(iamClient.PutRolePolicy(ctx, &iam.PutRolePolicyInput{
		RoleName: role.RoleName, PolicyName: aws.String("send"),
		PolicyDocument: aws.String(fmt.Sprintf(`{"Statement":{"Effect":"Allow","Action":"sqs:SendMessage","Resource":%q}}`, queueARN)),
	}))
	mustOK[*scheduler.CreateScheduleOutput](t)(create(user, "templated", queueARN, "templated"))
	mustOK[*scheduler.CreateScheduleOutput](t)(create(user, "universal", "arn:aws:scheduler:::aws-sdk:sqs:sendMessage", universalInput))
	e.clock.Advance(time.Second)
	e.stack.Tick(ctx)
	got := receive().Messages
	if len(got) != 2 || aws.ToString(got[0].Body) != "templated" || aws.ToString(got[1].Body) != "universal" {
		t.Fatalf("role-authorized messages: %+v", got)
	}
}
