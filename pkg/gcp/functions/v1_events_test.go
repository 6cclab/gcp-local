package functions

import (
	"encoding/json"
	"net/http"
	"testing"

	fnv1 "cloud.google.com/go/functions/apiv1/functionspb"
	"cloud.google.com/go/functions/apiv2/functionspb"
	"github.com/googleapis/google-cloudevents-go/cloud/firestoredata"
	"google.golang.org/protobuf/proto"
)

func TestFirebaseV1BackgroundEvents(t *testing.T) {
	docName := "projects/my-project/databases/(default)/documents/users/ana"
	changed, err := proto.Marshal(&firestoredata.DocumentEventData{Value: &firestoredata.Document{Name: docName}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		eventType, resource, source, subject, wantResource, key string
		data                                                    []byte
	}{
		{"google.pubsub.topic.publish", "projects/my-project/topics/orders", "//pubsub.googleapis.com/projects/my-project/topics/orders", "", "projects/my-project/topics/orders", "data", []byte(`{"message":{"data":"aGVsbG8=","messageId":"1"}}`)},
		{"google.storage.object.finalize", "projects/_/buckets/photos", "//storage.googleapis.com/projects/_/buckets/photos", "objects/a.jpg", "projects/_/buckets/photos/objects/a.jpg", "name", []byte(`{"name":"a.jpg"}`)},
		{"providers/cloud.firestore/eventTypes/document.create", "projects/my-project/databases/(default)/documents/users/{id}", "//firestore.googleapis.com/projects/my-project/databases/(default)", "documents/users/ana", docName, "value", changed},
	} {
		t.Run(tc.eventType, func(t *testing.T) {
			trigger, err := v1Trigger(&fnv1.EventTrigger{EventType: tc.eventType, Resource: tc.resource})
			if err != nil {
				t.Fatal(err)
			}
			f := &functionspb.Function{Name: parent + "/functions/legacy", EventTrigger: trigger, Environment: functionspb.Environment_GEN_1}
			headers := http.Header{}
			headers.Set("Ce-Id", "1")
			headers.Set("Ce-Source", tc.source)
			headers.Set("Ce-Subject", tc.subject)
			headers.Set("Ce-Time", "2026-01-02T03:04:05Z")
			header, data, err := legacyEvent(f, headers, tc.data)
			if err != nil {
				t.Fatal(err)
			}
			var payload struct {
				Data    map[string]json.RawMessage
				Context struct {
					EventType, EventID, Timestamp string
					Resource                      struct{ Name string }
				}
			}
			if err := json.Unmarshal(data, &payload); err != nil {
				t.Fatal(err)
			}
			if header.Get("Content-Type") != "application/json" || payload.Context.EventType != tc.eventType ||
				payload.Context.EventID != "1" || payload.Context.Resource.Name != tc.wantResource || len(payload.Data[tc.key]) == 0 ||
				signatureType(f) != "event" {
				t.Fatalf("background event: %s", data)
			}
		})
	}
}
