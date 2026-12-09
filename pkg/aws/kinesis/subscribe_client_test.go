package kinesis_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	sdk "github.com/aws/aws-sdk-go-v2/service/kinesis"
	"github.com/aws/aws-sdk-go-v2/service/kinesis/types"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/edge"
	"github.com/6cclab/stackyard/pkg/aws/kinesis"
	"github.com/6cclab/stackyard/pkg/local"
)

func TestClientSubscribeToShard(t *testing.T) {
	for _, tc := range []struct {
		name  string
		h2c   bool
		major int
	}{{"h2c", true, 2}, {"chunked", false, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			clock := awstest.NewClock()
			svc := kinesis.Open(t.TempDir(), clock.Now)
			defer svc.Close()
			handler := edge.New(nil, awslocal.DefaultRegion)
			handler.Handle("kinesis", svc.Handler(), kinesis.TargetPrefix)
			manager := local.NewServerManager(awslocal.HealthPath)
			manager.Register("edge", "127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.ProtoMajor != tc.major {
					t.Errorf("request protocol = %s, want HTTP/%d", r.Proto, tc.major)
				}
				handler.ServeHTTP(w, r)
			}))
			manager.OnShutdown("edge", svc.EndRequests)
			check(t, manager.Listen())
			serverCtx, stop := context.WithCancel(t.Context())
			stopped := make(chan error, 1)
			go func() { stopped <- manager.Serve(serverCtx) }()
			defer func() {
				stop()
				check(t, <-stopped)
			}()

			protocols := new(http.Protocols)
			protocols.SetHTTP1(!tc.h2c)
			protocols.SetUnencryptedHTTP2(tc.h2c)
			transport := &http.Transport{Protocols: protocols}
			defer transport.CloseIdleConnections()
			c := sdk.NewFromConfig(aws.Config{
				Region:       awslocal.DefaultRegion,
				Credentials:  credentials.NewStaticCredentialsProvider("test", "test", ""),
				BaseEndpoint: aws.String("http://" + manager.Addr("edge")),
				HTTPClient:   &http.Client{Transport: transport},
				Retryer:      func() aws.Retryer { return aws.NopRetryer{} },
			})
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			e := clientEnv{t, ctx, svc, clock, c}
			arn := e.create("fanout", 1)
			before := e.put(arn, "key", "before")
			shard := before.ShardId
			consumer, err := c.RegisterStreamConsumer(ctx, &sdk.RegisterStreamConsumerInput{
				StreamARN: &arn, ConsumerName: aws.String("reader"),
			})
			check(t, err)
			input := &sdk.SubscribeToShardInput{
				ConsumerARN: consumer.Consumer.ConsumerARN, ShardId: shard,
				StartingPosition: &types.StartingPosition{Type: types.ShardIteratorTypeLatest},
			}
			out, err := c.SubscribeToShard(ctx, input)
			check(t, err)
			stream := out.GetStream()
			defer stream.Close()
			_, err = c.SubscribeToShard(ctx, input)
			errorCode(t, err, "ResourceInUseException")

			clock.Advance(time.Second)
			pushedAt := clock.Now()
			record := e.put(arn, "key", "pushed")
			select {
			case value := <-stream.Events():
				event, ok := value.(*types.SubscribeToShardEventStreamMemberSubscribeToShardEvent)
				if !ok || len(event.Value.Records) != 1 || string(event.Value.Records[0].Data) != "pushed" ||
					aws.ToString(event.Value.ContinuationSequenceNumber) != aws.ToString(record.SequenceNumber) {
					t.Fatalf("unexpected event %#v, stream error %v", value, stream.Err())
				}
			case <-ctx.Done():
				t.Fatal("record did not arrive before the test deadline")
			}

			_, err = c.PutRecords(ctx, &sdk.PutRecordsInput{StreamARN: &arn, Records: []types.PutRecordsRequestEntry{
				{PartitionKey: aws.String("key"), Data: []byte("batch")},
			}})
			check(t, err)
			batch, ok := (<-stream.Events()).(*types.SubscribeToShardEventStreamMemberSubscribeToShardEvent)
			if !ok || len(batch.Value.Records) != 1 || string(batch.Value.Records[0].Data) != "batch" {
				t.Fatalf("PutRecords event = %#v, stream error %v", batch, stream.Err())
			}

			clock.Advance(5*time.Minute + time.Second)
			svc.Tick(ctx)
			select {
			case value, open := <-stream.Events():
				if open {
					t.Fatalf("event after subscription expiry: %v", value)
				}
				check(t, stream.Err())
			case <-ctx.Done():
				t.Fatal("subscription did not expire")
			}

			_, err = c.SplitShard(ctx, &sdk.SplitShardInput{
				StreamARN: &arn, ShardToSplit: shard,
				NewStartingHashKey: aws.String("170141183460469231731687303715884105728"),
			})
			check(t, err)
			for _, start := range []struct {
				position types.StartingPosition
				first    string
				count    int
			}{
				{types.StartingPosition{Type: types.ShardIteratorTypeTrimHorizon}, "before", 3},
				{types.StartingPosition{Type: types.ShardIteratorTypeAtSequenceNumber, SequenceNumber: before.SequenceNumber}, "before", 3},
				{types.StartingPosition{Type: types.ShardIteratorTypeAfterSequenceNumber, SequenceNumber: before.SequenceNumber}, "pushed", 2},
				{types.StartingPosition{Type: types.ShardIteratorTypeAtTimestamp, Timestamp: &pushedAt}, "pushed", 2},
			} {
				input.StartingPosition = &start.position
				out, err := c.SubscribeToShard(ctx, input)
				check(t, err)
				closed := out.GetStream()
				event, ok := (<-closed.Events()).(*types.SubscribeToShardEventStreamMemberSubscribeToShardEvent)
				if !ok || len(event.Value.Records) != start.count || string(event.Value.Records[0].Data) != start.first ||
					len(event.Value.ChildShards) != 2 || aws.ToString(event.Value.ContinuationSequenceNumber) != "" {
					t.Fatalf("%s closed shard event = %#v, stream error %v", start.position.Type, event, closed.Err())
				}
				if _, open := <-closed.Events(); open {
					t.Fatal("closed shard subscription continued after its final event")
				}
				check(t, closed.Err())
				check(t, closed.Close())
			}
		})
	}
}
