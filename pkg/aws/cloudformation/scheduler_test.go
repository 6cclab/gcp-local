package cloudformation_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	cfn "github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

const samSchedule = `
Transform: AWS::Serverless-2016-10-31
Resources:
  Group:
    Type: AWS::Scheduler::ScheduleGroup
    Properties:
      Name: sam-jobs
      Tags:
        - Key: project
          Value: sam
  Worker:
    Type: AWS::Serverless::Function
    Properties:
      Handler: index.handler
      Runtime: python3.13
      InlineCode: "def handler(event, context): return event"
      Events:
        Run:
          Type: ScheduleV2
          Properties:
            Name: sam-job
            GroupName: !Ref Group
            ScheduleExpression: rate(1 minute)
            StartDate: '2026-12-04T12:01:00Z'
            DeadLetterConfig: {Type: SQS, QueueLogicalId: WorkerDLQ}
            Input: '{"scheduled":"<aws.scheduler.scheduled-time>"}'
Outputs:
  ScheduleArn: {Value: !GetAtt WorkerRun.Arn}
`

func TestSAMScheduleV2Fires(t *testing.T) {
	fake := containerstest.New()
	delivered := make(chan string, 1)
	fake.Handler = func(containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var event map[string]string
			if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
				t.Error(err)
			}
			delivered <- event["scheduled"]
			w.Write([]byte(`{}`))
		})
	}
	f := setup(t, fake)
	id := f.create(t, "sam-schedule", samSchedule, cfntypes.CapabilityCapabilityIam, cfntypes.CapabilityCapabilityAutoExpand)
	created := f.describe(t, id, "CREATE_COMPLETE")
	if got := outputValue(t, created, "ScheduleArn"); got != "arn:aws:scheduler:us-east-1:000000000000:schedule/sam-jobs/sam-job" {
		t.Errorf("schedule ARN = %s", got)
	}
	ctx := t.Context()
	client := scheduler.NewFromConfig(f.cfg)
	schedule := checked[*scheduler.GetScheduleOutput](t)(client.GetSchedule(ctx, &scheduler.GetScheduleInput{
		GroupName: aws.String("sam-jobs"), Name: aws.String("sam-job"),
	}))
	if aws.ToString(schedule.ScheduleExpression) != "rate(1 minute)" || schedule.Target == nil || schedule.Target.DeadLetterConfig == nil {
		t.Fatalf("created schedule = %+v", schedule)
	}
	f.stack.Tick(ctx)
	select {
	case got := <-delivered:
		t.Fatalf("early invocation at %s", got)
	default:
	}
	f.clock.Advance(time.Minute)
	f.stack.Tick(ctx)
	select {
	case got := <-delivered:
		if got != "2026-12-04T12:01:00Z" {
			t.Errorf("scheduled time = %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Lambda did not receive the scheduled invocation")
	}
	checked[*cfn.DeleteStackOutput](t)(f.client.DeleteStack(ctx, &cfn.DeleteStackInput{StackName: aws.String(id)}))
	f.describe(t, id, "DELETE_COMPLETE")
}
