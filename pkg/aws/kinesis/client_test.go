package kinesis_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdk "github.com/aws/aws-sdk-go-v2/service/kinesis"
	"github.com/aws/aws-sdk-go-v2/service/kinesis/types"
	"github.com/aws/smithy-go"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/kinesis"
)

type clientEnv struct {
	t     *testing.T
	ctx   context.Context
	svc   *kinesis.Service
	clock *awstest.Clock
	c     *sdk.Client
}

func start(t *testing.T) clientEnv {
	t.Helper()
	st := awstest.New(t)
	clock := awstest.NewClock()
	svc := kinesis.Open(st.StateDir, clock.Now)
	t.Cleanup(func() { svc.Close() })
	st.Edge.Handle("kinesis", svc.Handler(), kinesis.TargetPrefix)
	return clientEnv{t, t.Context(), svc, clock, sdk.NewFromConfig(st.Config())}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func errorCode(t *testing.T, err error, want string) {
	t.Helper()
	var api smithy.APIError
	if !errors.As(err, &api) || api.ErrorCode() != want {
		t.Fatalf("got %v, want %s", err, want)
	}
}

func (e clientEnv) create(name string, shards int32) string {
	e.t.Helper()
	_, err := e.c.CreateStream(e.ctx, &sdk.CreateStreamInput{StreamName: aws.String(name), ShardCount: aws.Int32(shards)})
	check(e.t, err)
	out, err := e.c.DescribeStreamSummary(e.ctx, &sdk.DescribeStreamSummaryInput{StreamName: aws.String(name)})
	check(e.t, err)
	return aws.ToString(out.StreamDescriptionSummary.StreamARN)
}

func (e clientEnv) summary(arn string) *types.StreamDescriptionSummary {
	e.t.Helper()
	out, err := e.c.DescribeStreamSummary(e.ctx, &sdk.DescribeStreamSummaryInput{StreamARN: aws.String(arn)})
	check(e.t, err)
	return out.StreamDescriptionSummary
}

func (e clientEnv) put(arn, key, data string) *sdk.PutRecordOutput {
	e.t.Helper()
	out, err := e.c.PutRecord(e.ctx, &sdk.PutRecordInput{StreamARN: aws.String(arn), PartitionKey: aws.String(key), Data: []byte(data)})
	check(e.t, err)
	return out
}

func (e clientEnv) iterator(arn, shard string, kind types.ShardIteratorType, seq *string, ts *time.Time) *string {
	e.t.Helper()
	out, err := e.c.GetShardIterator(e.ctx, &sdk.GetShardIteratorInput{
		StreamARN: aws.String(arn), ShardId: aws.String(shard), ShardIteratorType: kind, StartingSequenceNumber: seq, Timestamp: ts,
	})
	check(e.t, err)
	return out.ShardIterator
}

func (e clientEnv) read(it *string, limit *int32) *sdk.GetRecordsOutput {
	e.t.Helper()
	out, err := e.c.GetRecords(e.ctx, &sdk.GetRecordsInput{ShardIterator: it, Limit: limit})
	check(e.t, err)
	return out
}

func recordBodies(records []types.Record) []string {
	out := make([]string, 0, len(records))
	for _, rec := range records {
		out = append(out, string(rec.Data))
	}
	return out
}

func requireBodies(t *testing.T, records []types.Record, want ...string) {
	t.Helper()
	if got := recordBodies(records); !slices.Equal(got, want) {
		t.Fatalf("records = %q, want %q", got, want)
	}
}

func TestClientStreams(t *testing.T) {
	e := start(t)
	arn := e.create("alpha", 2)
	_, err := e.c.CreateStream(e.ctx, &sdk.CreateStreamInput{StreamName: aws.String("alpha"), ShardCount: aws.Int32(2)})
	errorCode(t, err, "ResourceInUseException")
	_, err = e.c.CreateStream(e.ctx, &sdk.CreateStreamInput{StreamName: aws.String("too-many"), ShardCount: aws.Int32(1001)})
	errorCode(t, err, "LimitExceededException")
	_, err = e.c.CreateStream(e.ctx, &sdk.CreateStreamInput{StreamName: aws.String("demand"), StreamModeDetails: &types.StreamModeDetails{StreamMode: types.StreamModeOnDemand}})
	check(t, err)
	demand, err := e.c.DescribeStreamSummary(e.ctx, &sdk.DescribeStreamSummaryInput{StreamName: aws.String("demand")})
	check(t, err)
	if d := demand.StreamDescriptionSummary; d.StreamStatus != types.StreamStatusActive || aws.ToInt32(d.OpenShardCount) != 4 {
		t.Fatalf("on-demand summary: %+v", d)
	}
	page, err := e.c.ListStreams(e.ctx, &sdk.ListStreamsInput{Limit: aws.Int32(1)})
	check(t, err)
	if !slices.Equal(page.StreamNames, []string{"alpha"}) || len(page.StreamSummaries) != 1 ||
		aws.ToString(page.StreamSummaries[0].StreamARN) != arn || page.NextToken == nil || !aws.ToBool(page.HasMoreStreams) {
		t.Fatalf("first stream page: %+v", page)
	}
	end, err := e.c.ListStreams(e.ctx, &sdk.ListStreamsInput{NextToken: page.NextToken})
	check(t, err)
	if !slices.Equal(end.StreamNames, []string{"demand"}) || aws.ToBool(end.HasMoreStreams) {
		t.Fatalf("last stream page: %+v", end)
	}
	desc, err := e.c.DescribeStream(e.ctx, &sdk.DescribeStreamInput{StreamARN: aws.String(arn), Limit: aws.Int32(1)})
	check(t, err)
	if !aws.ToBool(desc.StreamDescription.HasMoreShards) || len(desc.StreamDescription.Shards) != 1 {
		t.Fatalf("first describe page: %+v", desc.StreamDescription)
	}
	last, err := e.c.DescribeStream(e.ctx, &sdk.DescribeStreamInput{StreamName: aws.String("alpha"),
		ExclusiveStartShardId: desc.StreamDescription.Shards[0].ShardId})
	check(t, err)
	if aws.ToBool(last.StreamDescription.HasMoreShards) || len(last.StreamDescription.Shards) != 1 ||
		aws.ToString(last.StreamDescription.Shards[0].ShardId) != "shardId-000000000001" {
		t.Fatalf("last describe page: %+v", last.StreamDescription)
	}
	shards, err := e.c.ListShards(e.ctx, &sdk.ListShardsInput{StreamARN: aws.String(arn), MaxResults: aws.Int32(1),
		ShardFilter: &types.ShardFilter{Type: types.ShardFilterTypeAtLatest}})
	check(t, err)
	next, err := e.c.ListShards(e.ctx, &sdk.ListShardsInput{NextToken: shards.NextToken})
	check(t, err)
	if len(shards.Shards) != 1 || len(next.Shards) != 1 || next.NextToken != nil ||
		aws.ToString(next.Shards[0].ShardId) != "shardId-000000000001" {
		t.Fatalf("shard pages: %+v %+v", shards, next)
	}
	limits, err := e.c.DescribeLimits(e.ctx, &sdk.DescribeLimitsInput{})
	check(t, err)
	if aws.ToInt32(limits.OpenShardCount) != 2 || aws.ToInt32(limits.OnDemandStreamCount) != 1 ||
		aws.ToInt32(limits.ShardLimit) < 2 {
		t.Fatalf("limits: %+v", limits)
	}
	_, err = e.c.UpdateStreamMode(e.ctx, &sdk.UpdateStreamModeInput{StreamARN: aws.String(arn),
		StreamModeDetails: &types.StreamModeDetails{StreamMode: types.StreamModeOnDemand}})
	check(t, err)
	if got := e.summary(arn).StreamModeDetails.StreamMode; got != types.StreamModeOnDemand {
		t.Fatalf("updated mode = %s", got)
	}
	_, err = e.c.DeleteStream(e.ctx, &sdk.DeleteStreamInput{StreamARN: aws.String(arn)})
	check(t, err)
	_, err = e.c.DescribeStreamSummary(e.ctx, &sdk.DescribeStreamSummaryInput{StreamARN: aws.String(arn)})
	errorCode(t, err, "ResourceNotFoundException")
}

func TestClientSettings(t *testing.T) {
	e := start(t)
	arn := aws.String(e.create("settings", 1))
	_, err := e.c.IncreaseStreamRetentionPeriod(e.ctx, &sdk.IncreaseStreamRetentionPeriodInput{StreamARN: arn, RetentionPeriodHours: aws.Int32(8761)})
	errorCode(t, err, "InvalidArgumentException")
	_, err = e.c.IncreaseStreamRetentionPeriod(e.ctx, &sdk.IncreaseStreamRetentionPeriodInput{StreamARN: arn, RetentionPeriodHours: aws.Int32(48)})
	check(t, err)
	_, err = e.c.StartStreamEncryption(e.ctx, &sdk.StartStreamEncryptionInput{StreamARN: arn, EncryptionType: types.EncryptionTypeKms, KeyId: aws.String("alias/aws/kinesis")})
	check(t, err)
	enabled, err := e.c.EnableEnhancedMonitoring(e.ctx, &sdk.EnableEnhancedMonitoringInput{
		StreamARN: arn, ShardLevelMetrics: []types.MetricsName{types.MetricsNameIncomingBytes, types.MetricsNameIncomingRecords},
	})
	check(t, err)
	d := e.summary(*arn)
	if len(enabled.CurrentShardLevelMetrics) != 0 || len(enabled.DesiredShardLevelMetrics) != 2 ||
		aws.ToInt32(d.RetentionPeriodHours) != 48 || d.EncryptionType != types.EncryptionTypeKms ||
		aws.ToString(d.KeyId) != "alias/aws/kinesis" || len(d.EnhancedMonitoring) != 1 || len(d.EnhancedMonitoring[0].ShardLevelMetrics) != 2 {
		t.Fatalf("updated settings: %+v", d)
	}
	if out := e.put(*arn, "key", "encrypted"); out.EncryptionType != types.EncryptionTypeKms {
		t.Fatalf("put encryption: %+v", out)
	}
	_, err = e.c.StopStreamEncryption(e.ctx, &sdk.StopStreamEncryptionInput{StreamARN: arn, EncryptionType: types.EncryptionTypeKms, KeyId: d.KeyId})
	check(t, err)
	_, err = e.c.DecreaseStreamRetentionPeriod(e.ctx, &sdk.DecreaseStreamRetentionPeriodInput{StreamARN: arn, RetentionPeriodHours: aws.Int32(24)})
	check(t, err)
	disabled, err := e.c.DisableEnhancedMonitoring(e.ctx, &sdk.DisableEnhancedMonitoringInput{
		StreamARN: arn, ShardLevelMetrics: []types.MetricsName{types.MetricsNameIncomingBytes},
	})
	check(t, err)
	d = e.summary(*arn)
	if aws.ToInt32(d.RetentionPeriodHours) != 24 || d.EncryptionType != types.EncryptionTypeNone ||
		!slices.Equal(disabled.DesiredShardLevelMetrics, []types.MetricsName{types.MetricsNameIncomingRecords}) ||
		!slices.Equal(d.EnhancedMonitoring[0].ShardLevelMetrics, disabled.DesiredShardLevelMetrics) {
		t.Fatalf("reset settings: %+v", d)
	}
}

func TestClientRecords(t *testing.T) {
	e := start(t)
	arn := e.create("records", 2)
	const low = "shardId-000000000000"
	const high = "shardId-000000000001"
	first := e.put(arn, "alpha", "first")
	if aws.ToString(first.ShardId) != low {
		t.Fatalf("alpha went to %s", aws.ToString(first.ShardId))
	}
	latest := e.iterator(arn, low, types.ShardIteratorTypeLatest, nil, nil)
	e.clock.Advance(time.Second)
	secondTime := e.clock.Now()
	batch, err := e.c.PutRecords(e.ctx, &sdk.PutRecordsInput{StreamARN: aws.String(arn), Records: []types.PutRecordsRequestEntry{
		{PartitionKey: aws.String("beta"), Data: []byte("right")},
		{PartitionKey: aws.String("beta"), ExplicitHashKey: aws.String("0"), Data: []byte("override")},
		{PartitionKey: aws.String("alpha"), ExplicitHashKey: aws.String("-1"), Data: []byte("bad")},
		{PartitionKey: aws.String("alpha"), Data: []byte("last")},
		{PartitionKey: aws.String("omega"), ExplicitHashKey: aws.String("340282366920938463463374607431768211455"), Data: []byte("right again")},
	}})
	check(t, err)
	if aws.ToInt32(batch.FailedRecordCount) != 1 || len(batch.Records) != 5 ||
		aws.ToString(batch.Records[0].ShardId) != high || aws.ToString(batch.Records[1].ShardId) != low ||
		aws.ToString(batch.Records[2].ErrorCode) != "InvalidArgumentException" || aws.ToString(batch.Records[3].ShardId) != low ||
		aws.ToString(batch.Records[4].ShardId) != high {
		t.Fatalf("batch: %+v", batch)
	}
	e.clock.Advance(time.Second)
	lowIt := e.iterator(arn, low, types.ShardIteratorTypeTrimHorizon, nil, nil)
	page := e.read(lowIt, aws.Int32(1))
	requireBodies(t, page.Records, "first")
	if aws.ToInt64(page.MillisBehindLatest) <= 0 {
		t.Fatalf("lag = %v", page.MillisBehindLatest)
	}
	last := e.read(page.NextShardIterator, nil)
	requireBodies(t, last.Records, "override", "last")
	if aws.ToInt64(last.MillisBehindLatest) != 0 ||
		aws.ToString(last.Records[0].PartitionKey) != "beta" ||
		aws.ToString(last.Records[0].SequenceNumber) != aws.ToString(batch.Records[1].SequenceNumber) ||
		aws.ToString(last.Records[1].SequenceNumber) != aws.ToString(batch.Records[3].SequenceNumber) {
		t.Fatalf("last page: %+v", last)
	}
	requireBodies(t, e.read(e.iterator(arn, high, types.ShardIteratorTypeTrimHorizon, nil, nil), nil).Records, "right", "right again")
	requireBodies(t, e.read(latest, nil).Records, "override", "last")
	requireBodies(t, e.read(e.iterator(arn, low, types.ShardIteratorTypeAtSequenceNumber, batch.Records[1].SequenceNumber, nil), nil).Records, "override", "last")
	requireBodies(t, e.read(e.iterator(arn, low, types.ShardIteratorTypeAfterSequenceNumber, batch.Records[1].SequenceNumber, nil), nil).Records, "last")
	requireBodies(t, e.read(e.iterator(arn, low, types.ShardIteratorTypeAtTimestamp, nil, &secondTime), nil).Records, "override", "last")
	e.clock.Advance(5 * time.Minute)
	_, err = e.c.GetRecords(e.ctx, &sdk.GetRecordsInput{ShardIterator: lowIt})
	errorCode(t, err, "ExpiredIteratorException")
	e.clock.Advance(24 * time.Hour)
	fresh := e.put(arn, "alpha", "fresh")
	e.svc.Tick(e.ctx)
	if aws.ToString(fresh.SequenceNumber) == aws.ToString(first.SequenceNumber) {
		t.Fatal("sequence number reused after trimming")
	}
	requireBodies(t, e.read(e.iterator(arn, low, types.ShardIteratorTypeTrimHorizon, nil, nil), nil).Records, "fresh")
}

func TestClientReshardAndReceive(t *testing.T) {
	e := start(t)
	arn := e.create("reshard", 2)
	before := []*sdk.PutRecordOutput{e.put(arn, "alpha", "left parent"), e.put(arn, "beta", "right parent")}
	e.clock.Advance(time.Second)
	out, err := e.c.UpdateShardCount(e.ctx, &sdk.UpdateShardCountInput{
		StreamARN: aws.String(arn), TargetShardCount: aws.Int32(4), ScalingType: types.ScalingTypeUniformScaling,
	})
	check(t, err)
	if aws.ToInt32(out.CurrentShardCount) != 2 || aws.ToInt32(out.TargetShardCount) != 4 || aws.ToInt32(e.summary(arn).OpenShardCount) != 4 {
		t.Fatalf("scale result: %+v", out)
	}
	parents, err := e.c.ListShards(e.ctx, &sdk.ListShardsInput{StreamARN: aws.String(arn)})
	check(t, err)
	if len(parents.Shards) != 6 {
		t.Fatalf("all shards: %+v", parents.Shards)
	}
	targets := awslocal.NewTargets()
	targets.Register("kinesis", e.svc)
	check(t, targets.Send(e.ctx, arn, awslocal.Message{Body: []byte("from target"), GroupID: "alpha"}))
	check(t, e.svc.Receive(e.ctx, arn, awslocal.Message{Body: []byte("random partition")}))
	for i, want := range []string{"left parent", "right parent"} {
		id := aws.ToString(before[i].ShardId)
		if parents.Shards[i].SequenceNumberRange.EndingSequenceNumber == nil {
			t.Fatalf("parent %s still open", id)
		}
		end := e.read(e.iterator(arn, id, types.ShardIteratorTypeTrimHorizon, nil, nil), nil)
		requireBodies(t, end.Records, want)
		if end.NextShardIterator != nil || len(end.ChildShards) != 2 {
			t.Fatalf("closed shard response: %+v", end)
		}
	}
	latest, err := e.c.ListShards(e.ctx, &sdk.ListShardsInput{StreamARN: aws.String(arn), ShardFilter: &types.ShardFilter{Type: types.ShardFilterTypeAtLatest}})
	check(t, err)
	if len(latest.Shards) != 4 {
		t.Fatalf("latest shards: %+v", latest.Shards)
	}
	var delivered []string
	for _, sh := range latest.Shards {
		if sh.ParentShardId == nil {
			t.Fatalf("child missing parent: %+v", sh)
		}
		records := e.read(e.iterator(arn, aws.ToString(sh.ShardId), types.ShardIteratorTypeTrimHorizon, nil, nil), nil).Records
		delivered = append(delivered, recordBodies(records)...)
		for _, rec := range records {
			if string(rec.Data) == "from target" && (*sh.ShardId != "shardId-000000000002" || aws.ToString(rec.PartitionKey) != "alpha") {
				t.Fatalf("target record routed to %s with key %s", *sh.ShardId, aws.ToString(rec.PartitionKey))
			}
			if aws.ToString(rec.PartitionKey) == "" {
				t.Fatal("missing partition key")
			}
		}
	}
	slices.Sort(delivered)
	if !slices.Equal(delivered, []string{"from target", "random partition"}) {
		t.Fatalf("delivered = %q", delivered)
	}
	left, right := latest.Shards[0], latest.Shards[1]
	_, err = e.c.MergeShards(e.ctx, &sdk.MergeShardsInput{StreamARN: aws.String(arn), ShardToMerge: left.ShardId, AdjacentShardToMerge: right.ShardId})
	check(t, err)
	merged := e.put(arn, "alpha", "merged")
	if aws.ToString(merged.ShardId) != "shardId-000000000006" {
		t.Fatalf("post-merge route: %+v", merged)
	}
	fromMerge, err := e.c.ListShards(e.ctx, &sdk.ListShardsInput{StreamARN: aws.String(arn), ExclusiveStartShardId: latest.Shards[3].ShardId})
	check(t, err)
	if len(fromMerge.Shards) != 1 || aws.ToString(fromMerge.Shards[0].ParentShardId) != *left.ShardId ||
		aws.ToString(fromMerge.Shards[0].AdjacentParentShardId) != *right.ShardId {
		t.Fatalf("merged lineage: %+v", fromMerge.Shards)
	}
	_, err = e.c.SplitShard(e.ctx, &sdk.SplitShardInput{StreamARN: aws.String(arn), ShardToSplit: merged.ShardId,
		NewStartingHashKey: right.HashKeyRange.StartingHashKey})
	check(t, err)
	if aws.ToInt32(e.summary(arn).OpenShardCount) != 4 {
		t.Fatal("split did not restore four open shards")
	}
	drained := e.read(e.iterator(arn, *merged.ShardId, types.ShardIteratorTypeTrimHorizon, nil, nil), nil)
	requireBodies(t, drained.Records, "merged")
	if len(drained.ChildShards) != 2 {
		t.Fatalf("split children: %+v", drained.ChildShards)
	}
}

func TestClientConsumersTagsAndPolicies(t *testing.T) {
	e := start(t)
	arn := aws.String(e.create("resources", 1))
	_, err := e.c.AddTagsToStream(e.ctx, &sdk.AddTagsToStreamInput{StreamARN: arn, Tags: map[string]string{"team": "platform", "cost": "infra"}})
	check(t, err)
	page, err := e.c.ListTagsForStream(e.ctx, &sdk.ListTagsForStreamInput{StreamARN: arn, Limit: aws.Int32(1)})
	check(t, err)
	if len(page.Tags) != 1 || aws.ToString(page.Tags[0].Key) != "cost" || !aws.ToBool(page.HasMoreTags) {
		t.Fatalf("first tag page: %+v", page)
	}
	last, err := e.c.ListTagsForStream(e.ctx, &sdk.ListTagsForStreamInput{StreamARN: arn, ExclusiveStartTagKey: page.Tags[0].Key})
	check(t, err)
	if len(last.Tags) != 1 || aws.ToString(last.Tags[0].Value) != "platform" || aws.ToBool(last.HasMoreTags) {
		t.Fatalf("last tag page: %+v", last)
	}
	_, err = e.c.RemoveTagsFromStream(e.ctx, &sdk.RemoveTagsFromStreamInput{StreamARN: arn, TagKeys: []string{"cost"}})
	check(t, err)
	streamTags, err := e.c.ListTagsForResource(e.ctx, &sdk.ListTagsForResourceInput{ResourceARN: arn})
	check(t, err)
	if len(streamTags.Tags) != 1 || aws.ToString(streamTags.Tags[0].Key) != "team" {
		t.Fatalf("stream tags: %+v", streamTags)
	}

	reader, err := e.c.RegisterStreamConsumer(e.ctx, &sdk.RegisterStreamConsumerInput{StreamARN: arn, ConsumerName: aws.String("reader"),
		Tags: map[string]string{"initial": "value"}})
	check(t, err)
	consumerARN := reader.Consumer.ConsumerARN
	if reader.Consumer.ConsumerStatus != types.ConsumerStatusActive || reader.Consumer.ConsumerCreationTimestamp == nil {
		t.Fatalf("new consumer: %+v", reader.Consumer)
	}
	_, err = e.c.RegisterStreamConsumer(e.ctx, &sdk.RegisterStreamConsumerInput{StreamARN: arn, ConsumerName: aws.String("reader")})
	errorCode(t, err, "ResourceInUseException")
	_, err = e.c.RegisterStreamConsumer(e.ctx, &sdk.RegisterStreamConsumerInput{StreamARN: arn, ConsumerName: aws.String("second")})
	check(t, err)
	desc, err := e.c.DescribeStreamConsumer(e.ctx, &sdk.DescribeStreamConsumerInput{StreamARN: arn, ConsumerName: aws.String("reader")})
	check(t, err)
	if aws.ToString(desc.ConsumerDescription.ConsumerARN) != *consumerARN || aws.ToString(desc.ConsumerDescription.StreamARN) != *arn {
		t.Fatalf("consumer description: %+v", desc.ConsumerDescription)
	}
	listing, err := e.c.ListStreamConsumers(e.ctx, &sdk.ListStreamConsumersInput{StreamARN: arn, MaxResults: aws.Int32(1)})
	check(t, err)
	if len(listing.Consumers) != 1 || aws.ToString(listing.Consumers[0].ConsumerARN) != *consumerARN || listing.NextToken == nil {
		t.Fatalf("first consumer page: %+v", listing)
	}
	more, err := e.c.ListStreamConsumers(e.ctx, &sdk.ListStreamConsumersInput{StreamARN: arn, NextToken: listing.NextToken})
	check(t, err)
	if len(more.Consumers) != 1 || aws.ToString(more.Consumers[0].ConsumerName) != "second" || more.NextToken != nil {
		t.Fatalf("last consumer page: %+v", more)
	}
	_, err = e.c.DeleteStream(e.ctx, &sdk.DeleteStreamInput{StreamARN: arn})
	errorCode(t, err, "ResourceInUseException")
	_, err = e.c.TagResource(e.ctx, &sdk.TagResourceInput{ResourceARN: consumerARN, Tags: map[string]string{"owner": "reader"}})
	check(t, err)
	consumerTags, err := e.c.ListTagsForResource(e.ctx, &sdk.ListTagsForResourceInput{ResourceARN: consumerARN})
	check(t, err)
	if len(consumerTags.Tags) != 2 || aws.ToString(consumerTags.Tags[0].Key) != "initial" ||
		aws.ToString(consumerTags.Tags[1].Value) != "reader" {
		t.Fatalf("consumer tags: %+v", consumerTags)
	}
	_, err = e.c.UntagResource(e.ctx, &sdk.UntagResourceInput{ResourceARN: consumerARN, TagKeys: []string{"initial"}})
	check(t, err)
	consumerTags, err = e.c.ListTagsForResource(e.ctx, &sdk.ListTagsForResourceInput{ResourceARN: consumerARN})
	check(t, err)
	if len(consumerTags.Tags) != 1 || aws.ToString(consumerTags.Tags[0].Key) != "owner" {
		t.Fatalf("untagged consumer: %+v", consumerTags)
	}
	for _, resource := range []struct {
		arn    *string
		action string
	}{{arn, "GetRecords"}, {consumerARN, "SubscribeToShard"}} {
		policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::123456789012:root"},"Action":"kinesis:` +
			resource.action + `","Resource":"` + *resource.arn + `"}]}`
		_, err = e.c.PutResourcePolicy(e.ctx, &sdk.PutResourcePolicyInput{ResourceARN: resource.arn, Policy: aws.String(policy)})
		check(t, err)
		got, err := e.c.GetResourcePolicy(e.ctx, &sdk.GetResourcePolicyInput{ResourceARN: resource.arn})
		check(t, err)
		if aws.ToString(got.Policy) != policy {
			t.Fatalf("policy = %s, want %s", aws.ToString(got.Policy), policy)
		}
		_, err = e.c.DeleteResourcePolicy(e.ctx, &sdk.DeleteResourcePolicyInput{ResourceARN: resource.arn})
		check(t, err)
		_, err = e.c.GetResourcePolicy(e.ctx, &sdk.GetResourcePolicyInput{ResourceARN: resource.arn})
		errorCode(t, err, "ResourceNotFoundException")
	}
	_, err = e.c.DeregisterStreamConsumer(e.ctx, &sdk.DeregisterStreamConsumerInput{ConsumerARN: consumerARN})
	check(t, err)
	_, err = e.c.DescribeStreamConsumer(e.ctx, &sdk.DescribeStreamConsumerInput{ConsumerARN: consumerARN})
	errorCode(t, err, "ResourceNotFoundException")
	if got := aws.ToInt32(e.summary(*arn).ConsumerCount); got != 1 {
		t.Fatalf("consumer count = %d", got)
	}
	_, err = e.c.DeleteStream(e.ctx, &sdk.DeleteStreamInput{StreamARN: arn, EnforceConsumerDeletion: aws.Bool(true)})
	check(t, err)
	_, err = e.c.ListStreamConsumers(e.ctx, &sdk.ListStreamConsumersInput{StreamARN: arn})
	errorCode(t, err, "ResourceNotFoundException")
}

func TestClientBatchThroughput(t *testing.T) {
	e := start(t)
	arn := e.create("throughput", 1)
	records := []types.PutRecordsRequestEntry{
		{PartitionKey: aws.String("key"), Data: make([]byte, 600<<10)},
		{PartitionKey: aws.String("key"), Data: make([]byte, 600<<10)},
	}
	batch, err := e.c.PutRecords(e.ctx, &sdk.PutRecordsInput{StreamARN: aws.String(arn), Records: records})
	check(t, err)
	if aws.ToInt32(batch.FailedRecordCount) != 1 || batch.Records[0].SequenceNumber == nil ||
		aws.ToString(batch.Records[1].ErrorCode) != "ProvisionedThroughputExceededException" {
		t.Fatalf("batch throughput result: %+v", batch)
	}
	e.clock.Advance(time.Second)
	retry, err := e.c.PutRecords(e.ctx, &sdk.PutRecordsInput{StreamARN: aws.String(arn), Records: records[1:]})
	check(t, err)
	if aws.ToInt32(retry.FailedRecordCount) != 0 || retry.Records[0].SequenceNumber == nil {
		t.Fatalf("retry result: %+v", retry)
	}
}
