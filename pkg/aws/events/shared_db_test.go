package events_test

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	cwl "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	eb "github.com/aws/aws-sdk-go-v2/service/eventbridge"
	fh "github.com/aws/aws-sdk-go-v2/service/firehose"
	fhtypes "github.com/aws/aws-sdk-go-v2/service/firehose/types"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/events"
	"github.com/6cclab/stackyard/pkg/aws/firehose"
	"github.com/6cclab/stackyard/pkg/aws/logs"
)

// Every service of an account shares one SQLite file, so their tables must
// not collide: this opens Logs, EventBridge and Firehose on one state dir,
// as the stack does, and uses each.
func TestServicesShareAnAccountDatabase(t *testing.T) {
	st := awstest.New(t)
	clock := awstest.NewClock()
	targets := awslocal.NewTargets()
	l := logs.Open(st.StateDir, targets, clock.Now)
	e := events.Open(st.StateDir, targets, clock.Now)
	f := firehose.Open(st.StateDir, clock.Now)
	t.Cleanup(func() { l.Close(); e.Close(); f.Close() })
	st.Edge.Handle("logs", l.Handler(), logs.TargetPrefix)
	st.Edge.Handle("events", e.Handler(), events.TargetPrefix)
	st.Edge.Handle("firehose", f.Handler(), firehose.TargetPrefix)

	ctx := context.Background()
	cfg := st.Config()
	if _, err := cwl.NewFromConfig(cfg).CreateLogGroup(ctx, &cwl.CreateLogGroupInput{LogGroupName: aws.String("g")}); err != nil {
		t.Fatalf("logs: %v", err)
	}
	if _, err := eb.NewFromConfig(cfg).CreateEventBus(ctx, &eb.CreateEventBusInput{Name: aws.String("b")}); err != nil {
		t.Fatalf("events: %v", err)
	}
	_, err := fh.NewFromConfig(cfg).CreateDeliveryStream(ctx, &fh.CreateDeliveryStreamInput{
		DeliveryStreamName:                 aws.String("s"),
		ExtendedS3DestinationConfiguration: &fhtypes.ExtendedS3DestinationConfiguration{BucketARN: aws.String("arn:aws:s3:::b"), RoleARN: aws.String("arn:aws:iam::000000000000:role/r")},
	})
	if err != nil {
		t.Fatalf("firehose: %v", err)
	}
}
