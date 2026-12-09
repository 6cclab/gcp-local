// Package events is the plumbing Eventarc sets up in Google Cloud, shared by
// event-triggered functions and Eventarc triggers: Pub/Sub messages and
// Cloud Storage changes arrive through a push subscription and are turned
// into the CloudEvents Eventarc delivers.
package events

import (
	"context"
	"encoding/json"
	"fmt"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/6cclab/stackyard/pkg/gcp/storage"
)

// PubSubPublished is the event type of a Pub/Sub message.
const PubSubPublished = "google.cloud.pubsub.topic.v1.messagePublished"

// StorageNotifications maps Cloud Storage event types to the bucket
// notification event they come from.
var StorageNotifications = map[string]string{
	"google.cloud.storage.object.v1.finalized":       "OBJECT_FINALIZE",
	"google.cloud.storage.object.v1.deleted":         "OBJECT_DELETE",
	"google.cloud.storage.object.v1.archived":        "OBJECT_ARCHIVE",
	"google.cloud.storage.object.v1.metadataUpdated": "OBJECT_METADATA_UPDATE",
}

// storageEventTypes is the inverse of StorageNotifications.
var storageEventTypes = func() map[string]string {
	m := map[string]string{}
	for k, v := range StorageNotifications {
		m[v] = k
	}
	return m
}()

// FromStorageNotification turns the push of a Cloud Storage notification
// into the CloudEvent Eventarc delivers for a storage trigger: ce-* headers,
// and the object resource (the notification's payload) as the data.
func FromStorageNotification(pushBody []byte) (map[string]string, []byte, error) {
	var push struct {
		Message struct {
			Data        []byte            `json:"data"`
			Attributes  map[string]string `json:"attributes"`
			MessageID   string            `json:"messageId"`
			PublishTime string            `json:"publishTime"`
		} `json:"message"`
	}
	if err := json.Unmarshal(pushBody, &push); err != nil || push.Message.MessageID == "" {
		return nil, nil, fmt.Errorf("not a Pub/Sub push request")
	}
	a := push.Message.Attributes
	eventType, ok := storageEventTypes[a["eventType"]]
	if !ok || a["bucketId"] == "" {
		return nil, nil, fmt.Errorf("not a Cloud Storage notification")
	}
	t := a["eventTime"]
	if t == "" {
		t = push.Message.PublishTime
	}
	headers := map[string]string{
		"Ce-Specversion": "1.0",
		"Ce-Id":          push.Message.MessageID,
		"Ce-Source":      "//storage.googleapis.com/projects/_/buckets/" + a["bucketId"],
		"Ce-Type":        eventType,
		"Ce-Subject":     "objects/" + a["objectId"],
		"Ce-Time":        t,
		"Content-Type":   "application/json",
	}
	return headers, push.Message.Data, nil
}

// FromPubSubPush turns a Pub/Sub push request body into the CloudEvent
// Eventarc delivers for a published message, in binary mode: ce-* headers,
// and the push body (message and subscription) as the data.
func FromPubSubPush(pushBody []byte, topic string) (map[string]string, []byte, error) {
	var push struct {
		Message struct {
			MessageID   string `json:"messageId"`
			PublishTime string `json:"publishTime"`
		} `json:"message"`
	}
	if err := json.Unmarshal(pushBody, &push); err != nil || push.Message.MessageID == "" {
		return nil, nil, fmt.Errorf("not a Pub/Sub push request")
	}
	headers := map[string]string{
		"Ce-Specversion": "1.0",
		"Ce-Id":          push.Message.MessageID,
		"Ce-Source":      "//pubsub.googleapis.com/" + topic,
		"Ce-Type":        PubSubPublished,
		"Ce-Time":        push.Message.PublishTime,
		"Content-Type":   "application/json",
	}
	return headers, pushBody, nil
}

// PubSub is what the plumbing needs from the Pub/Sub service.
type PubSub interface {
	CreateTopic(context.Context, *pubsubpb.Topic) (*pubsubpb.Topic, error)
	CreateSubscription(context.Context, *pubsubpb.Subscription) (*pubsubpb.Subscription, error)
	GetSubscription(context.Context, *pubsubpb.GetSubscriptionRequest) (*pubsubpb.Subscription, error)
	DeleteSubscription(context.Context, *pubsubpb.DeleteSubscriptionRequest) (*emptypb.Empty, error)
	DeleteTopic(context.Context, *pubsubpb.DeleteTopicRequest) (*emptypb.Empty, error)
}

// Storage is what the plumbing needs from the Cloud Storage service.
type Storage interface {
	InsertNotification(bucket string, n storage.Notification) (storage.Notification, error)
	DeleteNotification(bucket, id string) error
}

// Wiring is what Connect set up, so it can be removed. Its JSON keys are
// stored in functions' state; keep them.
type Wiring struct {
	Subscription string `json:"subscription,omitempty"`
	Topic        string `json:"topic,omitempty"`
	OwnedTopic   bool   `json:"ownedTopic,omitempty"` // created for the trigger; deleted with it
	Bucket       string `json:"bucket,omitempty"`
	Notification string `json:"notification,omitempty"` // the bucket notification config's ID
}

// Plumbing sets up event delivery with gcp-local's Pub/Sub and Cloud
// Storage. Storage may be nil when only Pub/Sub events are needed.
type Plumbing struct {
	PubSub  PubSub
	Storage Storage
}

// Source is what a trigger listens to and where its events go.
type Source struct {
	Project   string
	EventType string
	// Topic is a Pub/Sub trigger's topic; empty means Eventarc makes one.
	Topic string
	// Bucket is a Cloud Storage trigger's bucket.
	Bucket string
	// Name names what's created: topic Name, subscription Name-sub
	// (eventarc-REGION-ID-SUFFIX, as Eventarc names them).
	Name string
	// Endpoint is where the subscription pushes.
	Endpoint string
}

// Connect makes a source's transport: a topic when Eventarc would make one
// (for Cloud Storage, or a Pub/Sub trigger without a topic), the bucket's
// notification for Cloud Storage, and a push subscription to the endpoint.
// On failure, what it made is removed.
func (p Plumbing) Connect(ctx context.Context, src Source) (Wiring, error) {
	if p.PubSub == nil {
		return Wiring{}, status.Error(codes.Unavailable, "Pub/Sub isn't running, so gcp-local can't deliver events.")
	}
	w := Wiring{Topic: src.Topic}
	if src.Bucket != "" || src.Topic == "" {
		w.Topic = "projects/" + src.Project + "/topics/" + src.Name
		if _, err := p.PubSub.CreateTopic(ctx, &pubsubpb.Topic{Name: w.Topic}); err != nil {
			return Wiring{}, err
		}
		w.OwnedTopic = true
	}
	if src.Bucket != "" {
		if p.Storage == nil {
			p.Disconnect(ctx, w)
			return Wiring{}, status.Error(codes.Unavailable, "Cloud Storage isn't running, so gcp-local can't deliver its events.")
		}
		cfg, err := p.Storage.InsertNotification(src.Bucket, storage.Notification{
			Topic: w.Topic, PayloadFormat: storage.PayloadJSON, EventTypes: []string{StorageNotifications[src.EventType]},
		})
		if err != nil {
			p.Disconnect(ctx, w)
			return Wiring{}, status.Errorf(codes.InvalidArgument, "Couldn't add a notification to bucket %s: %s", src.Bucket, messageOf(err))
		}
		w.Bucket, w.Notification = src.Bucket, cfg.ID
	}
	sub := "projects/" + src.Project + "/subscriptions/" + src.Name + "-sub"
	if _, err := p.PubSub.CreateSubscription(ctx, &pubsubpb.Subscription{
		Name: sub, Topic: w.Topic, AckDeadlineSeconds: 600,
		PushConfig: &pubsubpb.PushConfig{PushEndpoint: src.Endpoint},
	}); err != nil {
		p.Disconnect(ctx, w)
		return Wiring{}, fmt.Errorf("Couldn't subscribe to %s: %s", w.Topic, messageOf(err))
	}
	w.Subscription = sub
	return w, nil
}

// Live reports whether a wiring's subscription still exists.
func (p Plumbing) Live(ctx context.Context, w Wiring) bool {
	if p.PubSub == nil || w.Subscription == "" {
		return false
	}
	_, err := p.PubSub.GetSubscription(ctx, &pubsubpb.GetSubscriptionRequest{Subscription: w.Subscription})
	return err == nil
}

// Disconnect removes what Connect set up. Parts already gone are skipped.
func (p Plumbing) Disconnect(ctx context.Context, w Wiring) {
	if p.PubSub != nil && w.Subscription != "" {
		p.PubSub.DeleteSubscription(ctx, &pubsubpb.DeleteSubscriptionRequest{Subscription: w.Subscription})
	}
	if p.Storage != nil && w.Notification != "" {
		p.Storage.DeleteNotification(w.Bucket, w.Notification)
	}
	if p.PubSub != nil && w.OwnedTopic && w.Topic != "" {
		p.PubSub.DeleteTopic(ctx, &pubsubpb.DeleteTopicRequest{Topic: w.Topic})
	}
}

// messageOf is an error's message without a gRPC status prefix.
func messageOf(err error) string {
	if st, ok := status.FromError(err); ok {
		return st.Message()
	}
	return err.Error()
}
