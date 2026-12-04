package pubsub

// These tests drive the emulator with the real Go client (gRPC, through
// PUBSUB_EMULATOR_HOST) and with plain REST, against one server, the way
// local-stack serves it.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

const project = "my-project"

func topicName(id string) string { return "projects/" + project + "/topics/" + id }
func subName(id string) string   { return "projects/" + project + "/subscriptions/" + id }

// stepClock only moves when a test advances it.
type stepClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

type emulator struct {
	t      *testing.T
	svc    *Service
	srv    *httptest.Server
	client *pubsub.Client
	clock  *stepClock
	dir    string
}

func startEmulator(t *testing.T, dir string, clock *stepClock) *emulator {
	t.Helper()
	svc, err := Open(dir, clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	svc.PullWait = 0 // a Pull with nothing to deliver returns at once
	h, err := svc.Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	t.Setenv("PUBSUB_EMULATOR_HOST", srv.Listener.Addr().String())
	client, err := pubsub.NewClient(context.Background(), project)
	if err != nil {
		t.Fatal(err)
	}
	e := &emulator{t: t, svc: svc, srv: srv, client: client, clock: clock, dir: dir}
	t.Cleanup(e.stop)
	return e
}

func (e *emulator) stop() {
	if e.client != nil {
		e.client.Close()
		e.srv.Close()
		e.svc.Close()
		e.client = nil
	}
}

func newEmulator(t *testing.T) *emulator {
	return startEmulator(t, t.TempDir(), &stepClock{t: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)})
}

// advance moves the clock and wakes anything waiting on a deadline.
func (e *emulator) advance(d time.Duration) {
	e.clock.mu.Lock()
	e.clock.t = e.clock.t.Add(d)
	e.clock.mu.Unlock()
	e.svc.Wake()
}

func (e *emulator) topic(id string) {
	e.t.Helper()
	if _, err := e.client.TopicAdminClient.CreateTopic(context.Background(), &pubsubpb.Topic{Name: topicName(id)}); err != nil {
		e.t.Fatalf("create topic %s: %v", id, err)
	}
}

func (e *emulator) sub(s *pubsubpb.Subscription) {
	e.t.Helper()
	if _, err := e.client.SubscriptionAdminClient.CreateSubscription(context.Background(), s); err != nil {
		e.t.Fatalf("create subscription %s: %v", s.Name, err)
	}
}

func (e *emulator) publish(topicID string, msgs ...*pubsub.Message) []string {
	e.t.Helper()
	p := e.client.Publisher(topicID)
	defer p.Stop()
	var ids []string
	for _, m := range msgs {
		id, err := p.Publish(context.Background(), m).Get(context.Background())
		if err != nil {
			e.t.Fatalf("publish: %v", err)
		}
		ids = append(ids, id)
	}
	return ids
}

// pull pulls once without waiting.
func (e *emulator) pull(subID string, max int32) []*pubsubpb.ReceivedMessage {
	e.t.Helper()
	res, err := e.client.SubscriptionAdminClient.Pull(context.Background(), &pubsubpb.PullRequest{
		Subscription: subName(subID), MaxMessages: max, ReturnImmediately: true,
	})
	if err != nil {
		e.t.Fatalf("pull %s: %v", subID, err)
	}
	return res.ReceivedMessages
}

func (e *emulator) ack(subID string, msgs ...*pubsubpb.ReceivedMessage) {
	e.t.Helper()
	var ids []string
	for _, m := range msgs {
		ids = append(ids, m.AckId)
	}
	if err := e.client.SubscriptionAdminClient.Acknowledge(context.Background(), &pubsubpb.AcknowledgeRequest{Subscription: subName(subID), AckIds: ids}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *emulator) nack(subID string, msgs ...*pubsubpb.ReceivedMessage) {
	e.t.Helper()
	var ids []string
	for _, m := range msgs {
		ids = append(ids, m.AckId)
	}
	if err := e.client.SubscriptionAdminClient.ModifyAckDeadline(context.Background(), &pubsubpb.ModifyAckDeadlineRequest{
		Subscription: subName(subID), AckIds: ids, AckDeadlineSeconds: 0,
	}); err != nil {
		e.t.Fatal(err)
	}
}

func data(msgs []*pubsubpb.ReceivedMessage) []string {
	var out []string
	for _, m := range msgs {
		out = append(out, string(m.Message.Data))
	}
	return out
}

func TestTopicAndSubscriptionAdmin(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	e.topic("orders")
	e.topic("refunds")

	if _, err := e.client.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: topicName("orders")}); status.Code(err) != codes.AlreadyExists {
		t.Errorf("duplicate topic: %v", err)
	}
	if _, err := e.client.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: topicName("x")}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("invalid topic name: %v", err)
	}

	var topics []string
	it := e.client.TopicAdminClient.ListTopics(ctx, &pubsubpb.ListTopicsRequest{Project: "projects/" + project, PageSize: 1})
	for {
		tp, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		topics = append(topics, tp.Name)
	}
	if strings.Join(topics, ",") != topicName("orders")+","+topicName("refunds") {
		t.Errorf("topics %v", topics)
	}

	updated, err := e.client.TopicAdminClient.UpdateTopic(ctx, &pubsubpb.UpdateTopicRequest{
		Topic:      &pubsubpb.Topic{Name: topicName("orders"), Labels: map[string]string{"team": "shop"}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}},
	})
	if err != nil || updated.Labels["team"] != "shop" {
		t.Errorf("update topic: %v %v", updated, err)
	}

	e.sub(&pubsubpb.Subscription{Name: subName("orders-worker"), Topic: topicName("orders")})
	got, err := e.client.SubscriptionAdminClient.GetSubscription(ctx, &pubsubpb.GetSubscriptionRequest{Subscription: subName("orders-worker")})
	if err != nil {
		t.Fatal(err)
	}
	if got.AckDeadlineSeconds != 10 || got.MessageRetentionDuration.AsDuration() != 7*24*time.Hour ||
		got.ExpirationPolicy.GetTtl().AsDuration() != 31*24*time.Hour || got.State != pubsubpb.Subscription_ACTIVE {
		t.Errorf("defaults: %v", got)
	}
	if _, err := e.client.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{Name: subName("orphan"), Topic: topicName("missing")}); status.Code(err) != codes.NotFound {
		t.Errorf("subscription on a missing topic: %v", err)
	}
	if _, err := e.client.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{Name: subName("fast"), Topic: topicName("orders"), AckDeadlineSeconds: 5}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("ack deadline below 10s: %v", err)
	}

	if err := e.client.TopicAdminClient.DeleteTopic(ctx, &pubsubpb.DeleteTopicRequest{Topic: topicName("orders")}); err != nil {
		t.Fatal(err)
	}
	got, _ = e.client.SubscriptionAdminClient.GetSubscription(ctx, &pubsubpb.GetSubscriptionRequest{Subscription: subName("orders-worker")})
	if got.Topic != "_deleted-topic_" {
		t.Errorf("subscription of a deleted topic: %q", got.Topic)
	}
}

// The client's Receive uses StreamingPull.
func TestPublishAndReceive(t *testing.T) {
	e := newEmulator(t)
	e.topic("events")
	e.sub(&pubsubpb.Subscription{Name: subName("events-sub"), Topic: topicName("events")})
	e.publish("events",
		&pubsub.Message{Data: []byte("one"), Attributes: map[string]string{"n": "1"}},
		&pubsub.Message{Data: []byte("two")},
		&pubsub.Message{Data: []byte("three")})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // backstop
	defer cancel()
	var mu sync.Mutex
	got := map[string]map[string]string{}
	err := e.client.Subscriber("events-sub").Receive(ctx, func(_ context.Context, m *pubsub.Message) {
		mu.Lock()
		defer mu.Unlock()
		got[string(m.Data)] = m.Attributes
		m.Ack()
		if len(got) == 3 {
			cancel()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got["one"]["n"] != "1" {
		t.Fatalf("received %v", got)
	}
	// Acked messages are gone. (The client sends acks asynchronously; Receive
	// returning means they've been flushed.)
	if left := e.pull("events-sub", 10); len(left) != 0 {
		t.Errorf("acked messages delivered again: %v", data(left))
	}
}

func TestNackAndExpiredDeadlineRedeliver(t *testing.T) {
	e := newEmulator(t)
	e.topic("jobs")
	e.sub(&pubsubpb.Subscription{Name: subName("jobs-sub"), Topic: topicName("jobs"), AckDeadlineSeconds: 30})
	e.publish("jobs", &pubsub.Message{Data: []byte("a")}, &pubsub.Message{Data: []byte("b")})

	first := e.pull("jobs-sub", 10)
	if len(first) != 2 {
		t.Fatalf("first pull %v", data(first))
	}
	if again := e.pull("jobs-sub", 10); len(again) != 0 {
		t.Fatalf("leased messages delivered twice: %v", data(again))
	}

	e.nack("jobs-sub", first[0])
	if got := e.pull("jobs-sub", 10); len(got) != 1 || string(got[0].Message.Data) != "a" {
		t.Fatalf("after nack: %v", data(got))
	}

	// b's lease expires after 30s.
	e.advance(29 * time.Second)
	if got := e.pull("jobs-sub", 10); len(got) != 0 {
		t.Fatalf("before deadline: %v", data(got))
	}
	e.advance(2 * time.Second)
	redelivered := e.pull("jobs-sub", 10)
	if len(redelivered) != 2 {
		t.Fatalf("after deadline: %v", data(redelivered))
	}
	// An ack ID from the expired lease no longer acknowledges the message.
	e.ack("jobs-sub", first[1])
	e.advance(31 * time.Second)
	if got := e.pull("jobs-sub", 10); len(got) != 2 {
		t.Errorf("stale ack removed a message: %v", data(got))
	}
}

func TestRetryPolicyBackoff(t *testing.T) {
	e := newEmulator(t)
	e.topic("retry")
	e.sub(&pubsubpb.Subscription{Name: subName("retry-sub"), Topic: topicName("retry"),
		RetryPolicy: &pubsubpb.RetryPolicy{MinimumBackoff: durationpb.New(10 * time.Second), MaximumBackoff: durationpb.New(60 * time.Second)}})
	e.publish("retry", &pubsub.Message{Data: []byte("x")})

	e.nack("retry-sub", e.pull("retry-sub", 1)...) // attempt 1 → 10s
	e.advance(9 * time.Second)
	if got := e.pull("retry-sub", 1); len(got) != 0 {
		t.Fatalf("redelivered during backoff")
	}
	e.advance(1 * time.Second)
	m := e.pull("retry-sub", 1)
	if len(m) != 1 {
		t.Fatalf("not redelivered after backoff")
	}
	e.nack("retry-sub", m...) // attempt 2 → 20s
	e.advance(19 * time.Second)
	if got := e.pull("retry-sub", 1); len(got) != 0 {
		t.Fatalf("second backoff too short")
	}
	e.advance(1 * time.Second)
	if got := e.pull("retry-sub", 1); len(got) != 1 {
		t.Fatalf("not redelivered after second backoff")
	}
}

func TestDeadLetter(t *testing.T) {
	e := newEmulator(t)
	e.topic("work")
	e.topic("work-dead")
	e.sub(&pubsubpb.Subscription{Name: subName("dead-sub"), Topic: topicName("work-dead")})
	e.sub(&pubsubpb.Subscription{Name: subName("work-sub"), Topic: topicName("work"),
		DeadLetterPolicy: &pubsubpb.DeadLetterPolicy{DeadLetterTopic: topicName("work-dead"), MaxDeliveryAttempts: 5}})
	e.publish("work", &pubsub.Message{Data: []byte("poison"), Attributes: map[string]string{"k": "v"}})

	for attempt := int32(1); attempt <= 5; attempt++ {
		m := e.pull("work-sub", 1)
		if len(m) != 1 || m[0].DeliveryAttempt != attempt {
			t.Fatalf("attempt %d: %v", attempt, m)
		}
		e.nack("work-sub", m...)
	}
	if m := e.pull("work-sub", 1); len(m) != 0 {
		t.Fatalf("delivered after max attempts: %v", data(m))
	}
	dead := e.pull("dead-sub", 1)
	if len(dead) != 1 || string(dead[0].Message.Data) != "poison" || dead[0].Message.Attributes["k"] != "v" {
		t.Fatalf("dead-letter topic got %v", dead)
	}
}

func TestFilterAndOrdering(t *testing.T) {
	e := newEmulator(t)
	e.topic("mixed")
	e.sub(&pubsubpb.Subscription{Name: subName("eu-only"), Topic: topicName("mixed"), Filter: `attributes.region = "eu"`})
	e.sub(&pubsubpb.Subscription{Name: subName("ordered"), Topic: topicName("mixed"), EnableMessageOrdering: true})
	if _, err := e.client.SubscriptionAdminClient.CreateSubscription(context.Background(),
		&pubsubpb.Subscription{Name: subName("bad-filter"), Topic: topicName("mixed"), Filter: `region = eu`}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("bad filter: %v", err)
	}

	p := e.client.Publisher("mixed")
	p.EnableMessageOrdering = true
	for _, m := range []*pubsub.Message{
		{Data: []byte("k1"), OrderingKey: "k", Attributes: map[string]string{"region": "eu"}},
		{Data: []byte("k2"), OrderingKey: "k", Attributes: map[string]string{"region": "us"}},
		{Data: []byte("other"), Attributes: map[string]string{"region": "eu"}},
	} {
		if _, err := p.Publish(context.Background(), m).Get(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	p.Stop()

	if got := data(e.pull("eu-only", 10)); strings.Join(got, ",") != "k1,other" {
		t.Errorf("filtered: %v", got)
	}

	first := e.pull("ordered", 10)
	if strings.Join(data(first), ",") != "k1,other" {
		t.Fatalf("ordered first pull: %v", data(first))
	}
	if got := e.pull("ordered", 10); len(got) != 0 {
		t.Fatalf("k2 delivered before k1 was acked: %v", data(got))
	}
	e.ack("ordered", first[0])
	if got := data(e.pull("ordered", 10)); strings.Join(got, ",") != "k2" {
		t.Errorf("after acking k1: %v", got)
	}
}

func TestRetention(t *testing.T) {
	e := newEmulator(t)
	e.topic("short")
	e.sub(&pubsubpb.Subscription{Name: subName("short-sub"), Topic: topicName("short"), MessageRetentionDuration: durationpb.New(time.Hour)})
	e.publish("short", &pubsub.Message{Data: []byte("old")})
	e.advance(time.Hour + time.Second)
	if got := e.pull("short-sub", 1); len(got) != 0 {
		t.Errorf("message past retention delivered: %v", data(got))
	}
}

func TestPush(t *testing.T) {
	e := newEmulator(t)
	type delivery struct {
		status int
		body   pushBody
	}
	deliveries := make(chan delivery, 10)
	var calls int
	var mu sync.Mutex
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		code := http.StatusOK
		if calls == 1 {
			code = http.StatusInternalServerError // the first attempt fails
		}
		mu.Unlock()
		var b pushBody
		json.NewDecoder(r.Body).Decode(&b)
		w.WriteHeader(code)
		deliveries <- delivery{code, b}
	}))
	defer endpoint.Close()

	recorded := make(chan bool, 10)
	e.svc.mu.Lock()
	e.svc.afterPush = func(acked bool) { recorded <- acked }
	e.svc.mu.Unlock()

	e.topic("hooks")
	e.sub(&pubsubpb.Subscription{Name: subName("hooks-push"), Topic: topicName("hooks"), PushConfig: &pubsubpb.PushConfig{PushEndpoint: endpoint.URL}})
	ids := e.publish("hooks", &pubsub.Message{Data: []byte("ping"), Attributes: map[string]string{"a": "b"}})

	wait := func() delivery {
		t.Helper()
		select {
		case d := <-deliveries:
			return d
		case <-time.After(30 * time.Second): // backstop
			t.Fatal("no push delivery")
			return delivery{}
		}
	}
	waitRecorded := func(want bool) {
		t.Helper()
		select {
		case got := <-recorded:
			if got != want {
				t.Fatalf("push recorded as acked=%v, want %v", got, want)
			}
		case <-time.After(30 * time.Second): // backstop
			t.Fatal("push result never recorded")
		}
	}
	d := wait()
	if d.status != 500 {
		t.Fatalf("first delivery: %+v", d)
	}
	// Push retries back off (10s first) from when the nack is recorded; the
	// clock is stepped, so wait for the nack, check the backoff holds, then move it.
	waitRecorded(false)
	e.advance(9 * time.Second)
	if got := e.pull("hooks-push", 1); len(got) != 0 {
		t.Fatalf("redelivered during push backoff")
	}
	e.advance(1 * time.Second)
	d = wait()
	if d.status != 200 || d.body.Subscription != subName("hooks-push") || d.body.Message.MessageID != ids[0] ||
		d.body.Message.MessageID2 != ids[0] || d.body.Message.Attributes["a"] != "b" {
		t.Fatalf("second delivery: %+v", d)
	}
	if raw, _ := base64.StdEncoding.DecodeString(d.body.Message.Data); string(raw) != "ping" {
		t.Errorf("data %q", d.body.Message.Data)
	}
	waitRecorded(true)
	if got := e.pull("hooks-push", 1); len(got) != 0 {
		t.Errorf("acked push message still waiting: %v", data(got))
	}
}

func TestStateSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	clock := &stepClock{t: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	e := startEmulator(t, dir, clock)
	e.topic("durable")
	e.sub(&pubsubpb.Subscription{Name: subName("durable-sub"), Topic: topicName("durable"), Filter: `attributes:keep`})
	first := e.publish("durable", &pubsub.Message{Data: []byte("kept"), Attributes: map[string]string{"keep": "1"}})
	e.stop()

	e = startEmulator(t, dir, clock)
	if got := data(e.pull("durable-sub", 10)); strings.Join(got, ",") != "kept" {
		t.Fatalf("after restart: %v", got)
	}
	second := e.publish("durable", &pubsub.Message{Data: []byte("x"), Attributes: map[string]string{"keep": "1"}}, &pubsub.Message{Data: []byte("dropped")})
	if second[0] <= first[0] && len(second[0]) <= len(first[0]) {
		t.Errorf("message IDs reused after restart: %v then %v", first, second)
	}
	if got := data(e.pull("durable-sub", 10)); strings.Join(got, ",") != "x" {
		t.Errorf("filter lost across restart: %v", got)
	}
}

// Terraform and other REST clients use the same service under /v1/.
func TestREST(t *testing.T) {
	e := newEmulator(t)
	do := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		var out map[string]any
		json.Unmarshal(b, &out)
		return res.StatusCode, out
	}

	if code, out := do("PUT", "/v1/projects/my-project/topics/rest-topic", `{"labels":{"via":"rest"}}`); code != 200 || out["name"] != topicName("rest-topic") {
		t.Fatalf("create topic: %d %v", code, out)
	}
	if code, out := do("PUT", "/v1/projects/my-project/subscriptions/rest-sub", `{"topic":"projects/my-project/topics/rest-topic","ackDeadlineSeconds":20}`); code != 200 || out["ackDeadlineSeconds"] != float64(20) || out["messageRetentionDuration"] != "604800s" {
		t.Fatalf("create subscription: %d %v", code, out)
	}
	if code, out := do("POST", "/v1/projects/my-project/topics/rest-topic:publish", `{"messages":[{"data":"aGVsbG8="}]}`); code != 200 || len(out["messageIds"].([]any)) != 1 {
		t.Fatalf("publish: %d %v", code, out)
	}
	code, out := do("POST", "/v1/projects/my-project/subscriptions/rest-sub:pull", `{"maxMessages":5}`)
	msgs, _ := out["receivedMessages"].([]any)
	if code != 200 || len(msgs) != 1 {
		t.Fatalf("pull: %d %v", code, out)
	}
	m := msgs[0].(map[string]any)
	if m["message"].(map[string]any)["data"] != "aGVsbG8=" {
		t.Errorf("message %v", m)
	}
	if code, _ := do("POST", "/v1/projects/my-project/subscriptions/rest-sub:acknowledge", `{"ackIds":["`+m["ackId"].(string)+`"]}`); code != 200 {
		t.Errorf("ack: %d", code)
	}
	if code, out := do("PATCH", "/v1/projects/my-project/subscriptions/rest-sub", `{"subscription":{"ackDeadlineSeconds":60},"updateMask":"ackDeadlineSeconds"}`); code != 200 || out["ackDeadlineSeconds"] != float64(60) {
		t.Errorf("update: %d %v", code, out)
	}
	if code, out := do("GET", "/v1/projects/my-project/topics/missing", ""); code != 404 || out["error"].(map[string]any)["status"] != "NOT_FOUND" {
		t.Errorf("missing topic: %d %v", code, out)
	}
	if code, _ := do("POST", "/v1/projects/my-project/subscriptions/rest-sub:seek", `{}`); code != 400 {
		t.Errorf("seek without a target should be a bad request: %d", code)
	}
	if code, out := do("PUT", "/v1/projects/my-project/snapshots/rest-snap", `{"subscription":"`+subName("rest-sub")+`"}`); code != 200 || out["topic"] != topicName("rest-topic") {
		t.Errorf("create snapshot: %d %v", code, out)
	}
	if code, _ := do("POST", "/v1/projects/my-project/subscriptions/rest-sub:seek", `{"snapshot":"projects/my-project/snapshots/rest-snap"}`); code != 200 {
		t.Errorf("seek to snapshot: %d", code)
	}
	if code, out := do("POST", "/v1/projects/my-project/schemas?schemaId=rest-schema", `{"type":"AVRO","definition":"\"string\""}`); code != 200 || out["revisionId"] == "" {
		t.Errorf("create schema: %d %v", code, out)
	}
}

// Shutdown ends long-lived requests instead of waiting for them.
func TestEndRequests(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	e.topic("idle")
	e.sub(&pubsubpb.Subscription{Name: subName("idle-sub"), Topic: topicName("idle")})
	e.svc.PullWait = time.Hour

	stream, err := e.client.SubscriptionAdminClient.StreamingPull(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&pubsubpb.StreamingPullRequest{Subscription: subName("idle-sub"), StreamAckDeadlineSeconds: 10}); err != nil {
		t.Fatal(err)
	}
	pulled := make(chan error, 1)
	go func() {
		res, err := e.client.SubscriptionAdminClient.Pull(ctx, &pubsubpb.PullRequest{Subscription: subName("idle-sub"), MaxMessages: 1})
		if err == nil && len(res.ReceivedMessages) != 0 {
			err = status.Error(codes.Internal, "unexpected messages")
		}
		pulled <- err
	}()

	streamEnded := make(chan error, 1)
	go func() {
		_, err := stream.Recv()
		streamEnded <- err
	}()

	e.svc.EndRequests()
	backstop := time.After(30 * time.Second)
	select {
	case err := <-streamEnded:
		if status.Code(err) != codes.Unavailable {
			t.Errorf("stream ended with %v, want UNAVAILABLE", err)
		}
	case <-backstop:
		t.Fatal("the stream is still open after EndRequests")
	}
	select {
	case err := <-pulled:
		if err != nil {
			t.Errorf("waiting pull: %v", err)
		}
	case <-backstop:
		t.Fatal("the pull is still waiting after EndRequests")
	}
}

func TestIAMPolicy(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	e.topic("secured")
	admin := e.client.TopicAdminClient

	p, err := admin.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: topicName("secured")})
	if err != nil || len(p.Bindings) != 0 {
		t.Fatalf("new topic policy: %v %v", p, err)
	}
	p.Bindings = []*iampb.Binding{{Role: "roles/pubsub.publisher", Members: []string{"serviceAccount:app@my-project.iam.gserviceaccount.com"}}}
	if _, err := admin.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: topicName("secured"), Policy: p}); err != nil {
		t.Fatal(err)
	}
	got, _ := admin.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: topicName("secured")})
	if len(got.Bindings) != 1 || got.Bindings[0].Role != "roles/pubsub.publisher" {
		t.Errorf("after set: %v", got)
	}
	if _, err := admin.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: topicName("missing")}); status.Code(err) != codes.NotFound {
		t.Errorf("missing topic: %v", err)
	}

	// Terraform's REST path, on the same policy.
	res, err := http.Post(e.srv.URL+"/v1/projects/my-project/topics/secured:getIamPolicy", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	var rp struct {
		Etag     string
		Bindings []struct{ Role string }
	}
	json.NewDecoder(res.Body).Decode(&rp)
	res.Body.Close()
	if res.StatusCode != 200 || len(rp.Bindings) != 1 || rp.Etag == "" {
		t.Errorf("REST getIamPolicy: %d %+v", res.StatusCode, rp)
	}
	// Terraform reads it with GET and the policy version as a query parameter.
	res, err = http.Get(e.srv.URL + "/v1/projects/my-project/topics/secured:getIamPolicy?options.requestedPolicyVersion=3&alt=json")
	if err != nil {
		t.Fatal(err)
	}
	rp.Bindings = nil
	json.NewDecoder(res.Body).Decode(&rp)
	res.Body.Close()
	if res.StatusCode != 200 || len(rp.Bindings) != 1 {
		t.Errorf("REST GET getIamPolicy: %d %+v", res.StatusCode, rp)
	}

	// A recreated topic starts with no policy.
	admin.DeleteTopic(ctx, &pubsubpb.DeleteTopicRequest{Topic: topicName("secured")})
	e.topic("secured")
	if got, _ := admin.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: topicName("secured")}); len(got.Bindings) != 0 {
		t.Errorf("recreated topic kept its policy: %v", got)
	}
}

// A message can carry attributes and no data (Cloud Storage notifications
// with payload format NONE do).
func TestAttributesOnlyMessage(t *testing.T) {
	e := newEmulator(t)
	e.topic("events")
	e.sub(&pubsubpb.Subscription{Name: subName("events-sub"), Topic: topicName("events")})
	e.publish("events", &pubsub.Message{Attributes: map[string]string{"eventType": "OBJECT_FINALIZE"}})
	got := e.pull("events-sub", 10)
	if len(got) != 1 || len(got[0].Message.Data) != 0 || got[0].Message.Attributes["eventType"] != "OBJECT_FINALIZE" {
		t.Fatalf("pulled %v", got)
	}
}
