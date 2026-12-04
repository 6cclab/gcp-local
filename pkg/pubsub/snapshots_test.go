package pubsub

// Snapshots, seek, and the retention they depend on, through the Go client's
// admin clients. Time is the stepped clock, so publish times are exact.

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func snapName(id string) string { return "projects/" + project + "/snapshots/" + id }

func (e *emulator) snapshot(id, subID string) *pubsubpb.Snapshot {
	e.t.Helper()
	snap, err := e.client.SubscriptionAdminClient.CreateSnapshot(context.Background(), &pubsubpb.CreateSnapshotRequest{
		Name: snapName(id), Subscription: subName(subID)})
	if err != nil {
		e.t.Fatalf("create snapshot %s: %v", id, err)
	}
	return snap
}

func (e *emulator) seekSnapshot(subID, snapID string) error {
	_, err := e.client.SubscriptionAdminClient.Seek(context.Background(), &pubsubpb.SeekRequest{
		Subscription: subName(subID), Target: &pubsubpb.SeekRequest_Snapshot{Snapshot: snapName(snapID)}})
	return err
}

func (e *emulator) seekTime(subID string, t time.Time) error {
	_, err := e.client.SubscriptionAdminClient.Seek(context.Background(), &pubsubpb.SeekRequest{
		Subscription: subName(subID), Target: &pubsubpb.SeekRequest_Time{Time: timestamppb.New(t)}})
	return err
}

// drain pulls and acks everything deliverable, returning the data in order.
func (e *emulator) drain(subID string) []string {
	e.t.Helper()
	msgs := e.pull(subID, 100)
	if len(msgs) > 0 {
		e.ack(subID, msgs...)
	}
	return data(msgs)
}

func joined(s []string) string { return strings.Join(s, ",") }

func pub(e *emulator, topic string, vals ...string) {
	e.t.Helper()
	for _, v := range vals {
		e.publish(topic, &pubsub.Message{Data: []byte(v)})
	}
}

// A snapshot keeps what was unacked when it was taken, plus everything
// published after it, even once those are acked.
func TestSeekToSnapshot(t *testing.T) {
	e := newEmulator(t)
	e.topic("jobs")
	e.sub(&pubsubpb.Subscription{Name: subName("jobs-sub"), Topic: topicName("jobs")})
	pub(e, "jobs", "a", "b", "c")
	first := e.pull("jobs-sub", 1)
	e.ack("jobs-sub", first...) // a is acked

	snap := e.snapshot("before-d", "jobs-sub")
	if snap.Topic != topicName("jobs") || snap.Name != snapName("before-d") {
		t.Fatalf("snapshot %v", snap)
	}
	pub(e, "jobs", "d")
	if got := joined(e.drain("jobs-sub")); got != "b,c,d" {
		t.Fatalf("drain: %s", got)
	}
	if got := e.drain("jobs-sub"); len(got) != 0 {
		t.Fatalf("drained twice: %v", got)
	}

	if err := e.seekSnapshot("jobs-sub", "before-d"); err != nil {
		t.Fatal(err)
	}
	if got := joined(e.drain("jobs-sub")); got != "b,c,d" {
		t.Errorf("after seek: %s, want b,c,d (a was acked before the snapshot)", got)
	}
	// The snapshot is reusable.
	if err := e.seekSnapshot("jobs-sub", "before-d"); err != nil {
		t.Fatal(err)
	}
	if got := joined(e.drain("jobs-sub")); got != "b,c,d" {
		t.Errorf("second seek: %s", got)
	}
}

// Seeking drops leases: a message out for delivery comes back at once.
func TestSeekReleasesLeases(t *testing.T) {
	e := newEmulator(t)
	e.topic("jobs")
	e.sub(&pubsubpb.Subscription{Name: subName("jobs-sub"), Topic: topicName("jobs"), AckDeadlineSeconds: 600})
	pub(e, "jobs", "a")
	e.snapshot("snap", "jobs-sub")
	leased := e.pull("jobs-sub", 1)
	if len(leased) != 1 {
		t.Fatal("no message")
	}
	if err := e.seekSnapshot("jobs-sub", "snap"); err != nil {
		t.Fatal(err)
	}
	if got := e.pull("jobs-sub", 1); len(got) != 1 || got[0].AckId == leased[0].AckId {
		t.Errorf("after seek: %v", got)
	}
}

func TestSeekToSnapshotOfAnotherSubscription(t *testing.T) {
	e := newEmulator(t)
	e.topic("jobs")
	e.sub(&pubsubpb.Subscription{Name: subName("sub-one"), Topic: topicName("jobs")})
	e.sub(&pubsubpb.Subscription{Name: subName("sub-two"), Topic: topicName("jobs")})
	pub(e, "jobs", "a", "b")
	e.ack("sub-one", e.pull("sub-one", 1)...)
	e.snapshot("snap", "sub-one") // only b unacked
	e.drain("sub-two")
	if err := e.seekSnapshot("sub-two", "snap"); err != nil {
		t.Fatal(err)
	}
	if got := joined(e.drain("sub-two")); got != "b" {
		t.Errorf("sub-two after seek: %s, want b", got)
	}

	e.topic("other")
	e.sub(&pubsubpb.Subscription{Name: subName("other-sub"), Topic: topicName("other")})
	if err := e.seekSnapshot("other-sub", "snap"); status.Code(err) != codes.InvalidArgument {
		t.Errorf("snapshot of another topic: %v", err)
	}
}

// Seek to a time: messages published at or after it are unacked, earlier ones
// acked. Acked messages come back only when the subscription retained them.
func TestSeekToTimeWithRetainedAcks(t *testing.T) {
	e := newEmulator(t)
	e.topic("jobs")
	e.sub(&pubsubpb.Subscription{Name: subName("keeper"), Topic: topicName("jobs"), RetainAckedMessages: true})
	e.sub(&pubsubpb.Subscription{Name: subName("loser"), Topic: topicName("jobs")})
	t0 := e.clock.Now()
	pub(e, "jobs", "a")
	e.advance(time.Minute)
	pub(e, "jobs", "b")
	e.advance(time.Minute)
	pub(e, "jobs", "c")
	for _, s := range []string{"keeper", "loser"} {
		if got := joined(e.drain(s)); got != "a,b,c" {
			t.Fatalf("%s drain: %s", s, got)
		}
	}

	if err := e.seekTime("keeper", t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := joined(e.drain("keeper")); got != "b,c" {
		t.Errorf("keeper seek to b: %s", got)
	}
	if err := e.seekTime("keeper", t0); err != nil {
		t.Fatal(err)
	}
	if got := joined(e.drain("keeper")); got != "a,b,c" {
		t.Errorf("keeper seek to the start: %s", got)
	}
	// Past everything: all acked.
	if err := e.seekTime("keeper", e.clock.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := e.drain("keeper"); len(got) != 0 {
		t.Errorf("keeper seek to the future: %v", got)
	}
	// Retained acks age out with the subscription's retention (7 days).
	e.advance(8 * 24 * time.Hour)
	if err := e.seekTime("keeper", t0); err != nil {
		t.Fatal(err)
	}
	if got := e.drain("keeper"); len(got) != 0 {
		t.Errorf("keeper after retention: %v", got)
	}

	// Without retain_acked_messages there's nothing acked to bring back.
	if err := e.seekTime("loser", t0); err != nil {
		t.Fatal(err)
	}
	if got := e.drain("loser"); len(got) != 0 {
		t.Errorf("loser seek: %v", got)
	}
}

// Seeking forward acks what's pending before the time.
func TestSeekForwardAcksPending(t *testing.T) {
	e := newEmulator(t)
	e.topic("jobs")
	e.sub(&pubsubpb.Subscription{Name: subName("jobs-sub"), Topic: topicName("jobs")})
	pub(e, "jobs", "a")
	e.advance(time.Minute)
	cut := e.clock.Now()
	pub(e, "jobs", "b")
	if err := e.seekTime("jobs-sub", cut); err != nil {
		t.Fatal(err)
	}
	if got := joined(e.drain("jobs-sub")); got != "b" {
		t.Errorf("after seeking forward: %s", got)
	}
}

// A topic's retention lets a subscription seek back to messages published
// before it existed.
func TestSeekUsesTopicRetention(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	if _, err := e.client.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: topicName("kept"), MessageRetentionDuration: durationpb.New(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	e.topic("plain")
	t0 := e.clock.Now()
	pub(e, "kept", "old")
	pub(e, "plain", "old")
	e.advance(time.Minute)
	e.sub(&pubsubpb.Subscription{Name: subName("kept-sub"), Topic: topicName("kept")})
	e.sub(&pubsubpb.Subscription{Name: subName("plain-sub"), Topic: topicName("plain")})
	pub(e, "kept", "new")

	if got := joined(e.drain("kept-sub")); got != "new" {
		t.Fatalf("a new subscription only gets later messages: %s", got)
	}
	if err := e.seekTime("kept-sub", t0); err != nil {
		t.Fatal(err)
	}
	if got := joined(e.drain("kept-sub")); got != "old,new" {
		t.Errorf("seek into topic retention: %s", got)
	}
	if err := e.seekTime("plain-sub", t0); err != nil {
		t.Fatal(err)
	}
	if got := e.drain("plain-sub"); len(got) != 0 {
		t.Errorf("a topic without retention has no past: %v", got)
	}

	// The log only reaches back the retention.
	e.advance(2 * time.Hour)
	pub(e, "kept", "later")
	if err := e.seekTime("kept-sub", t0); err != nil {
		t.Fatal(err)
	}
	if got := joined(e.drain("kept-sub")); got != "later" {
		t.Errorf("seek past retention: %s", got)
	}
}

// A subscription's filter applies to the messages a seek brings back.
func TestSeekAppliesFilter(t *testing.T) {
	e := newEmulator(t)
	ctx := context.Background()
	if _, err := e.client.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: topicName("kept"), MessageRetentionDuration: durationpb.New(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	t0 := e.clock.Now()
	e.publish("kept", &pubsub.Message{Data: []byte("red"), Attributes: map[string]string{"color": "red"}}, &pubsub.Message{Data: []byte("blue"), Attributes: map[string]string{"color": "blue"}})
	e.sub(&pubsubpb.Subscription{Name: subName("reds"), Topic: topicName("kept"), Filter: `attributes.color = "red"`})
	if err := e.seekTime("reds", t0); err != nil {
		t.Fatal(err)
	}
	if got := joined(e.drain("reds")); got != "red" {
		t.Errorf("filtered seek: %s", got)
	}
}

func TestSnapshotExpiry(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	e.topic("jobs")
	e.sub(&pubsubpb.Subscription{Name: subName("jobs-sub"), Topic: topicName("jobs")})
	t0 := e.clock.Now()

	empty := e.snapshot("empty", "jobs-sub")
	if got := empty.ExpireTime.AsTime(); !got.Equal(t0.Add(7 * 24 * time.Hour)) {
		t.Errorf("no backlog: expires %v, want %v", got, t0.Add(7*24*time.Hour))
	}

	// 7 days less the age of the oldest unacked message.
	pub(e, "jobs", "old")
	e.advance(2 * 24 * time.Hour)
	aged := e.snapshot("aged", "jobs-sub")
	if got, want := aged.ExpireTime.AsTime(), t0.Add(7*24*time.Hour); !got.Equal(want) {
		t.Errorf("aged backlog: expires %v, want %v", got, want)
	}

	// Gone once the clock passes the expire time.
	e.advance(5*24*time.Hour - time.Second)
	if _, err := e.client.SubscriptionAdminClient.GetSnapshot(ctx, &pubsubpb.GetSnapshotRequest{Snapshot: snapName("aged")}); err != nil {
		t.Errorf("just before expiry: %v", err)
	}
	e.advance(2 * time.Second)
	if _, err := e.client.SubscriptionAdminClient.GetSnapshot(ctx, &pubsubpb.GetSnapshotRequest{Snapshot: snapName("aged")}); status.Code(err) != codes.NotFound {
		t.Errorf("after expiry: %v", err)
	}
	if err := e.seekSnapshot("jobs-sub", "aged"); status.Code(err) != codes.NotFound {
		t.Errorf("seek to an expired snapshot: %v", err)
	}
	var names []string
	it := e.client.SubscriptionAdminClient.ListSnapshots(ctx, &pubsubpb.ListSnapshotsRequest{Project: "projects/" + project})
	for s, err := it.Next(); err == nil; s, err = it.Next() {
		names = append(names, s.Name)
	}
	if len(names) != 0 {
		t.Errorf("list after expiry: %v", names)
	}

	// A backlog older than 7 days can't be snapshotted.
	e.sub(&pubsubpb.Subscription{Name: subName("slow-sub"), Topic: topicName("jobs"), MessageRetentionDuration: durationpb.New(30 * 24 * time.Hour)})
	pub(e, "jobs", "stale")
	e.advance(8 * 24 * time.Hour)
	_, err := e.client.SubscriptionAdminClient.CreateSnapshot(ctx, &pubsubpb.CreateSnapshotRequest{Name: snapName("too-old"), Subscription: subName("slow-sub")})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("snapshot of a backlog older than 7 days: %v", err)
	}
}

func TestSnapshotAdmin(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	e.topic("jobs")
	e.topic("other")
	e.sub(&pubsubpb.Subscription{Name: subName("jobs-sub"), Topic: topicName("jobs")})
	c := e.client.SubscriptionAdminClient

	snap, err := c.CreateSnapshot(ctx, &pubsubpb.CreateSnapshotRequest{Name: snapName("one"), Subscription: subName("jobs-sub"), Labels: map[string]string{"env": "dev"}})
	if err != nil || snap.Labels["env"] != "dev" {
		t.Fatalf("create: %v %v", snap, err)
	}
	if _, err := c.CreateSnapshot(ctx, &pubsubpb.CreateSnapshotRequest{Name: snapName("one"), Subscription: subName("jobs-sub")}); status.Code(err) != codes.AlreadyExists {
		t.Errorf("duplicate: %v", err)
	}
	if _, err := c.CreateSnapshot(ctx, &pubsubpb.CreateSnapshotRequest{Name: snapName("two"), Subscription: subName("missing")}); status.Code(err) != codes.NotFound {
		t.Errorf("missing subscription: %v", err)
	}
	if _, err := c.CreateSnapshot(ctx, &pubsubpb.CreateSnapshotRequest{Name: "projects/" + project + "/snapshots/x", Subscription: subName("jobs-sub")}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("bad name: %v", err)
	}

	// Update labels and expire time; the expire time stays within 7 days.
	soon := e.clock.Now().Add(time.Hour)
	upd, err := c.UpdateSnapshot(ctx, &pubsubpb.UpdateSnapshotRequest{
		Snapshot:   &pubsubpb.Snapshot{Name: snapName("one"), Labels: map[string]string{"env": "prod"}, ExpireTime: timestamppb.New(soon)},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels", "expire_time"}}})
	if err != nil || upd.Labels["env"] != "prod" || !upd.ExpireTime.AsTime().Equal(soon) {
		t.Fatalf("update: %v %v", upd, err)
	}
	for name, when := range map[string]time.Time{"past": e.clock.Now().Add(-time.Second), "too far": e.clock.Now().Add(8 * 24 * time.Hour)} {
		_, err := c.UpdateSnapshot(ctx, &pubsubpb.UpdateSnapshotRequest{
			Snapshot:   &pubsubpb.Snapshot{Name: snapName("one"), ExpireTime: timestamppb.New(when)},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"expire_time"}}})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("expire time %s: %v", name, err)
		}
	}
	e.advance(2 * time.Hour) // the shortened expiry passes
	if _, err := c.GetSnapshot(ctx, &pubsubpb.GetSnapshotRequest{Snapshot: snapName("one")}); status.Code(err) != codes.NotFound {
		t.Errorf("after the updated expiry: %v", err)
	}

	e.snapshot("two", "jobs-sub")
	e.sub(&pubsubpb.Subscription{Name: subName("other-sub"), Topic: topicName("other")})
	e.snapshot("three", "other-sub")
	var topicSnaps []string
	tit := e.client.TopicAdminClient.ListTopicSnapshots(ctx, &pubsubpb.ListTopicSnapshotsRequest{Topic: topicName("jobs")})
	for n, err := tit.Next(); err == nil; n, err = tit.Next() {
		topicSnaps = append(topicSnaps, n)
	}
	if len(topicSnaps) != 1 || topicSnaps[0] != snapName("two") {
		t.Errorf("topic snapshots: %v", topicSnaps)
	}

	if err := c.DeleteSnapshot(ctx, &pubsubpb.DeleteSnapshotRequest{Snapshot: snapName("two")}); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteSnapshot(ctx, &pubsubpb.DeleteSnapshotRequest{Snapshot: snapName("two")}); status.Code(err) != codes.NotFound {
		t.Errorf("second delete: %v", err)
	}
	if err := e.seekSnapshot("jobs-sub", "two"); status.Code(err) != codes.NotFound {
		t.Errorf("seek to a deleted snapshot: %v", err)
	}
	if _, err := c.Seek(ctx, &pubsubpb.SeekRequest{Subscription: subName("jobs-sub")}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("seek with no target: %v", err)
	}

	// Deleting the topic leaves its snapshots, pointing at "_deleted-topic_".
	if err := e.client.TopicAdminClient.DeleteTopic(ctx, &pubsubpb.DeleteTopicRequest{Topic: topicName("other")}); err != nil {
		t.Fatal(err)
	}
	got, err := c.GetSnapshot(ctx, &pubsubpb.GetSnapshotRequest{Snapshot: snapName("three")})
	if err != nil || got.Topic != "_deleted-topic_" {
		t.Errorf("snapshot of a deleted topic: %v %v", got, err)
	}
}

// The message log only exists while a snapshot or topic retention needs it.
func TestMessageLogIsKeptOnlyWhileNeeded(t *testing.T) {
	e := newEmulator(t)
	e.topic("jobs")
	e.sub(&pubsubpb.Subscription{Name: subName("jobs-sub"), Topic: topicName("jobs")})
	logged := func() int {
		e.svc.mu.Lock()
		defer e.svc.mu.Unlock()
		db, err := e.svc.db(project)
		if err != nil {
			t.Fatal(err)
		}
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pubsub_log`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	pub(e, "jobs", "a")
	if n := logged(); n != 0 {
		t.Errorf("logged %d messages with no snapshot or retention", n)
	}
	e.snapshot("snap", "jobs-sub")
	pub(e, "jobs", "b", "c")
	if n := logged(); n != 2 {
		t.Errorf("logged %d messages with a snapshot, want 2", n)
	}
	if err := e.client.SubscriptionAdminClient.DeleteSnapshot(context.Background(), &pubsubpb.DeleteSnapshotRequest{Snapshot: snapName("snap")}); err != nil {
		t.Fatal(err)
	}
	pub(e, "jobs", "d")
	if n := logged(); n != 0 {
		t.Errorf("log kept %d messages after the snapshot was deleted", n)
	}
}

func TestSnapshotsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	clock := &stepClock{t: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	e := startEmulator(t, dir, clock)
	e.topic("jobs")
	e.sub(&pubsubpb.Subscription{Name: subName("jobs-sub"), Topic: topicName("jobs")})
	pub(e, "jobs", "a")
	e.snapshot("snap", "jobs-sub")
	pub(e, "jobs", "b")
	e.drain("jobs-sub")
	e.stop()

	e = startEmulator(t, dir, clock)
	if err := e.seekSnapshot("jobs-sub", "snap"); err != nil {
		t.Fatal(err)
	}
	if got := joined(e.drain("jobs-sub")); got != "a,b" {
		t.Errorf("seek after restart: %s", got)
	}
	// Message IDs keep counting past the snapshot's.
	ids := e.publish("jobs", &pubsub.Message{Data: []byte("c")})
	if n, _ := strconv.Atoi(ids[0]); n <= 2 {
		t.Errorf("message id after restart: %v", ids)
	}
}
