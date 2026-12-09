package functions

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"cloud.google.com/go/eventarc/apiv1/eventarcpb"
	"cloud.google.com/go/functions/apiv2/functionspb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/events"
	"github.com/6cclab/stackyard/pkg/gcp/firestore"
)

// triggerState is what an event trigger set up, so it can be kept across
// updates and removed with the function. Pub/Sub and Cloud Storage events
// arrive through a push subscription; a Cloud Storage trigger adds a topic
// and a bucket notification feeding it, as Eventarc does. Firestore events
// come from the emulator, through Firestore, for the trigger registered with it.
type triggerState struct {
	Eventarc        string `json:"eventarc,omitempty"`
	OwnedEventTopic bool   `json:"eventarcOwnedTopic,omitempty"`
	Firestore       string `json:"firestore,omitempty"` // the trigger's ID in the emulator
	Project         string `json:"project,omitempty"`
	events.Wiring
	Source string `json:"source,omitempty"` // what it listens to: see sourceOf
}

// sourceOf names what a trigger listens to: two specs with the same source
// can share a subscription. A Pub/Sub trigger without a topic has none yet.
func sourceOf(et *functionspb.EventTrigger) string {
	if firestore.EventType(et.EventType) {
		t, _ := firestoreTrigger(et)
		return fmt.Sprintf("firestore:%s:%s:%s:%s:%v:%v", t.EventType, t.Database, t.Namespace, t.Document, t.Pattern, t.Retry)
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
	if t.Subscription == "" && t.Firestore == "" && t.Eventarc == "" {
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
		t = triggerState{Wiring: events.Wiring{Subscription: v, Topic: topic}, Source: "pubsub:" + topic}
	}
	return t
}

// setTrigger sets up a function's event trigger and returns its state. An
// update that keeps the source keeps the subscription, and the messages
// waiting in it; otherwise the previous trigger is removed first.
func (s *Service) setTrigger(n functionName, f *functionspb.Function, prev triggerState) (triggerState, error) {
	ctx := context.WithoutCancel(s.ctx)
	et := f.GetEventTrigger()
	if s.eventarc != nil && et != nil && f.Environment != functionspb.Environment_GEN_1 {
		return s.setEventarcTrigger(ctx, n, et, prev)
	}
	if et != nil && firestore.EventType(et.EventType) {
		return s.setFirestoreTrigger(n, et, prev)
	}
	if prev.Subscription != "" && et != nil && s.opts.PubSub != nil {
		src := sourceOf(et)
		same := src == prev.Source || (src == "" && strings.HasPrefix(prev.Source, "pubsub:") && prev.OwnedTopic)
		if s.plumbing().Live(ctx, prev.Wiring) && same {
			et.PubsubTopic = prev.Topic
			s.fillTrigger(n, et, randomHex(2))
			return prev, nil
		}
	}
	s.removeTrigger(prev)
	if et == nil {
		return triggerState{}, nil
	}
	suffix := randomHex(2)
	name := "eventarc-" + n.Location + "-" + n.serviceID() + "-" + suffix
	src := events.Source{Project: n.Project, EventType: et.EventType, Topic: et.PubsubTopic, Bucket: triggerBucket(et), Name: name,
		Endpoint: strings.TrimSuffix(s.opts.BaseURL, "/") + eventPath + n.String()}
	if src.Bucket != "" {
		src.Topic = ""
	}
	w, err := s.plumbing().Connect(ctx, src)
	if err != nil {
		return triggerState{}, err
	}
	et.PubsubTopic = w.Topic
	et.Trigger = ""
	s.fillTrigger(n, et, suffix)
	t := triggerState{Wiring: w, Source: sourceOf(et)}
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
		return triggerState{}, status.Error(codes.Unavailable, "Firestore isn't running, so gcp-local can't deliver its events to this function.")
	}
	ft, err := firestoreTrigger(et)
	if err != nil {
		return triggerState{}, err
	}
	suffix := randomHex(2)
	t := triggerState{Firestore: n.Location + "-" + n.serviceID() + "-" + suffix, Project: n.Project, Source: sourceOf(et)}
	ft.Target = strings.TrimSuffix(s.opts.BaseURL, "/") + firestore.EventPathPrefix + n.Project + "/triggers/" + t.Firestore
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
	if s.eventarc != nil && t.Eventarc != "" {
		_, _ = s.eventarc.DeleteTrigger(ctx, &eventarcpb.DeleteTriggerRequest{Name: t.Eventarc, AllowMissing: true})
	}
	if s.opts.Firestore != nil && t.Firestore != "" {
		s.opts.Firestore.RemoveTrigger(t.Project, t.Firestore)
	}
	s.plumbing().Disconnect(ctx, t.Wiring)
}

// plumbing delivers Pub/Sub and Cloud Storage events through gcp-local's
// services.
func (s *Service) plumbing() events.Plumbing {
	p := events.Plumbing{}
	if s.opts.PubSub != nil {
		p.PubSub = s.opts.PubSub
	}
	if s.opts.Storage != nil {
		p.Storage = s.opts.Storage
	}
	return p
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
		et.Trigger = n.parent() + "/triggers/" + n.serviceID() + "-" + suffix
	}
}

// messageOf is an error's message without a gRPC status prefix.
func messageOf(err error) string {
	if st, ok := status.FromError(err); ok {
		return st.Message()
	}
	return err.Error()
}
