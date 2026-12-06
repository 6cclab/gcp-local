package pubsub

// Exactly-once delivery, through the real Go client (Receive and its
// AckWithResult) and through the raw RPCs for the error details the client
// reads.

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

func (e *emulator) eodSub(id, topic string) {
	e.t.Helper()
	e.sub(&pubsubpb.Subscription{Name: subName(id), Topic: topicName(topic), EnableExactlyOnceDelivery: true})
}

// failedAcks returns the ack IDs an error lists as failed, with each reason.
func failedAcks(t *testing.T, err error) map[string]string {
	t.Helper()
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.FailedPrecondition {
		t.Fatalf("want FAILED_PRECONDITION, got %v", err)
	}
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok {
			return info.Metadata
		}
	}
	t.Fatalf("no ErrorInfo in %v", st.Proto())
	return nil
}

func (e *emulator) ackErr(subID string, ids ...string) error {
	return e.client.SubscriptionAdminClient.Acknowledge(context.Background(), &pubsubpb.AcknowledgeRequest{Subscription: subName(subID), AckIds: ids})
}

func (e *emulator) modackErr(subID string, seconds int32, ids ...string) error {
	return e.client.SubscriptionAdminClient.ModifyAckDeadline(context.Background(), &pubsubpb.ModifyAckDeadlineRequest{
		Subscription: subName(subID), AckIds: ids, AckDeadlineSeconds: seconds})
}

func TestExactlyOnceAckIDsAreGoodOnce(t *testing.T) {
	e := newEmulator(t)
	e.topic("eo-topic")
	e.eodSub("eo-sub", "eo-topic")
	e.publish("eo-topic", &pubsub.Message{Data: []byte("a")})
	m := e.pull("eo-sub", 1)[0]

	if err := e.ackErr("eo-sub", m.AckId); err != nil {
		t.Fatalf("first ack: %v", err)
	}
	meta := failedAcks(t, e.ackErr("eo-sub", m.AckId))
	if meta[m.AckId] != "PERMANENT_FAILURE_INVALID_ACK_ID" || len(meta) != 1 {
		t.Errorf("second ack of the same ID: %v", meta)
	}
	if got := e.pull("eo-sub", 1); len(got) != 0 {
		t.Errorf("acked message came back: %v", data(got))
	}
}

func TestExactlyOnceLeaseExpires(t *testing.T) {
	e := newEmulator(t)
	e.topic("eo-topic")
	e.eodSub("eo-sub", "eo-topic")
	e.publish("eo-topic", &pubsub.Message{Data: []byte("a")})
	first := e.pull("eo-sub", 1)[0]

	// While the lease is held the message isn't redelivered, and extending
	// the lease keeps it held.
	e.advance(9 * time.Second)
	if got := e.pull("eo-sub", 1); len(got) != 0 {
		t.Fatalf("redelivered while leased: %v", data(got))
	}
	if err := e.modackErr("eo-sub", 60, first.AckId); err != nil {
		t.Fatalf("extend: %v", err)
	}
	e.advance(50 * time.Second)
	if got := e.pull("eo-sub", 1); len(got) != 0 {
		t.Fatalf("redelivered during the extension: %v", data(got))
	}

	// Past the deadline the ack ID is dead, for acks, extensions and nacks.
	e.advance(11 * time.Second)
	for name, err := range map[string]error{"ack": e.ackErr("eo-sub", first.AckId), "extend": e.modackErr("eo-sub", 30, first.AckId), "nack": e.modackErr("eo-sub", 0, first.AckId)} {
		if failedAcks(t, err)[first.AckId] != "PERMANENT_FAILURE_INVALID_ACK_ID" {
			t.Errorf("%s with an expired ack ID: %v", name, err)
		}
	}
	second := e.pull("eo-sub", 1)
	if len(second) != 1 || second[0].AckId == first.AckId {
		t.Fatalf("redelivery: %v", second)
	}
	if err := e.ackErr("eo-sub", second[0].AckId); err != nil {
		t.Errorf("ack of the new lease: %v", err)
	}
	// The old ID stays dead after the message is acked under the new one.
	failedAcks(t, e.ackErr("eo-sub", first.AckId))
}

func TestExactlyOnceNackReleasesTheLease(t *testing.T) {
	e := newEmulator(t)
	e.topic("eo-topic")
	e.eodSub("eo-sub", "eo-topic")
	e.publish("eo-topic", &pubsub.Message{Data: []byte("a")})
	m := e.pull("eo-sub", 1)[0]
	if err := e.modackErr("eo-sub", 0, m.AckId); err != nil {
		t.Fatal(err)
	}
	again := e.pull("eo-sub", 1)
	if len(again) != 1 {
		t.Fatalf("after nack: %v", data(again))
	}
	failedAcks(t, e.ackErr("eo-sub", m.AckId)) // the nacked lease is gone
}

// A batch with good and bad ack IDs acks the good ones and names only the bad.
func TestExactlyOnceMixedBatch(t *testing.T) {
	e := newEmulator(t)
	e.topic("eo-topic")
	e.eodSub("eo-sub", "eo-topic")
	e.publish("eo-topic", &pubsub.Message{Data: []byte("a")}, &pubsub.Message{Data: []byte("b")})
	got := e.pull("eo-sub", 2)
	meta := failedAcks(t, e.ackErr("eo-sub", got[0].AckId, "not-an-ack-id", got[1].AckId, ""))
	if len(meta) != 2 || meta["not-an-ack-id"] == "" || meta[""] == "" {
		t.Errorf("failed IDs: %v", meta)
	}
	e.advance(time.Hour)
	if left := e.pull("eo-sub", 2); len(left) != 0 {
		t.Errorf("good ack IDs weren't acked: %v", data(left))
	}
}

func TestExactlyOnceSubscriptionRules(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	e.topic("eo-topic")
	_, err := e.client.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{
		Name: subName("pushy"), Topic: topicName("eo-topic"), EnableExactlyOnceDelivery: true,
		PushConfig: &pubsubpb.PushConfig{PushEndpoint: "http://localhost:1/x"},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("exactly-once with a push endpoint: %v", err)
	}

	// Turning it on later works, and shows in the subscription.
	e.sub(&pubsubpb.Subscription{Name: subName("later"), Topic: topicName("eo-topic")})
	got, err := e.client.SubscriptionAdminClient.UpdateSubscription(ctx, &pubsubpb.UpdateSubscriptionRequest{
		Subscription: &pubsubpb.Subscription{Name: subName("later"), EnableExactlyOnceDelivery: true},
		UpdateMask:   &fieldmaskpb.FieldMask{Paths: []string{"enable_exactly_once_delivery"}},
	})
	if err != nil || !got.EnableExactlyOnceDelivery {
		t.Fatalf("update: %v %v", got, err)
	}
	err = e.client.SubscriptionAdminClient.ModifyPushConfig(ctx, &pubsubpb.ModifyPushConfigRequest{
		Subscription: subName("later"), PushConfig: &pubsubpb.PushConfig{PushEndpoint: "http://localhost:1/x"}})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("push endpoint on an exactly-once subscription: %v", err)
	}
}

// Receive with AckWithResult: a live lease acks with Success; an ack after the
// lease expired and the message went to another delivery reports InvalidAckID.
func TestExactlyOnceReceiveAckResults(t *testing.T) {
	e := newEmulator(t)
	e.topic("eo-topic")
	e.eodSub("eo-sub", "eo-topic")
	e.publish("eo-topic", &pubsub.Message{Data: []byte("a")})

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second) // backstop
	defer cancel()
	var mu sync.Mutex
	var deliveries int
	var results []pubsub.AcknowledgeStatus
	release := make(chan struct{})
	err := e.client.Subscriber("eo-sub").Receive(ctx, func(_ context.Context, m *pubsub.Message) {
		mu.Lock()
		deliveries++
		n := deliveries
		mu.Unlock()
		if n == 1 {
			// Hold the first delivery until its lease has expired on the
			// service clock and the message has been delivered again.
			e.advance(10 * time.Minute)
			<-release
		}
		st, _ := m.AckWithResult().Get(ctx)
		mu.Lock()
		results = append(results, st)
		done := len(results) == 2
		mu.Unlock()
		if n == 2 {
			close(release)
		}
		if done {
			cancel()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(results) != 2 {
		t.Fatalf("results %v", results)
	}
	// The second delivery acks first (the first one is still held).
	if results[0] != pubsub.AcknowledgeStatusSuccess || results[1] != pubsub.AcknowledgeStatusInvalidAckID {
		t.Errorf("ack results: %v, want [Success InvalidAckID]", results)
	}
}

func TestStreamingPullExactlyOnceConfirmations(t *testing.T) {
	e := newEmulator(t)
	e.topic("event")
	e.eodSub("consumer", "event")
	e.publish("event", &pubsub.Message{Data: []byte("order")})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := e.client.SubscriptionAdminClient.StreamingPull(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&pubsubpb.StreamingPullRequest{Subscription: subName("consumer"), StreamAckDeadlineSeconds: 10}); err != nil {
		t.Fatal(err)
	}
	res, err := stream.Recv()
	if err != nil || len(res.GetReceivedMessages()) != 1 || !res.GetSubscriptionProperties().GetExactlyOnceDeliveryEnabled() {
		t.Fatalf("delivery: %v, %v", res, err)
	}
	id := res.ReceivedMessages[0].AckId
	if err := stream.Send(&pubsubpb.StreamingPullRequest{
		ModifyDeadlineAckIds: []string{id, "invalid"}, ModifyDeadlineSeconds: []int32{60, 60},
	}); err != nil {
		t.Fatal(err)
	}
	res, err = stream.Recv()
	if c := res.GetModifyAckDeadlineConfirmation(); err != nil || !slices.Equal(c.GetAckIds(), []string{id}) || !slices.Equal(c.GetInvalidAckIds(), []string{"invalid"}) {
		t.Fatalf("deadline confirmation: %v, %v", res, err)
	}
	e.advance(11 * time.Second)
	e.svc.mu.Lock()
	db, err := e.svc.db(project)
	if err == nil {
		_, err = db.Exec(`CREATE TRIGGER fail_ack BEFORE DELETE ON pubsub_deliveries BEGIN SELECT RAISE(ABORT, 'simulated write failure'); END`)
	}
	e.svc.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&pubsubpb.StreamingPullRequest{AckIds: []string{id}}); err != nil {
		t.Fatal(err)
	}
	res, err = stream.Recv()
	if c := res.GetAcknowledgeConfirmation(); err != nil || !slices.Equal(c.GetTemporaryFailedAckIds(), []string{id}) {
		t.Fatalf("temporary ack failure: %v, %v", res, err)
	}
	e.svc.mu.Lock()
	_, err = db.Exec(`DROP TRIGGER fail_ack`)
	e.svc.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&pubsubpb.StreamingPullRequest{AckIds: []string{id, "invalid"}}); err != nil {
		t.Fatal(err)
	}
	res, err = stream.Recv()
	if c := res.GetAcknowledgeConfirmation(); err != nil || !slices.Equal(c.GetAckIds(), []string{id}) || !slices.Equal(c.GetInvalidAckIds(), []string{"invalid"}) {
		t.Fatalf("ack confirmation: %v, %v", res, err)
	}
	if err := stream.Send(&pubsubpb.StreamingPullRequest{AckIds: []string{id}}); err != nil {
		t.Fatal(err)
	}
	res, err = stream.Recv()
	if c := res.GetAcknowledgeConfirmation(); err != nil || !slices.Equal(c.GetInvalidAckIds(), []string{id}) {
		t.Fatalf("repeated ack confirmation: %v, %v", res, err)
	}
}
