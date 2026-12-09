package stack_test

import (
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsfirehose "github.com/aws/aws-sdk-go-v2/service/firehose"
	firehosetypes "github.com/aws/aws-sdk-go-v2/service/firehose/types"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

// open starts the whole stack, as stackyard aws start does, on a stepped clock
// and a fake container runtime.
func open(t *testing.T) (*stack.Stack, *awstest.Stack, *awstest.Clock) {
	t.Helper()
	clock := awstest.NewClock()
	cfg := &awslocal.Config{Listen: "127.0.0.1", StateDir: t.TempDir(), DefaultRegion: awslocal.DefaultRegion}
	st, err := stack.Open(cfg, stack.Options{Now: clock.Now, Runtime: containerstest.New()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	srv := httptest.NewServer(st.Edge)
	t.Cleanup(srv.Close)
	return st, &awstest.Stack{URL: srv.URL, StateDir: cfg.StateDir, Edge: st.Edge, Creds: st.Creds}, clock
}

// Firehose's delivery streams write to S3 through the stack's wiring.
func TestFirehoseDeliversToS3(t *testing.T) {
	st, edge, clock := open(t)
	ctx := context.Background()
	s3c := awss3.NewFromConfig(edge.Config(), func(o *awss3.Options) { o.UsePathStyle = true })
	if _, err := s3c.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String("lake")}); err != nil {
		t.Fatal(err)
	}
	fh := awsfirehose.NewFromConfig(edge.Config())
	if _, err := fh.CreateDeliveryStream(ctx, &awsfirehose.CreateDeliveryStreamInput{
		DeliveryStreamName: aws.String("clicks"),
		ExtendedS3DestinationConfiguration: &firehosetypes.ExtendedS3DestinationConfiguration{
			BucketARN: aws.String("arn:aws:s3:::lake"), RoleARN: aws.String("arn:aws:iam::000000000000:role/firehose"),
			Prefix:         aws.String("clicks/"),
			BufferingHints: &firehosetypes.BufferingHints{IntervalInSeconds: aws.Int32(60), SizeInMBs: aws.Int32(5)},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := fh.PutRecord(ctx, &awsfirehose.PutRecordInput{DeliveryStreamName: aws.String("clicks"),
		Record: &firehosetypes.Record{Data: []byte(`{"page":"/home"}` + "\n")}}); err != nil {
		t.Fatal(err)
	}
	list := func() []string {
		out, err := s3c.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{Bucket: aws.String("lake")})
		if err != nil {
			t.Fatal(err)
		}
		var keys []string
		for _, o := range out.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
		return keys
	}
	st.Tick(ctx)
	if keys := list(); len(keys) != 0 {
		t.Fatalf("delivered before the buffer interval: %v", keys)
	}
	clock.Advance(61 * time.Second)
	st.Tick(ctx)
	keys := list()
	if len(keys) != 1 || !strings.HasPrefix(keys[0], "clicks/") {
		t.Fatalf("objects after the interval = %v", keys)
	}
	obj, err := s3c.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("lake"), Key: aws.String(keys[0])})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(obj.Body)
	if string(body) != `{"page":"/home"}`+"\n" {
		t.Errorf("delivered %q", body)
	}
}
