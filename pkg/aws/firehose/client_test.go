package firehose_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	fh "github.com/aws/aws-sdk-go-v2/service/firehose"
	"github.com/aws/aws-sdk-go-v2/service/firehose/types"
	kin "github.com/aws/aws-sdk-go-v2/service/kinesis"
	s3sdk "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/firehose"
	"github.com/6cclab/stackyard/pkg/aws/kinesis"
	"github.com/6cclab/stackyard/pkg/aws/s3"
)

type object struct {
	account, region, bucket, key string
	body                         []byte
}

type fakeS3 struct {
	mu   sync.Mutex
	objs []object
	err  error
}

func (f *fakeS3) PutObject(_ context.Context, account, region, bucket, key string, body []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.objs = append(f.objs, object{account, region, bucket, key, body})
	return nil
}

func (f *fakeS3) take() []object {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.objs
	f.objs = nil
	return out
}

type env struct {
	*firehose.Service
	c     *fh.Client
	clock *awstest.Clock
	s3    *fakeS3
}

func start(t *testing.T) env {
	t.Helper()
	st := awstest.New(t)
	clock := awstest.NewClock()
	svc := firehose.Open(st.StateDir, clock.Now)
	t.Cleanup(func() { svc.Close() })
	st.Edge.Handle("firehose", svc.Handler(), firehose.TargetPrefix)
	return env{Service: svc, c: fh.NewFromConfig(st.Config()), clock: clock, s3: &fakeS3{}}
}

func code(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	return ""
}

const streamARN = "arn:aws:firehose:us-east-1:000000000000:deliverystream/events"

func s3Config(prefix string, size, interval int32) *types.ExtendedS3DestinationConfiguration {
	return &types.ExtendedS3DestinationConfiguration{
		BucketARN: aws.String("arn:aws:s3:::archive"), RoleARN: aws.String("arn:aws:iam::000000000000:role/firehose"),
		Prefix: aws.String(prefix), BufferingHints: &types.BufferingHints{SizeInMBs: aws.Int32(size), IntervalInSeconds: aws.Int32(interval)},
	}
}

func (e env) create(t *testing.T, name string, cfg *types.ExtendedS3DestinationConfiguration) {
	t.Helper()
	out, err := e.c.CreateDeliveryStream(context.Background(), &fh.CreateDeliveryStreamInput{
		DeliveryStreamName: aws.String(name), DeliveryStreamType: types.DeliveryStreamTypeDirectPut, ExtendedS3DestinationConfiguration: cfg,
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := "arn:aws:firehose:us-east-1:000000000000:deliverystream/" + name; aws.ToString(out.DeliveryStreamARN) != want {
		t.Fatalf("arn = %s", aws.ToString(out.DeliveryStreamARN))
	}
}

func (e env) record(t *testing.T, name, data string) {
	t.Helper()
	out, err := e.c.PutRecord(context.Background(), &fh.PutRecordInput{DeliveryStreamName: aws.String(name), Record: &types.Record{Data: []byte(data)}})
	if err != nil || aws.ToString(out.RecordId) == "" {
		t.Fatalf("PutRecord: %v %+v", err, out)
	}
}

func TestStreamLifecycle(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	e.create(t, "events", s3Config("logs/", 5, 300))
	if _, err := e.c.CreateDeliveryStream(ctx, &fh.CreateDeliveryStreamInput{DeliveryStreamName: aws.String("events"), ExtendedS3DestinationConfiguration: s3Config("", 5, 300)}); code(err) != "ResourceInUseException" {
		t.Errorf("duplicate: %v", err)
	}
	if _, err := e.c.CreateDeliveryStream(ctx, &fh.CreateDeliveryStreamInput{DeliveryStreamName: aws.String("no-destination")}); code(err) != "InvalidArgumentException" {
		t.Errorf("no destination: %v", err)
	}
	if _, err := e.c.CreateDeliveryStream(ctx, &fh.CreateDeliveryStreamInput{DeliveryStreamName: aws.String("bad name!"), ExtendedS3DestinationConfiguration: s3Config("", 5, 300)}); code(err) != "InvalidArgumentException" {
		t.Errorf("bad name: %v", err)
	}

	d, err := e.c.DescribeDeliveryStream(ctx, &fh.DescribeDeliveryStreamInput{DeliveryStreamName: aws.String("events")})
	if err != nil {
		t.Fatal(err)
	}
	desc := d.DeliveryStreamDescription
	if desc.DeliveryStreamStatus != types.DeliveryStreamStatusActive || aws.ToString(desc.VersionId) != "1" || desc.DeliveryStreamType != types.DeliveryStreamTypeDirectPut ||
		aws.ToString(desc.DeliveryStreamARN) != streamARN || len(desc.Destinations) != 1 || desc.FailureDescription != nil {
		t.Fatalf("description = %+v", desc)
	}
	x := desc.Destinations[0].ExtendedS3DestinationDescription
	if x == nil || aws.ToString(x.BucketARN) != "arn:aws:s3:::archive" || aws.ToString(x.Prefix) != "logs/" || aws.ToInt32(x.BufferingHints.SizeInMBs) != 5 ||
		x.CompressionFormat != types.CompressionFormatUncompressed || x.S3BackupMode != types.S3BackupModeDisabled || x.EncryptionConfiguration.NoEncryptionConfig != types.NoEncryptionConfigNoEncryption ||
		desc.DeliveryStreamEncryptionConfiguration.Status != types.DeliveryStreamEncryptionStatusDisabled {
		t.Errorf("destination = %+v", x)
	}

	if _, err := e.c.DescribeDeliveryStream(ctx, &fh.DescribeDeliveryStreamInput{DeliveryStreamName: aws.String("missing")}); code(err) != "ResourceNotFoundException" {
		t.Errorf("describe missing: %v", err)
	}
	if _, err := e.c.PutRecord(ctx, &fh.PutRecordInput{DeliveryStreamName: aws.String("missing"), Record: &types.Record{Data: []byte("x")}}); code(err) != "ResourceNotFoundException" {
		t.Errorf("put to a missing stream: %v", err)
	}

	for _, n := range []string{"a", "b", "c"} {
		e.create(t, n, s3Config("", 5, 300))
	}
	l, err := e.c.ListDeliveryStreams(ctx, &fh.ListDeliveryStreamsInput{Limit: aws.Int32(2)})
	if err != nil || len(l.DeliveryStreamNames) != 2 || l.DeliveryStreamNames[0] != "a" || !aws.ToBool(l.HasMoreDeliveryStreams) {
		t.Errorf("list: %v %+v", err, l)
	}
	l, _ = e.c.ListDeliveryStreams(ctx, &fh.ListDeliveryStreamsInput{ExclusiveStartDeliveryStreamName: aws.String("b")})
	if len(l.DeliveryStreamNames) != 2 || l.DeliveryStreamNames[0] != "c" || aws.ToBool(l.HasMoreDeliveryStreams) {
		t.Errorf("list after b: %+v", l)
	}

	// tags
	if _, err := e.c.TagDeliveryStream(ctx, &fh.TagDeliveryStreamInput{DeliveryStreamName: aws.String("events"), Tags: []types.Tag{{Key: aws.String("env"), Value: aws.String("dev")}, {Key: aws.String("team"), Value: aws.String("core")}}}); err != nil {
		t.Fatal(err)
	}
	e.c.UntagDeliveryStream(ctx, &fh.UntagDeliveryStreamInput{DeliveryStreamName: aws.String("events"), TagKeys: []string{"env"}})
	tags, err := e.c.ListTagsForDeliveryStream(ctx, &fh.ListTagsForDeliveryStreamInput{DeliveryStreamName: aws.String("events")})
	if err != nil || len(tags.Tags) != 1 || aws.ToString(tags.Tags[0].Key) != "team" || aws.ToBool(tags.HasMoreTags) {
		t.Errorf("tags: %v %+v", err, tags)
	}

	// encryption
	if _, err := e.c.StartDeliveryStreamEncryption(ctx, &fh.StartDeliveryStreamEncryptionInput{DeliveryStreamName: aws.String("events"),
		DeliveryStreamEncryptionConfigurationInput: &types.DeliveryStreamEncryptionConfigurationInput{KeyType: types.KeyTypeAwsOwnedCmk}}); err != nil {
		t.Fatal(err)
	}
	d, _ = e.c.DescribeDeliveryStream(ctx, &fh.DescribeDeliveryStreamInput{DeliveryStreamName: aws.String("events")})
	if d.DeliveryStreamDescription.DeliveryStreamEncryptionConfiguration.Status != types.DeliveryStreamEncryptionStatusEnabling {
		t.Errorf("encryption right after start: %+v", d.DeliveryStreamDescription.DeliveryStreamEncryptionConfiguration)
	}
	e.clock.Advance(time.Second)
	e.Tick(ctx)
	d, _ = e.c.DescribeDeliveryStream(ctx, &fh.DescribeDeliveryStreamInput{DeliveryStreamName: aws.String("events")})
	if d.DeliveryStreamDescription.DeliveryStreamEncryptionConfiguration.Status != types.DeliveryStreamEncryptionStatusEnabled {
		t.Errorf("encryption after start: %+v", d.DeliveryStreamDescription.DeliveryStreamEncryptionConfiguration)
	}
	e.c.StopDeliveryStreamEncryption(ctx, &fh.StopDeliveryStreamEncryptionInput{DeliveryStreamName: aws.String("events")})
	d, _ = e.c.DescribeDeliveryStream(ctx, &fh.DescribeDeliveryStreamInput{DeliveryStreamName: aws.String("events")})
	if d.DeliveryStreamDescription.DeliveryStreamEncryptionConfiguration.Status != types.DeliveryStreamEncryptionStatusDisabled {
		t.Errorf("encryption after stop: %+v", d.DeliveryStreamDescription.DeliveryStreamEncryptionConfiguration)
	}

	// UpdateDestination: version ids
	destID := aws.ToString(desc.Destinations[0].DestinationId)
	update := &fh.UpdateDestinationInput{
		DeliveryStreamName: aws.String("events"), DestinationId: aws.String(destID), CurrentDeliveryStreamVersionId: aws.String("1"),
		ExtendedS3DestinationUpdate: &types.ExtendedS3DestinationUpdate{Prefix: aws.String("new/"), BufferingHints: &types.BufferingHints{SizeInMBs: aws.Int32(64), IntervalInSeconds: aws.Int32(60)}},
	}
	if _, err := e.c.UpdateDestination(ctx, update); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.UpdateDestination(ctx, update); code(err) != "ConcurrentModificationException" {
		t.Errorf("update with a stale version: %v", err)
	}
	d, _ = e.c.DescribeDeliveryStream(ctx, &fh.DescribeDeliveryStreamInput{DeliveryStreamName: aws.String("events")})
	x = d.DeliveryStreamDescription.Destinations[0].ExtendedS3DestinationDescription
	if aws.ToString(d.DeliveryStreamDescription.VersionId) != "2" || aws.ToString(x.Prefix) != "new/" || aws.ToInt32(x.BufferingHints.SizeInMBs) != 64 || aws.ToString(x.BucketARN) != "arn:aws:s3:::archive" {
		t.Errorf("after update: version %s, %+v", aws.ToString(d.DeliveryStreamDescription.VersionId), x)
	}
	if _, err := e.c.UpdateDestination(ctx, &fh.UpdateDestinationInput{DeliveryStreamName: aws.String("events"), DestinationId: aws.String("nope"), CurrentDeliveryStreamVersionId: aws.String("2"), ExtendedS3DestinationUpdate: &types.ExtendedS3DestinationUpdate{}}); code(err) != "InvalidArgumentException" {
		t.Errorf("update an unknown destination: %v", err)
	}

	if _, err := e.c.DeleteDeliveryStream(ctx, &fh.DeleteDeliveryStreamInput{DeliveryStreamName: aws.String("events")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.DescribeDeliveryStream(ctx, &fh.DescribeDeliveryStreamInput{DeliveryStreamName: aws.String("events")}); code(err) != "ResourceNotFoundException" {
		t.Errorf("describe deleted: %v", err)
	}
}

func TestDeliveryOnInterval(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	e.SetObjectWriter(e.s3)
	e.create(t, "events", s3Config("logs/", 5, 300))
	e.record(t, "events", "one\n")
	if _, err := e.c.PutRecordBatch(ctx, &fh.PutRecordBatchInput{DeliveryStreamName: aws.String("events"), Records: []types.Record{{Data: []byte("two\n")}, {Data: []byte("three\n")}}}); err != nil {
		t.Fatal(err)
	}

	e.Tick(ctx)
	e.clock.Advance(299 * time.Second)
	e.Tick(ctx)
	if n := len(e.s3.take()); n != 0 {
		t.Fatalf("delivered %d objects before the interval", n)
	}
	e.record(t, "events", "four\n")
	e.clock.Advance(time.Second)
	e.Tick(ctx)
	got := e.s3.take()
	if len(got) != 1 {
		t.Fatalf("delivered %d objects at the interval, want 1", len(got))
	}
	o := got[0]
	if o.account != "000000000000" || o.region != "us-east-1" || o.bucket != "archive" || string(o.body) != "one\ntwo\nthree\nfour\n" {
		t.Errorf("object = %+v body %q", o, o.body)
	}
	if !regexp.MustCompile(`^logs/2026/12/04/12/events-1-2026-12-04-12-05-00-[0-9a-f-]{36}$`).MatchString(o.key) {
		t.Errorf("key = %s", o.key)
	}
	e.clock.Advance(time.Hour)
	e.Tick(ctx)
	if n := len(e.s3.take()); n != 0 {
		t.Errorf("delivered an empty buffer: %d objects", n)
	}

	// The interval counts from the first record of the next batch.
	e.record(t, "events", "five\n")
	e.clock.Advance(200 * time.Second)
	e.Tick(ctx)
	e.record(t, "events", "six\n")
	e.clock.Advance(100 * time.Second)
	e.Tick(ctx)
	if got := e.s3.take(); len(got) != 1 || string(got[0].body) != "five\nsix\n" {
		t.Errorf("second batch = %+v", got)
	}
}

func TestDeliveryOnSize(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	e.SetObjectWriter(e.s3)
	e.create(t, "events", s3Config("", 1, 900))
	chunk := strings.Repeat("x", 600<<10)
	e.record(t, "events", chunk)
	e.Tick(ctx)
	if n := len(e.s3.take()); n != 0 {
		t.Fatalf("delivered under the size: %d", n)
	}
	e.record(t, "events", chunk)
	e.Tick(ctx)
	got := e.s3.take()
	if len(got) != 1 || len(got[0].body) != 1200<<10 {
		t.Fatalf("delivered %d objects over the size", len(got))
	}
	if !strings.HasPrefix(got[0].key, "2026/12/04/12/events-1-") {
		t.Errorf("key without a prefix = %s", got[0].key)
	}
}

func TestDeliveryFailuresAreReportedAndRetried(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	e.create(t, "events", s3Config("", 5, 60))
	e.record(t, "events", "kept\n")
	e.clock.Advance(time.Minute)
	e.Tick(ctx) // no writer yet

	failure := func() *types.FailureDescription {
		d, err := e.c.DescribeDeliveryStream(ctx, &fh.DescribeDeliveryStreamInput{DeliveryStreamName: aws.String("events")})
		if err != nil {
			t.Fatal(err)
		}
		return d.DeliveryStreamDescription.FailureDescription
	}
	f := failure()
	if f == nil || f.Type != types.DeliveryStreamFailureTypeUnknownError || !strings.Contains(aws.ToString(f.Details), "S3") {
		t.Fatalf("failure without a writer = %+v", f)
	}

	e.s3.err = errors.New("bucket archive doesn't exist")
	e.SetObjectWriter(e.s3)
	e.Tick(ctx)
	if f := failure(); f == nil || aws.ToString(f.Details) != "bucket archive doesn't exist" {
		t.Errorf("failure with a failing writer = %+v", f)
	}

	e.s3.err = nil
	e.Tick(ctx)
	got := e.s3.take()
	if len(got) != 1 || string(got[0].body) != "kept\n" {
		t.Fatalf("after the writer works: %+v", got)
	}
	if f := failure(); f != nil {
		t.Errorf("failure after a delivery = %+v", f)
	}
}

func TestGzipDelivery(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	e.SetObjectWriter(e.s3)
	cfg := s3Config("", 5, 60)
	cfg.CompressionFormat = types.CompressionFormatGzip
	e.create(t, "events", cfg)
	e.record(t, "events", "hello\n")
	e.clock.Advance(time.Minute)
	e.Tick(ctx)
	got := e.s3.take()
	if len(got) != 1 || !strings.HasSuffix(got[0].key, ".gz") {
		t.Fatalf("objects = %+v", got)
	}
	zr, err := gzip.NewReader(bytes.NewReader(got[0].body))
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := io.ReadAll(zr)
	if string(plain) != "hello\n" {
		t.Errorf("unzipped = %q", plain)
	}

	snappy := s3Config("", 5, 60)
	snappy.CompressionFormat = types.CompressionFormatSnappy
	e.create(t, "snappy", snappy)
	e.record(t, "snappy", "x")
	e.clock.Advance(time.Minute)
	e.Tick(ctx)
	d, _ := e.c.DescribeDeliveryStream(ctx, &fh.DescribeDeliveryStreamInput{DeliveryStreamName: aws.String("snappy")})
	if f := d.DeliveryStreamDescription.FailureDescription; f == nil || !strings.Contains(aws.ToString(f.Details), "Snappy") || len(e.s3.take()) != 0 {
		t.Errorf("snappy stream: %+v", d.DeliveryStreamDescription.FailureDescription)
	}
}

func TestReceiveAndOtherDestinations(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	e.SetObjectWriter(e.s3)
	e.create(t, "events", s3Config("", 5, 60))
	if err := e.Receive(ctx, streamARN, awslocal.Message{Body: []byte("from eventbridge\n")}); err != nil {
		t.Fatal(err)
	}
	if err := e.Receive(ctx, "arn:aws:firehose:us-east-1:000000000000:deliverystream/missing", awslocal.Message{Body: []byte("x")}); err == nil {
		t.Error("Receive for a missing stream succeeded")
	}
	e.clock.Advance(time.Minute)
	e.Tick(ctx)
	if got := e.s3.take(); len(got) != 1 || string(got[0].body) != "from eventbridge\n" {
		t.Errorf("delivered = %+v", got)
	}

	// OpenSearch configuration round-trips without an external delivery.
	_, err := e.c.CreateDeliveryStream(ctx, &fh.CreateDeliveryStreamInput{
		DeliveryStreamName: aws.String("search"),
		AmazonopensearchserviceDestinationConfiguration: &types.AmazonopensearchserviceDestinationConfiguration{
			IndexName: aws.String("events"), RoleARN: aws.String("arn:aws:iam::000000000000:role/r"),
			S3Configuration: &types.S3DestinationConfiguration{BucketARN: aws.String("arn:aws:s3:::backup"), RoleARN: aws.String("arn:aws:iam::000000000000:role/r")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.record(t, "search", "x")
	e.clock.Advance(time.Hour)
	e.Tick(ctx)
	if n := len(e.s3.take()); n != 0 {
		t.Errorf("delivered OpenSearch records to S3: %d", n)
	}
	d, err := e.c.DescribeDeliveryStream(ctx, &fh.DescribeDeliveryStreamInput{DeliveryStreamName: aws.String("search")})
	if err != nil {
		t.Fatal(err)
	}
	search := d.DeliveryStreamDescription.Destinations[0].AmazonopensearchserviceDestinationDescription
	if search == nil || aws.ToString(search.IndexName) != "events" || search.S3DestinationDescription == nil {
		t.Errorf("OpenSearch destination = %+v", search)
	}
}

func TestRecordLimits(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	e.create(t, "events", s3Config("", 5, 60))
	if _, err := e.c.PutRecord(ctx, &fh.PutRecordInput{DeliveryStreamName: aws.String("events"), Record: &types.Record{Data: bytes.Repeat([]byte("x"), 1001<<10)}}); code(err) != "InvalidArgumentException" {
		t.Errorf("oversized record: %v", err)
	}
	var recs []types.Record
	for range 501 {
		recs = append(recs, types.Record{Data: []byte("x")})
	}
	if _, err := e.c.PutRecordBatch(ctx, &fh.PutRecordBatchInput{DeliveryStreamName: aws.String("events"), Records: recs}); code(err) != "InvalidArgumentException" {
		t.Errorf("oversized batch: %v", err)
	}
	out, err := e.c.PutRecordBatch(ctx, &fh.PutRecordBatchInput{DeliveryStreamName: aws.String("events"), Records: recs[:3]})
	if err != nil || aws.ToInt32(out.FailedPutCount) != 0 || len(out.RequestResponses) != 3 || aws.ToString(out.RequestResponses[0].RecordId) == "" {
		t.Errorf("batch: %v %+v", err, out)
	}
}

func TestClientKinesisDelivery(t *testing.T) {
	ctx := t.Context()
	edge := awstest.New(t)
	clock := awstest.NewClock()
	streams := kinesis.Open(edge.StateDir, clock.Now)
	t.Cleanup(func() { streams.Close() })
	edge.Edge.Handle("kinesis", streams.Handler(), kinesis.TargetPrefix)
	objects, err := s3.Open(edge.StateDir, nil, clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { objects.Close() })
	edge.Edge.Handle("s3", objects.Handler())
	openFirehose := func() *firehose.Service {
		svc := firehose.Open(edge.StateDir, clock.Now)
		t.Cleanup(func() { svc.Close() })
		svc.SetObjectWriter(objects)
		svc.SetKinesisReader(streams)
		edge.Edge.Handle("firehose", svc.Handler(), firehose.TargetPrefix)
		return svc
	}
	svc := openFirehose()
	cfg := edge.Config()
	f := fh.NewFromConfig(cfg)
	k := kin.NewFromConfig(cfg)
	s := s3sdk.NewFromConfig(cfg, func(o *s3sdk.Options) { o.UsePathStyle = true })
	bucket, name := aws.String("archive"), aws.String("events")
	if _, err := s.CreateBucket(ctx, &s3sdk.CreateBucketInput{Bucket: bucket}); err != nil {
		t.Fatal(err)
	}
	if _, err := k.CreateStream(ctx, &kin.CreateStreamInput{StreamName: name, ShardCount: aws.Int32(1)}); err != nil {
		t.Fatal(err)
	}
	arn := "arn:aws:kinesis:" + cfg.Region + ":000000000000:stream/events"
	put := func(data string) {
		t.Helper()
		if _, err := k.PutRecord(ctx, &kin.PutRecordInput{StreamARN: &arn, PartitionKey: aws.String("key"), Data: []byte(data)}); err != nil {
			t.Fatal(err)
		}
	}
	// Keep the old and new records in the same clock millisecond.
	put("before creation\n")
	if _, err := f.CreateDeliveryStream(ctx, &fh.CreateDeliveryStreamInput{
		DeliveryStreamName: name, DeliveryStreamType: types.DeliveryStreamTypeKinesisStreamAsSource,
		KinesisStreamSourceConfiguration: &types.KinesisStreamSourceConfiguration{
			KinesisStreamARN: &arn, RoleARN: aws.String("arn:aws:iam::000000000000:role/firehose"),
		},
		ExtendedS3DestinationConfiguration: s3Config("logs/", 5, 300),
	}); err != nil {
		t.Fatal(err)
	}
	record := types.Record{Data: []byte("direct\n")}
	if _, err := f.PutRecord(ctx, &fh.PutRecordInput{DeliveryStreamName: name, Record: &record}); code(err) != "InvalidArgumentException" {
		t.Fatalf("direct put = %v", err)
	}
	if _, err := f.PutRecordBatch(ctx, &fh.PutRecordBatchInput{DeliveryStreamName: name, Records: []types.Record{record}}); code(err) != "InvalidArgumentException" {
		t.Fatalf("direct batch put = %v", err)
	}
	put("one\n")
	put("\x00\xff\n")
	list := func(want int) *s3sdk.ListObjectsV2Output {
		t.Helper()
		out, err := s.ListObjectsV2(ctx, &s3sdk.ListObjectsV2Input{Bucket: bucket})
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Contents) != want {
			t.Fatalf("listed %d objects, want %d", len(out.Contents), want)
		}
		return out
	}
	checkBody := func(key *string, want string) {
		t.Helper()
		obj, err := s.GetObject(ctx, &s3sdk.GetObjectInput{Bucket: bucket, Key: key})
		if err != nil {
			t.Fatal(err)
		}
		defer obj.Body.Close()
		body, err := io.ReadAll(obj.Body)
		if err != nil || string(body) != want {
			t.Fatalf("object body = %q, want %q: %v", body, want, err)
		}
	}
	clock.Advance(301 * time.Second)
	svc.Tick(ctx)
	first := list(1).Contents[0].Key
	checkBody(first, "one\n\x00\xff\n")
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	svc = openFirehose()
	svc.Tick(ctx)
	list(1)
	put("after restart\n")
	clock.Advance(301 * time.Second)
	svc.Tick(ctx)
	for _, obj := range list(2).Contents {
		if aws.ToString(obj.Key) != aws.ToString(first) {
			checkBody(obj.Key, "after restart\n")
		}
	}
}
