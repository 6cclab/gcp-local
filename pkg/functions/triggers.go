package functions

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"cloud.google.com/go/functions/apiv2/functionspb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"local-stack/pkg/storage"
)

// triggerState is what an event trigger set up, so it can be kept across
// updates and removed with the function. Pub/Sub and Cloud Storage events
// arrive through a push subscription; a Cloud Storage trigger adds a topic
// and a bucket notification feeding it, as Eventarc does. Firestore events
// come straight from the emulator, for the trigger registered with it.
type triggerState struct {
	Firestore    string `json:"firestore,omitempty"` // the trigger's ID in the emulator
	Project      string `json:"project,omitempty"`
	Subscription string `json:"subscription,omitempty"`
	Topic        string `json:"topic,omitempty"`
	OwnedTopic   bool   `json:"ownedTopic,omitempty"` // created for the trigger; deleted with it
	Bucket       string `json:"bucket,omitempty"`
	Notification string `json:"notification,omitempty"` // the bucket notification config's ID
	Source       string `json:"source,omitempty"`       // what it listens to: see sourceOf
}

// sourceOf names what a trigger listens to: two specs with the same source
// can share a subscription. A Pub/Sub trigger without a topic has none yet.
func sourceOf(et *functionspb.EventTrigger) string {
	if firestoreEvents[et.EventType] {
		t, _ := firestoreTrigger(et)
		return fmt.Sprintf("firestore:%s:%s:%s:%s:%v", t.EventType, t.Database, t.Namespace, t.Document, t.Pattern)
	}
	if bucket := triggerBucket(et); bucket != "" {
		return "storage:" + et.EventType + ":" + bucket
	}
	if et.PubsubTopic == "" {
		return ""
	}
	return "pubsub:" + et.PubsubTopic
}

func encodeTrigger(t triggerState) string {
	if t.Subscription == "" && t.Firestore == "" {
		return ""
	}
	b, _ := json.Marshal(t)
	return string(b)
}

// decodeTrigger reads the trigger column. Rows written before triggers had
// state hold just the subscription of a Pub/Sub trigger.
func decodeTrigger(v string, f *functionspb.Function) triggerState {
	var t triggerState
	if strings.HasPrefix(v, "{") {
		json.Unmarshal([]byte(v), &t)
		return t
	}
	if v != "" {
		topic := f.GetEventTrigger().GetPubsubTopic()
		t = triggerState{Subscription: v, Topic: topic, Source: "pubsub:" + topic}
	}
	return t
}

// setTrigger sets up a function's event trigger and returns its state. An
// update that keeps the source keeps the subscription, and the messages
// waiting in it; otherwise the previous trigger is removed first.
func (s *Service) setTrigger(n functionName, f *functionspb.Function, prev triggerState) (triggerState, error) {
	ctx := context.WithoutCancel(s.ctx)
	et := f.GetEventTrigger()
	if et != nil && firestoreEvents[et.EventType] {
		return s.setFirestoreTrigger(n, et, prev)
	}
	if prev.Subscription != "" && et != nil && s.opts.PubSub != nil {
		src := sourceOf(et)
		same := src == prev.Source || (src == "" && strings.HasPrefix(prev.Source, "pubsub:") && prev.OwnedTopic)
		if _, err := s.opts.PubSub.GetSubscription(ctx, &pubsubpb.GetSubscriptionRequest{Subscription: prev.Subscription}); err == nil && same {
			et.PubsubTopic = prev.Topic
			s.fillTrigger(n, et, randomHex(2))
			return prev, nil
		}
	}
	s.removeTrigger(prev)
	if et == nil {
		return triggerState{}, nil
	}
	if s.opts.PubSub == nil {
		return triggerState{}, status.Error(codes.Unavailable, "Pub/Sub isn't running, so local-stack can't deliver events to this function.")
	}

	suffix := randomHex(2)
	t := triggerState{}
	bucket := triggerBucket(et)
	if bucket != "" || et.PubsubTopic == "" {
		// Eventarc's transport topic.
		et.PubsubTopic = "projects/" + n.Project + "/topics/eventarc-" + n.Location + "-" + n.ID + "-" + suffix
		if _, err := s.opts.PubSub.CreateTopic(ctx, &pubsubpb.Topic{Name: et.PubsubTopic}); err != nil {
			return triggerState{}, err
		}
		t.OwnedTopic = true
	}
	t.Topic = et.PubsubTopic
	if bucket != "" {
		if s.opts.Storage == nil {
			s.removeTrigger(t)
			return triggerState{}, status.Error(codes.Unavailable, "Cloud Storage isn't running, so local-stack can't deliver its events to this function.")
		}
		cfg, err := s.opts.Storage.InsertNotification(bucket, storage.Notification{
			Topic: t.Topic, PayloadFormat: storage.PayloadJSON, EventTypes: []string{storageEvents[et.EventType]},
		})
		if err != nil {
			s.removeTrigger(t)
			return triggerState{}, status.Errorf(codes.InvalidArgument, "Couldn't add a notification to bucket %s: %s", bucket, messageOf(err))
		}
		t.Bucket, t.Notification = bucket, cfg.ID
	}

	et.Trigger = ""
	s.fillTrigger(n, et, suffix)
	t.Subscription = "projects/" + n.Project + "/subscriptions/eventarc-" + n.Location + "-" + n.ID + "-" + suffix + "-sub"
	t.Source = sourceOf(et)
	_, err := s.opts.PubSub.CreateSubscription(ctx, &pubsubpb.Subscription{
		Name:               t.Subscription,
		Topic:              t.Topic,
		AckDeadlineSeconds: 600,
		PushConfig:         &pubsubpb.PushConfig{PushEndpoint: strings.TrimSuffix(s.opts.BaseURL, "/") + eventPath + n.String()},
	})
	if err != nil {
		t.Subscription = ""
		s.removeTrigger(t)
		return triggerState{}, fmt.Errorf("Couldn't subscribe the function to %s: %s", t.Topic, messageOf(err))
	}
	return t, nil
}

// setFirestoreTrigger registers a Firestore trigger with the emulator,
// keeping the previous one when its filters are the same.
func (s *Service) setFirestoreTrigger(n functionName, et *functionspb.EventTrigger, prev triggerState) (triggerState, error) {
	if prev.Firestore != "" && prev.Source == sourceOf(et) {
		s.fillTrigger(n, et, randomHex(2))
		return prev, nil
	}
	s.removeTrigger(prev)
	if s.opts.Firestore == nil {
		return triggerState{}, status.Error(codes.Unavailable, "Firestore isn't running, so local-stack can't deliver its events to this function.")
	}
	ft, err := firestoreTrigger(et)
	if err != nil {
		return triggerState{}, err
	}
	suffix := randomHex(2)
	t := triggerState{Firestore: n.Location + "-" + n.ID + "-" + suffix, Project: n.Project, Source: sourceOf(et)}
	if err := s.opts.Firestore.SetTrigger(n.Project, t.Firestore, ft); err != nil {
		return triggerState{}, fmt.Errorf("Couldn't set up the Firestore trigger: %s", messageOf(err))
	}
	et.Trigger = ""
	s.fillTrigger(n, et, suffix)
	return t, nil
}

// removeTrigger deletes what a trigger set up. Parts already gone are skipped.
func (s *Service) removeTrigger(t triggerState) {
	ctx := context.WithoutCancel(s.ctx)
	if s.opts.Firestore != nil && t.Firestore != "" {
		s.opts.Firestore.RemoveTrigger(t.Project, t.Firestore)
	}
	if s.opts.PubSub != nil && t.Subscription != "" {
		s.opts.PubSub.DeleteSubscription(ctx, &pubsubpb.DeleteSubscriptionRequest{Subscription: t.Subscription})
	}
	if s.opts.Storage != nil && t.Notification != "" {
		s.opts.Storage.DeleteNotification(t.Bucket, t.Notification)
	}
	if s.opts.PubSub != nil && t.OwnedTopic && t.Topic != "" {
		s.opts.PubSub.DeleteTopic(ctx, &pubsubpb.DeleteTopicRequest{Topic: t.Topic})
	}
}

// fillTrigger sets the trigger's output fields, keeping any it has.
func (s *Service) fillTrigger(n functionName, et *functionspb.EventTrigger, suffix string) {
	if et.TriggerRegion == "" {
		et.TriggerRegion = n.Location
	}
	if et.ServiceAccountEmail == "" {
		et.ServiceAccountEmail = computeServiceAccount(n.Project)
	}
	if et.Trigger == "" {
		et.Trigger = n.parent() + "/triggers/" + n.ID + "-" + suffix
	}
}

// messageOf is an error's message without a gRPC status prefix.
func messageOf(err error) string {
	if st, ok := status.FromError(err); ok {
		return st.Message()
	}
	return err.Error()
}
