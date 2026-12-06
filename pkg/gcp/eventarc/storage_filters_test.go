package eventarc

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"cloud.google.com/go/eventarc/apiv1/eventarcpb"
	gcs "cloud.google.com/go/storage"
	"google.golang.org/api/option"
)

func TestStorageNamePathFilter(t *testing.T) {
	e := newEnv(t)
	client, err := gcs.NewClient(e.ctx, option.WithEndpoint(e.stSrv.URL+"/storage/v1/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	b := client.Bucket("filtered-uploads")
	if err := b.Create(e.ctx, "my-project", &gcs.BucketAttrs{Location: "EU"}); err != nil {
		t.Fatal(err)
	}
	trigger := e.create("filtered", &eventarcpb.Trigger{
		EventFilters: []*eventarcpb.EventFilter{
			typeFilter("google.cloud.storage.object.v1.finalized"),
			{Attribute: "bucket", Value: "filtered-uploads"},
			{Attribute: "name", Operator: "match-path-pattern", Value: "incoming/{directories=**}/*.txt"},
		}, Destination: toRun(""), RetryPolicy: &eventarcpb.Trigger_RetryPolicy{MaxAttempts: 1},
	})
	// Invoke the push endpoint synchronously for rejected notifications so
	// the assertion does not depend on the Pub/Sub worker's scheduling.
	for _, name := range []string{"outgoing/a.txt", "incoming/sub/a.csv"} {
		push, err := json.Marshal(map[string]any{"message": map[string]any{"messageId": "42", "attributes": map[string]string{
			"eventType": "OBJECT_FINALIZE", "bucketId": "filtered-uploads", "objectId": name,
		}}})
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.Post(e.base+pushPath+trigger.Name, "application/json", strings.NewReader(string(push)))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusNoContent {
			t.Fatalf("push status: %s", res.Status)
		}
		select {
		case event := <-e.run.got:
			t.Fatalf("delivered nonmatching %s: %+v", name, event)
		default:
		}
	}
	writer := b.Object("incoming/sub/a.txt").NewWriter(e.ctx)
	if _, err := writer.Write([]byte("matched")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if event := e.run.next(t); event.header.Get("Ce-Subject") != "objects/incoming/sub/a.txt" {
		t.Fatalf("delivery: %+v", event)
	}
}
