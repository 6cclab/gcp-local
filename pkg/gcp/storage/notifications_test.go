package storage

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	gcs "cloud.google.com/go/storage"

	"github.com/6cclab/stackyard/pkg/gcp/pubsub"
)

// notifyEnv is a storage emulator wired to an in-process Pub/Sub, with a
// topic and a pull subscription to read notifications from.
type notifyEnv struct {
	*emulator
	ps *pubsub.Service
}

const notifyTopic = "projects/" + testProject + "/topics/uploads"
const notifySub = "projects/" + testProject + "/subscriptions/uploads-reader"

func newNotifyEnv(t *testing.T) *notifyEnv {
	t.Helper()
	e := newEmulator(t)
	ps, err := pubsub.Open(e.dir, e.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })
	ps.PullWait = time.Millisecond // Pull returns at once; notifications are published before writes return
	e.svc.SetNotifier(ps, e.srv.URL)
	ctx := context.Background()
	if _, err := ps.CreateTopic(ctx, &pubsubpb.Topic{Name: notifyTopic}); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.CreateSubscription(ctx, &pubsubpb.Subscription{Name: notifySub, Topic: notifyTopic}); err != nil {
		t.Fatal(err)
	}
	return &notifyEnv{e, ps}
}

// drain pulls and acknowledges every waiting notification, in publish order.
func (e *notifyEnv) drain(t *testing.T) []*pubsubpb.PubsubMessage {
	t.Helper()
	ctx := context.Background()
	res, err := e.ps.Pull(ctx, &pubsubpb.PullRequest{Subscription: notifySub, MaxMessages: 100})
	if err != nil {
		t.Fatal(err)
	}
	var out []*pubsubpb.PubsubMessage
	var acks []string
	for _, m := range res.ReceivedMessages {
		out = append(out, m.Message)
		acks = append(acks, m.AckId)
	}
	if len(acks) > 0 {
		e.ps.Acknowledge(ctx, &pubsubpb.AcknowledgeRequest{Subscription: notifySub, AckIds: acks})
	}
	return out
}

// events lists "TYPE object" for each message, for compact comparisons.
func events(msgs []*pubsubpb.PubsubMessage) string {
	var parts []string
	for _, m := range msgs {
		parts = append(parts, m.Attributes["eventType"]+" "+m.Attributes["objectId"])
	}
	return strings.Join(parts, ", ")
}

func writeText(t *testing.T, b *gcs.BucketHandle, name, body string) *gcs.ObjectAttrs {
	t.Helper()
	w := b.Object(name).NewWriter(context.Background())
	w.ContentType = "text/plain"
	w.Write([]byte(body))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return w.Attrs()
}

func TestNotifications(t *testing.T) {
	ctx := context.Background()
	e := newNotifyEnv(t)
	b := e.bucket(t, "uploads-bucket", nil)

	// The Go client's notification API, against a topic that exists and one that doesn't.
	if _, err := b.AddNotification(ctx, &gcs.Notification{TopicProjectID: testProject, TopicID: "missing", PayloadFormat: gcs.JSONPayload}); err == nil {
		t.Error("a notification to a missing topic was accepted")
	}
	n, err := b.AddNotification(ctx, &gcs.Notification{TopicProjectID: testProject, TopicID: "uploads", PayloadFormat: gcs.JSONPayload,
		CustomAttributes: map[string]string{"app": "photos"}})
	if err != nil {
		t.Fatal(err)
	}
	if list, err := b.Notifications(ctx); err != nil || list[n.ID] == nil || list[n.ID].TopicID != "uploads" {
		t.Fatalf("list: %v %v", list, err)
	}

	// A new object: finalize, with the object resource as data.
	attrs := writeText(t, b, "photos/cat.jpg", "meow")
	msgs := e.drain(t)
	if events(msgs) != "OBJECT_FINALIZE photos/cat.jpg" {
		t.Fatalf("after a write: %s", events(msgs))
	}
	m := msgs[0]
	var obj map[string]any
	json.Unmarshal(m.Data, &obj)
	if obj["name"] != "photos/cat.jpg" || obj["size"] != "4" || m.Attributes["app"] != "photos" || m.Attributes["payloadFormat"] != "JSON_API_V1" ||
		m.Attributes["bucketId"] != "uploads-bucket" || m.Attributes["notificationConfig"] != "projects/_/buckets/uploads-bucket/notificationConfigs/"+n.ID {
		t.Errorf("message: %v %s", m.Attributes, m.Data)
	}

	// An overwrite: the old generation is deleted, then the new one finalized.
	writeText(t, b, "photos/cat.jpg", "purr")
	msgs = e.drain(t)
	if events(msgs) != "OBJECT_DELETE photos/cat.jpg, OBJECT_FINALIZE photos/cat.jpg" {
		t.Fatalf("after an overwrite: %s", events(msgs))
	}
	if msgs[0].Attributes["objectGeneration"] != itoa(attrs.Generation) || msgs[1].Attributes["overwroteGeneration"] != itoa(attrs.Generation) {
		t.Errorf("overwrite generations: %v / %v", msgs[0].Attributes, msgs[1].Attributes)
	}

	if _, err := b.Object("photos/cat.jpg").Update(ctx, gcs.ObjectAttrsToUpdate{Metadata: map[string]string{"k": "v"}}); err != nil {
		t.Fatal(err)
	}
	if got := events(e.drain(t)); got != "OBJECT_METADATA_UPDATE photos/cat.jpg" {
		t.Errorf("after a metadata update: %s", got)
	}
	if err := b.Object("photos/cat.jpg").Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if got := events(e.drain(t)); got != "OBJECT_DELETE photos/cat.jpg" {
		t.Errorf("after a delete: %s", got)
	}

	// Once the config is deleted, nothing more is published.
	if err := b.DeleteNotification(ctx, n.ID); err != nil {
		t.Fatal(err)
	}
	writeText(t, b, "photos/dog.jpg", "woof")
	if got := events(e.drain(t)); got != "" {
		t.Errorf("after deleting the config: %s", got)
	}
}

func TestNotificationFilters(t *testing.T) {
	ctx := context.Background()
	e := newNotifyEnv(t)
	b := e.bucket(t, "filtered-bucket", nil)
	if _, err := b.AddNotification(ctx, &gcs.Notification{TopicProjectID: testProject, TopicID: "uploads", PayloadFormat: gcs.NoPayload,
		EventTypes: []string{gcs.ObjectFinalizeEvent}, ObjectNamePrefix: "in/"}); err != nil {
		t.Fatal(err)
	}
	writeText(t, b, "out/a.txt", "x")
	writeText(t, b, "in/b.txt", "x")
	b.Object("in/b.txt").Delete(ctx)
	msgs := e.drain(t)
	if events(msgs) != "OBJECT_FINALIZE in/b.txt" {
		t.Fatalf("filtered: %s", events(msgs))
	}
	if len(msgs[0].Data) != 0 {
		t.Errorf("payload NONE sent data: %s", msgs[0].Data)
	}
}

func TestNotificationsWithVersioning(t *testing.T) {
	ctx := context.Background()
	e := newNotifyEnv(t)
	b := e.bucket(t, "versioned-bucket", &gcs.BucketAttrs{VersioningEnabled: true})
	if _, err := b.AddNotification(ctx, &gcs.Notification{TopicProjectID: testProject, TopicID: "uploads", PayloadFormat: gcs.JSONPayload}); err != nil {
		t.Fatal(err)
	}
	writeText(t, b, "doc.txt", "v1")
	writeText(t, b, "doc.txt", "v2")
	b.Object("doc.txt").Delete(ctx)
	if got := events(e.drain(t)); got != "OBJECT_FINALIZE doc.txt, OBJECT_ARCHIVE doc.txt, OBJECT_FINALIZE doc.txt, OBJECT_ARCHIVE doc.txt" {
		t.Errorf("versioned: %s", got)
	}
}

func TestNotificationConfigValidation(t *testing.T) {
	e := newNotifyEnv(t)
	e.bucket(t, "v-bucket", nil)
	for _, body := range []string{
		`{"topic":"uploads","payload_format":"JSON_API_V1"}`,
		`{"topic":"projects/` + testProject + `/topics/uploads"}`,
		`{"topic":"projects/` + testProject + `/topics/uploads","payload_format":"XML"}`,
		`{"topic":"projects/` + testProject + `/topics/uploads","payload_format":"NONE","event_types":["OBJECT_CREATE"]}`,
	} {
		res, err := http.Post(e.srv.URL+"/storage/v1/b/v-bucket/notificationConfigs", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 400 {
			t.Errorf("%s: %d, want 400", body, res.StatusCode)
		}
	}
	// A plain topic name is stored in the //pubsub.googleapis.com/ form.
	n, err := e.svc.InsertNotification("v-bucket", Notification{Topic: "projects/" + testProject + "/topics/uploads", PayloadFormat: PayloadNone})
	if err != nil || n.Topic != "//pubsub.googleapis.com/projects/"+testProject+"/topics/uploads" {
		t.Errorf("insert: %+v %v", n, err)
	}
}

func TestProjectServiceAccount(t *testing.T) {
	e := newEmulator(t)
	sa, err := e.client.ServiceAccount(context.Background(), testProject)
	if err != nil || !strings.HasSuffix(sa, "@gs-project-accounts.iam.gserviceaccount.com") || !strings.HasPrefix(sa, "service-") {
		t.Errorf("service account: %q %v", sa, err)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestObjectACLNotification(t *testing.T) {
	ctx := context.Background()
	e := newNotifyEnv(t)
	b := e.bucket(t, "acl-notifications", nil)
	if _, err := b.AddNotification(ctx, &gcs.Notification{TopicProjectID: testProject, TopicID: "uploads",
		EventTypes: []string{EventMetadataUpdate}, PayloadFormat: gcs.JSONPayload}); err != nil {
		t.Fatal(err)
	}
	obj := b.Object("doc")
	writeText(t, b, "doc", "present")
	const entity = gcs.AllUsers
	if err := obj.ACL().Set(ctx, entity, gcs.RoleReader); err != nil {
		t.Fatal(err)
	}
	if err := obj.ACL().Delete(ctx, entity); err != nil {
		t.Fatal(err)
	}
	msgs := e.drain(t)
	if got := events(msgs); got != "OBJECT_METADATA_UPDATE doc, OBJECT_METADATA_UPDATE doc" {
		t.Fatalf("ACL events: %s", got)
	}
	for i, msg := range msgs {
		var obj objectResource
		if err := json.Unmarshal(msg.Data, &obj); err != nil {
			t.Fatal(err)
		}
		if obj.Metageneration != strconv.Itoa(i+2) {
			t.Fatalf("metageneration: %s", obj.Metageneration)
		}
	}
}
