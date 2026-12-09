package functions

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"cloud.google.com/go/eventarc/apiv1/eventarcpb"
	"cloud.google.com/go/functions/apiv2/functionspb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/events"
	"github.com/6cclab/stackyard/pkg/gcp/firestore"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
)

// Eventarc owns the transport and filters for second-generation events.
type Eventarc interface {
	CreateFunctionTrigger(context.Context, *eventarcpb.CreateTriggerRequest) (*longrunningpb.Operation, error)
	GetTrigger(context.Context, *eventarcpb.GetTriggerRequest) (*eventarcpb.Trigger, error)
	DeleteTrigger(context.Context, *eventarcpb.DeleteTriggerRequest) (*longrunningpb.Operation, error)
}

// SetEventarc connects the services before the stack starts serving requests.
func (s *Service) SetEventarc(e Eventarc) { s.eventarc = e }

func (s *Service) setEventarcTrigger(ctx context.Context, n functionName, et *functionspb.EventTrigger, prev triggerState) (triggerState, error) {
	region := et.GetTriggerRegion()
	if region == "" {
		region = n.Location
	}
	source := fmt.Sprintf("%s:%s:%d:%s", region, et.ServiceAccountEmail, et.RetryPolicy, sourceOf(et))
	if prev.Eventarc != "" && prev.Source == source {
		if t, err := s.eventarc.GetTrigger(ctx, &eventarcpb.GetTriggerRequest{Name: prev.Eventarc}); err == nil {
			et.Trigger, et.TriggerRegion, et.ServiceAccountEmail = t.Name, region, t.ServiceAccount
			return prev, nil
		}
	}

	t := &eventarcpb.Trigger{
		EventFilters:   []*eventarcpb.EventFilter{{Attribute: "type", Value: et.EventType}},
		Destination:    &eventarcpb.Destination{Descriptor_: &eventarcpb.Destination_CloudFunction{CloudFunction: n.String()}},
		ServiceAccount: et.ServiceAccountEmail,
	}
	for _, f := range et.EventFilters {
		t.EventFilters = append(t.EventFilters, &eventarcpb.EventFilter{Attribute: f.Attribute, Value: f.Value, Operator: f.Operator})
	}
	topic := et.PubsubTopic
	if prev.OwnedEventTopic && topic == prev.Topic {
		topic = ""
	}
	if topic != "" && triggerBucket(et) == "" && !firestore.EventType(et.EventType) {
		t.Transport = &eventarcpb.Transport{Intermediary: &eventarcpb.Transport_Pubsub{Pubsub: &eventarcpb.Pubsub{Topic: topic}}}
	}
	if et.RetryPolicy != functionspb.EventTrigger_RETRY_POLICY_RETRY {
		t.RetryPolicy = &eventarcpb.Trigger_RetryPolicy{MaxAttempts: 1}
	}

	parent := "projects/" + n.Project + "/locations/" + region
	op, err := s.eventarc.CreateFunctionTrigger(ctx, &eventarcpb.CreateTriggerRequest{Parent: parent, TriggerId: "fn-" + n.serviceID()[:min(len(n.serviceID()), 53)] + "-" + randomHex(3), Trigger: t})
	if err != nil {
		return prev, err
	}
	if op.GetError() != nil {
		return prev, status.ErrorProto(op.GetError())
	}
	if err := op.GetResponse().UnmarshalTo(t); err != nil {
		return prev, err
	}
	s.removeTrigger(prev)
	et.Trigger, et.TriggerRegion, et.ServiceAccountEmail = t.Name, region, t.ServiceAccount
	et.PubsubTopic = t.GetTransport().GetPubsub().GetTopic()
	return triggerState{
		Eventarc:        t.Name,
		Wiring:          events.Wiring{Topic: et.PubsubTopic},
		Source:          fmt.Sprintf("%s:%s:%d:%s", region, et.ServiceAccountEmail, et.RetryPolicy, sourceOf(et)),
		OwnedEventTopic: topic == "" && et.PubsubTopic != "",
	}, nil
}

// DeliverEvent is called by Eventarc after it matches and converts an event.
func (s *Service) DeliverEvent(ctx context.Context, name, trigger, account string, header http.Header, body []byte) int {
	n, err := parseFunctionName(name)
	if err != nil {
		return http.StatusNotFound
	}
	s.mu.Lock()
	_, rec, err := s.loadLocked(n)
	s.mu.Unlock()
	if err != nil || rec.trigger.Eventarc != trigger || rec.fn.State == functionspb.Function_DELETING {
		return http.StatusNoContent
	}
	req := (&http.Request{Method: http.MethodPost, URL: &url.URL{Path: "/"}, Header: header}).WithContext(ctx)
	if s.opts.Invoker != nil {
		audience := rec.fn.GetServiceConfig().GetUri()
		if signer, ok := s.opts.IDTokens.(interface {
			IDToken(string, string, time.Time) string
		}); ok {
			req.Header.Set("Authorization", "Bearer "+signer.IDToken(account, audience, s.opts.Now()))
		}
		if !iamcheck.AllowsInvoker(req, s.opts.Invoker, s.opts.IDTokens, "run.routes.invoke", n.String(), "functions", audience) {
			return http.StatusForbidden
		}
	}
	w := &statusRecorder{header: http.Header{}}
	s.forwardRecord(w, req, n, rec, "/", req.Header, body)
	if w.code == 0 {
		return http.StatusOK
	}
	return w.code
}
