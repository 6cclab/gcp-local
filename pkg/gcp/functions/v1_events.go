package functions

import (
	"encoding/json"
	"net/http"
	"strings"

	"cloud.google.com/go/functions/apiv2/functionspb"
	"github.com/googleapis/google-cloudevents-go/cloud/firestoredata"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// legacyEvent converts the common CloudEvent representation to the background
// event envelope consumed by the first-generation Functions Framework.
func legacyEvent(f *functionspb.Function, header http.Header, body []byte) (http.Header, []byte, error) {
	t := legacyTrigger(f, f.EventTrigger)
	resource := strings.TrimPrefix(header.Get("Ce-Source"), "//"+t.Service+"/")
	subject := header.Get("Ce-Subject")
	if subject != "" {
		resource += "/" + subject
	}
	var data json.RawMessage = body
	switch {
	case f.EventTrigger.EventType == pubsubEvent:
		var push struct{ Message json.RawMessage }
		if err := json.Unmarshal(body, &push); err != nil {
			return nil, nil, err
		}
		data = push.Message
	case t.Service == "firestore.googleapis.com":
		var event firestoredata.DocumentEventData
		if err := proto.Unmarshal(body, &event); err != nil {
			return nil, nil, err
		}
		payload := map[string]json.RawMessage{"oldValue": json.RawMessage(`{}`), "value": json.RawMessage(`{}`)}
		if event.OldValue != nil {
			payload["oldValue"], _ = protojson.Marshal(event.OldValue)
			resource = event.OldValue.Name
		}
		if event.Value != nil {
			payload["value"], _ = protojson.Marshal(event.Value)
			resource = event.Value.Name
		}
		if event.UpdateMask != nil {
			payload["updateMask"], _ = protojson.Marshal(event.UpdateMask)
		}
		data, _ = json.Marshal(payload)
	}
	out, err := json.Marshal(map[string]any{
		"data": data,
		"context": map[string]any{
			"eventId": header.Get("Ce-Id"), "eventType": t.EventType, "timestamp": header.Get("Ce-Time"),
			"resource": map[string]string{"service": t.Service, "name": resource},
		},
	})
	return http.Header{"Content-Type": []string{"application/json"}}, out, err
}
