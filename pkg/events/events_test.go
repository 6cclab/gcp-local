package events

import (
	"bytes"
	"testing"
)

func TestFromPubSubPush(t *testing.T) {
	push := []byte(`{"message":{"data":"aGk=","messageId":"42","publishTime":"2026-12-03T12:00:00Z"},"subscription":"projects/p/subscriptions/s"}`)
	h, body, err := FromPubSubPush(push, "projects/my-project/topics/orders")
	if err != nil {
		t.Fatal(err)
	}
	if h["Ce-Id"] != "42" || h["Ce-Source"] != "//pubsub.googleapis.com/projects/my-project/topics/orders" ||
		h["Ce-Type"] != PubSubPublished || h["Ce-Specversion"] != "1.0" || h["Ce-Time"] != "2026-12-03T12:00:00Z" || !bytes.Equal(body, push) {
		t.Errorf("%v %s", h, body)
	}
	if _, _, err := FromPubSubPush([]byte(`{}`), "t"); err == nil {
		t.Error("a non-push body was accepted")
	}
}

func TestFromStorageNotification(t *testing.T) {
	push := []byte(`{"message":{"data":"eyJuYW1lIjoiYS50eHQifQ==","messageId":"7","publishTime":"2026-12-03T12:00:01Z",
		"attributes":{"eventType":"OBJECT_FINALIZE","bucketId":"uploads","objectId":"in/a.txt","eventTime":"2026-12-03T12:00:00Z"}}}`)
	h, body, err := FromStorageNotification(push)
	if err != nil {
		t.Fatal(err)
	}
	if h["Ce-Type"] != "google.cloud.storage.object.v1.finalized" || h["Ce-Source"] != "//storage.googleapis.com/projects/_/buckets/uploads" ||
		h["Ce-Subject"] != "objects/in/a.txt" || h["Ce-Id"] != "7" || h["Ce-Time"] != "2026-12-03T12:00:00Z" || string(body) != `{"name":"a.txt"}` {
		t.Errorf("%v %s", h, body)
	}
	if _, _, err := FromStorageNotification([]byte(`{"message":{"messageId":"1","attributes":{"eventType":"SOMETHING"}}}`)); err == nil {
		t.Error("a message that isn't a storage notification was accepted")
	}
}
