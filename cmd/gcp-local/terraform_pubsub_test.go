package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// checkPubSubSchema uses what examples/gcp/terraform/pubsub-schema made, through
// Google's Pub/Sub client: a message that fits the topic's schema goes
// through (with the schema attributes), one that doesn't is refused, an ack on
// the exactly-once subscription reports success, and a snapshot taken before
// the ack brings the message back with a seek.
func checkPubSubSchema(t *testing.T, base int, _ func(string) string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute) // backstop
	defer cancel()
	conn, err := grpc.NewClient(fmt.Sprintf("localhost:%d", base+portIndex("pubsub")), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// PUBSUB_EMULATOR_HOST is how a client finds the emulator; this test hands
	// the connection over instead, as it can't set the variable in a parallel test.
	client, err := pubsub.NewClient(ctx, "my-project", option.WithGRPCConn(conn))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	const subscription = "projects/my-project/subscriptions/orders-billing"
	sub, err := client.SubscriptionAdminClient.GetSubscription(ctx, &pubsubpb.GetSubscriptionRequest{Subscription: subscription})
	if err != nil || !sub.EnableExactlyOnceDelivery || !sub.RetainAckedMessages {
		t.Fatalf("subscription: %v %v", sub, err)
	}
	topic, err := client.TopicAdminClient.GetTopic(ctx, &pubsubpb.GetTopicRequest{Topic: "projects/my-project/topics/orders"})
	if err != nil || topic.SchemaSettings.GetSchema() != "projects/my-project/schemas/order" || topic.SchemaSettings.Encoding != pubsubpb.Encoding_JSON {
		t.Fatalf("topic: %v %v", topic, err)
	}

	pub := client.Publisher("orders")
	defer pub.Stop()
	if _, err := pub.Publish(ctx, &pubsub.Message{Data: []byte(`{"id":"o1","total":"forty-two"}`)}).Get(ctx); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid message: %v", err)
	}
	if _, err := pub.Publish(ctx, &pubsub.Message{Data: []byte(`{"id":"o1","total":42}`)}).Get(ctx); err != nil {
		t.Fatalf("valid message: %v", err)
	}

	const snapshot = "projects/my-project/snapshots/before-ack"
	if _, err := client.SubscriptionAdminClient.CreateSnapshot(ctx, &pubsubpb.CreateSnapshotRequest{Name: snapshot, Subscription: subscription}); err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	receiveOne := func() (attrs map[string]string, ack pubsub.AcknowledgeStatus) {
		rctx, rcancel := context.WithCancel(ctx)
		defer rcancel()
		var once sync.Once
		err := client.Subscriber("orders-billing").Receive(rctx, func(_ context.Context, m *pubsub.Message) {
			once.Do(func() {
				attrs = m.Attributes
				ack, _ = m.AckWithResult().Get(ctx)
				rcancel()
			})
		})
		if err != nil {
			t.Fatalf("receive: %v", err)
		}
		return attrs, ack
	}
	attrs, ack := receiveOne()
	if ack != pubsub.AcknowledgeStatusSuccess {
		t.Errorf("ack status %v", ack)
	}
	if attrs["googclient_schemaname"] != "projects/my-project/schemas/order" || attrs["googclient_schemaencoding"] != "JSON" || attrs["googclient_schemarevisionid"] == "" {
		t.Errorf("schema attributes %v", attrs)
	}

	if _, err := client.SubscriptionAdminClient.Seek(ctx, &pubsubpb.SeekRequest{Subscription: subscription, Target: &pubsubpb.SeekRequest_Snapshot{Snapshot: snapshot}}); err != nil {
		t.Fatalf("seek: %v", err)
	}
	if attrs, ack = receiveOne(); ack != pubsub.AcknowledgeStatusSuccess || !strings.Contains(attrs["googclient_schemaname"], "order") {
		t.Errorf("after seek: %v %v", attrs, ack)
	}

	// The proto topic takes binary messages: field 1 (order_id) = "o1", field 2 = 3.
	ship := client.Publisher("shipments")
	defer ship.Stop()
	if _, err := ship.Publish(ctx, &pubsub.Message{Data: []byte{0x0a, 0x02, 'o', '1', 0x10, 0x03}}).Get(ctx); err != nil {
		t.Errorf("valid shipment: %v", err)
	}
	if _, err := ship.Publish(ctx, &pubsub.Message{Data: []byte{0x0a, 0x09, 'o'}}).Get(ctx); status.Code(err) != codes.InvalidArgument {
		t.Errorf("truncated shipment: %v", err)
	}
}

// checkPubSubCrossProject publishes in the publisher project with Google's
// Go client and receives in the subscriber project, through what
// examples/gcp/terraform/pubsub-cross-project made.
func checkPubSubCrossProject(t *testing.T, base int, output func(string) string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute) // backstop
	defer cancel()
	conn, err := grpc.NewClient(fmt.Sprintf("localhost:%d", base+portIndex("pubsub")), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := func(project string) *pubsub.Client {
		c, err := pubsub.NewClient(ctx, project, option.WithGRPCConn(conn))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	dev, prod := client("shop-dev"), client("shop-prod")
	if _, err := dev.Publisher("orders").Publish(ctx, &pubsub.Message{Data: []byte("order 7")}).Get(ctx); err != nil {
		t.Fatal(err)
	}
	sub := output("subscription")
	if sub != "projects/shop-prod/subscriptions/orders-from-dev" {
		t.Fatalf("subscription output: %q", sub)
	}
	res, err := prod.SubscriptionAdminClient.Pull(ctx, &pubsubpb.PullRequest{Subscription: sub, MaxMessages: 10, ReturnImmediately: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.ReceivedMessages) != 1 || string(res.ReceivedMessages[0].Message.Data) != "order 7" {
		t.Fatalf("shop-prod received %v", res.ReceivedMessages)
	}
	if err := prod.SubscriptionAdminClient.Acknowledge(ctx, &pubsubpb.AcknowledgeRequest{Subscription: sub, AckIds: []string{res.ReceivedMessages[0].AckId}}); err != nil {
		t.Fatal(err)
	}
	pol, err := dev.TopicAdminClient.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: "projects/shop-dev/topics/orders"})
	if err != nil || !strings.Contains(fmt.Sprint(pol.Bindings), "orders-worker@shop-prod.iam.gserviceaccount.com") {
		t.Errorf("the topic's policy: %v %v", pol, err)
	}
}
