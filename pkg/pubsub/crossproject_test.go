package pubsub

// Topics and subscriptions in different projects, as teams split them
// (one project publishes, another subscribes): the cross-project setups
// Pub/Sub allows, through Google's Go client, one client per project.

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/api/iterator"
)

const (
	devProject  = "shop-dev"
	prodProject = "shop-prod"
)

// clientFor is a client for another project on the emulator e serves.
func (e *emulator) clientFor(project string) *pubsub.Client {
	e.t.Helper()
	c, err := pubsub.NewClient(context.Background(), project) // PUBSUB_EMULATOR_HOST is set
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { c.Close() })
	return c
}

func TestCrossProject(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	clock := &stepClock{t: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	e := startEmulator(t, dir, clock)
	dev, prod := e.clientFor(devProject), e.clientFor(prodProject)

	topic := "projects/" + devProject + "/topics/orders"
	sub := "projects/" + prodProject + "/subscriptions/orders-from-dev"
	dead := "projects/" + devProject + "/topics/orders-dead"
	for _, name := range []string{topic, dead} {
		if _, err := dev.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	// The subscription lives in prod, on dev's topic, with a dead-letter
	// topic back in dev.
	if _, err := prod.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{Name: sub, Topic: topic,
		DeadLetterPolicy: &pubsubpb.DeadLetterPolicy{DeadLetterTopic: dead, MaxDeliveryAttempts: 5}}); err != nil {
		t.Fatal(err)
	}
	deadSub := "projects/" + devProject + "/subscriptions/orders-dead-sub"
	if _, err := dev.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{Name: deadSub, Topic: dead}); err != nil {
		t.Fatal(err)
	}

	// The topic lists its subscriptions in every project; each project
	// lists only its own subscriptions.
	var listed []string
	for it := dev.TopicAdminClient.ListTopicSubscriptions(ctx, &pubsubpb.ListTopicSubscriptionsRequest{Topic: topic}); ; {
		s, err := it.Next()
		if err == iterator.Done {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		listed = append(listed, s)
	}
	if !slices.Equal(listed, []string{sub}) {
		t.Errorf("the topic's subscriptions: %v", listed)
	}
	names := func(c *pubsub.Client, project string) []string {
		var out []string
		for it := c.SubscriptionAdminClient.ListSubscriptions(ctx, &pubsubpb.ListSubscriptionsRequest{Project: "projects/" + project}); ; {
			s, err := it.Next()
			if err == iterator.Done {
				return out
			} else if err != nil {
				t.Fatal(err)
			}
			out = append(out, s.Name)
		}
	}
	if got := names(prod, prodProject); !slices.Equal(got, []string{sub}) {
		t.Errorf("prod's subscriptions: %v", got)
	}
	if got := names(dev, devProject); !slices.Equal(got, []string{deadSub}) {
		t.Errorf("dev's subscriptions: %v", got)
	}

	// dev publishes; prod receives, through streaming pull.
	pub := dev.Publisher(topic)
	for _, d := range []string{"one", "two"} {
		if _, err := pub.Publish(ctx, &pubsub.Message{Data: []byte(d)}).Get(ctx); err != nil {
			t.Fatal(err)
		}
	}
	pub.Stop()
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second) // backstop
	var mu sync.Mutex
	var got []string
	if err := prod.Subscriber(sub).Receive(rctx, func(_ context.Context, m *pubsub.Message) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, string(m.Data))
		m.Ack()
		if len(got) == 2 {
			cancel()
		}
	}); err != nil {
		t.Fatal(err)
	}
	cancel()
	slices.Sort(got)
	if strings.Join(got, ",") != "one,two" {
		t.Fatalf("prod received %v", got)
	}

	// A message prod can't handle goes to the dead-letter topic in dev.
	if _, err := dev.Publisher(topic).Publish(ctx, &pubsub.Message{Data: []byte("poison")}).Get(ctx); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 5; attempt++ {
		m := e.pullFrom(prod, sub)
		if len(m) != 1 {
			t.Fatalf("attempt %d: %v", attempt, data(m))
		}
		if err := prod.SubscriptionAdminClient.ModifyAckDeadline(ctx, &pubsubpb.ModifyAckDeadlineRequest{Subscription: sub, AckIds: []string{m[0].AckId}}); err != nil {
			t.Fatal(err)
		}
	}
	if m := e.pullFrom(prod, sub); len(m) != 0 { // the pull after the last attempt moves it
		t.Fatalf("delivered after the last attempt: %v", data(m))
	}
	if m := e.pullFrom(dev, deadSub); strings.Join(data(m), ",") != "poison" {
		t.Errorf("dev's dead-letter subscription: %v", data(m))
	}

	// A snapshot of prod's subscription, and seeking back to it.
	snap := "projects/" + prodProject + "/snapshots/before"
	if _, err := prod.SubscriptionAdminClient.CreateSnapshot(ctx, &pubsubpb.CreateSnapshotRequest{Name: snap, Subscription: sub}); err != nil {
		t.Fatal(err)
	}
	if _, err := dev.Publisher(topic).Publish(ctx, &pubsub.Message{Data: []byte("three")}).Get(ctx); err != nil {
		t.Fatal(err)
	}
	e.ackAll(prod, sub)
	if _, err := prod.SubscriptionAdminClient.Seek(ctx, &pubsubpb.SeekRequest{Subscription: sub, Target: &pubsubpb.SeekRequest_Snapshot{Snapshot: snap}}); err != nil {
		t.Fatal(err)
	}
	if m := e.pullFrom(prod, sub); strings.Join(data(m), ",") != "three" {
		t.Errorf("after seeking to the snapshot: %v", data(m))
	}
	e.ackAll(prod, sub)

	// dev grants prod's service account on its topic, as a cross-project
	// setup in Google Cloud does; the policy is kept on the topic.
	member := "serviceAccount:orders-worker@" + prodProject + ".iam.gserviceaccount.com"
	if _, err := dev.TopicAdminClient.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: topic,
		Policy: &iampb.Policy{Bindings: []*iampb.Binding{{Role: "roles/pubsub.subscriber", Members: []string{member}}}}}); err != nil {
		t.Fatal(err)
	}

	// A message waiting for prod survives a restart, and new ones still
	// reach prod's subscription.
	if _, err := dev.Publisher(topic).Publish(ctx, &pubsub.Message{Data: []byte("waiting")}).Get(ctx); err != nil {
		t.Fatal(err)
	}
	e.stop()
	e = startEmulator(t, dir, clock)
	dev, prod = e.clientFor(devProject), e.clientFor(prodProject)
	if m := e.pullFrom(prod, sub); strings.Join(data(m), ",") != "waiting" {
		t.Fatalf("after a restart: %v", data(m))
	}
	e.ackAll(prod, sub)
	if _, err := dev.Publisher(topic).Publish(ctx, &pubsub.Message{Data: []byte("after")}).Get(ctx); err != nil {
		t.Fatal(err)
	}
	if m := e.pullFrom(prod, sub); strings.Join(data(m), ",") != "after" {
		t.Errorf("published after a restart: %v", data(m))
	}
	e.ackAll(prod, sub)
	pol, err := dev.TopicAdminClient.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: topic})
	if err != nil || len(pol.Bindings) != 1 || pol.Bindings[0].Members[0] != member {
		t.Errorf("the topic's policy after a restart: %v %v", pol, err)
	}

	// Deleting dev's topic detaches prod's subscription, as Pub/Sub does.
	if err := dev.TopicAdminClient.DeleteTopic(ctx, &pubsubpb.DeleteTopicRequest{Topic: topic}); err != nil {
		t.Fatal(err)
	}
	s, err := prod.SubscriptionAdminClient.GetSubscription(ctx, &pubsubpb.GetSubscriptionRequest{Subscription: sub})
	if err != nil || s.Topic != "_deleted-topic_" {
		t.Errorf("prod's subscription after dev deleted the topic: %v %v", s, err)
	}
}

// A push subscription in one project on a topic in another.
func TestCrossProjectPush(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	dev, prod := e.clientFor(devProject), e.clientFor(prodProject)
	got := make(chan string, 1)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- string(b)
	}))
	defer endpoint.Close()

	topic := "projects/" + devProject + "/topics/orders"
	if _, err := dev.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: topic}); err != nil {
		t.Fatal(err)
	}
	if _, err := prod.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{
		Name: "projects/" + prodProject + "/subscriptions/orders-push", Topic: topic,
		PushConfig: &pubsubpb.PushConfig{PushEndpoint: endpoint.URL},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := dev.Publisher(topic).Publish(ctx, &pubsub.Message{Data: []byte("pushed")}).Get(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case body := <-got:
		if !strings.Contains(body, `"subscription":"projects/`+prodProject+`/subscriptions/orders-push"`) || !strings.Contains(body, `"data":"cHVzaGVk"`) {
			t.Errorf("push body: %s", body)
		}
	case <-time.After(30 * time.Second): // backstop
		t.Fatal("nothing pushed")
	}
}

// pullFrom pulls once, without waiting, with a project's client.
func (e *emulator) pullFrom(c *pubsub.Client, sub string) []*pubsubpb.ReceivedMessage {
	e.t.Helper()
	res, err := c.SubscriptionAdminClient.Pull(context.Background(), &pubsubpb.PullRequest{Subscription: sub, MaxMessages: 10, ReturnImmediately: true})
	if err != nil {
		e.t.Fatalf("pull %s: %v", sub, err)
	}
	return res.ReceivedMessages
}

// ackAll acknowledges everything a subscription has waiting.
func (e *emulator) ackAll(c *pubsub.Client, sub string) {
	e.t.Helper()
	for m := e.pullFrom(c, sub); len(m) > 0; m = e.pullFrom(c, sub) {
		var ids []string
		for _, r := range m {
			ids = append(ids, r.AckId)
		}
		if err := c.SubscriptionAdminClient.Acknowledge(context.Background(), &pubsubpb.AcknowledgeRequest{Subscription: sub, AckIds: ids}); err != nil {
			e.t.Fatal(err)
		}
	}
}
