package functions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cloud.google.com/go/eventarc/apiv1/eventarcpb"
	"cloud.google.com/go/functions/apiv2/functionspb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/eventarc"
	"github.com/6cclab/stackyard/pkg/gcp/events"
	"github.com/6cclab/stackyard/pkg/gcp/run"
)

func TestManagedDatastoreTrigger(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	server := httptest.NewUnstartedServer(nil)
	base := "http://" + server.Listener.Addr().String()
	const internalKey = "eventarc-test"
	arc, err := eventarc.Open(e.svc.stateDir, eventarc.Options{
		BaseURL: base, Firestore: e.fs, Function: e.svc.DeliverEvent,
		ManagedIngress: func(r *http.Request) bool { return run.IsInternal(r, internalKey) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer arc.Close()
	server.Config.Handler, err = arc.Handler()
	if err != nil {
		t.Fatal(err)
	}
	server.Start()
	defer server.Close()
	e.svc.SetEventarc(arc)

	f := httpFunction(e.upload(map[string]string{"index.js": "x"}))
	const eventType = "google.cloud.datastore.entity.v1.written"
	f.EventTrigger = &functionspb.EventTrigger{
		EventType: eventType,
		EventFilters: []*functionspb.EventFilter{
			{Attribute: "database", Value: "(default)"},
			{Attribute: "entity", Value: "Order/{id}", Operator: "match-path-pattern"},
		},
	}
	deployed := e.deploy("on-entity", f)
	trigger := deployed.GetEventTrigger().GetTrigger()
	managed, err := arc.GetTrigger(ctx, &eventarcpb.GetTriggerRequest{Name: trigger})
	if err != nil || managed.GetDestination().GetCloudFunction() != deployed.Name {
		t.Fatalf("trigger: %v, %v", managed, err)
	}

	var target string
	e.fs.mu.Lock()
	for _, tr := range e.fs.triggers {
		if tr.EventType == eventType && tr.Database == "(default)" && tr.Document == "Order/{id}" && tr.Pattern {
			target = tr.Target
		}
	}
	e.fs.mu.Unlock()
	if target == "" {
		t.Fatal("Eventarc did not register the Datastore entity filter")
	}
	post := func(client *http.Client, want int) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, target, strings.NewReader("entity data"))
		req.Header.Set("Ce-Type", eventType)
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("delivery status: %d, want %d", res.StatusCode, want)
		}
	}
	post(http.DefaultClient, http.StatusForbidden)
	post(run.InternalClient(nil, internalKey, base), http.StatusNoContent)
	ev := receive(t, e.rt.Events)
	if ev.Body != "entity data" || ev.Headers["Ce-Type"] != eventType || ev.Headers["Content-Type"] != "application/protobuf" {
		t.Fatalf("delivery: %+v", ev)
	}
	op, err := e.client.DeleteFunction(ctx, &functionspb.DeleteFunctionRequest{Name: deployed.Name})
	if err != nil {
		t.Fatal(err)
	}
	e.wait(op.Name())
	if _, err := arc.GetTrigger(ctx, &eventarcpb.GetTriggerRequest{Name: trigger}); status.Code(err) != codes.NotFound {
		t.Fatalf("trigger survived deletion: %v", err)
	}
}

// The console's Invoke posts a Pub/Sub push to the event path. With Eventarc
// owning the trigger, that push still runs the function, while a push from any
// other subscription is acknowledged without running it.
func TestConsoleInvokeOfManagedTrigger(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	server := httptest.NewUnstartedServer(nil)
	arc, err := eventarc.Open(e.svc.stateDir, eventarc.Options{
		BaseURL: "http://" + server.Listener.Addr().String(), Function: e.svc.DeliverEvent,
		Events: events.Plumbing{PubSub: e.ps},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer arc.Close()
	if server.Config.Handler, err = arc.Handler(); err != nil {
		t.Fatal(err)
	}
	server.Start()
	defer server.Close()
	e.svc.SetEventarc(arc)

	if _, err := e.ps.CreateTopic(ctx, &pubsubpb.Topic{Name: "projects/my-project/topics/orders"}); err != nil {
		t.Fatal(err)
	}
	f := httpFunction(e.upload(map[string]string{"index.js": "x"}))
	f.EventTrigger = &functionspb.EventTrigger{EventType: pubsubEvent, PubsubTopic: "projects/my-project/topics/orders"}
	if e.deploy("on-order", f).GetEventTrigger().GetTrigger() == "" {
		t.Fatal("no Eventarc trigger")
	}

	push := func(subscription, id string) {
		t.Helper()
		body := `{"message":{"data":"eA==","messageId":"` + id + `","publishTime":"2026-12-03T12:00:00Z"},"subscription":"projects/my-project/subscriptions/` + subscription + `"}`
		res, err := http.Post(e.srv.URL+eventPath+parent+"/functions/on-order", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusNoContent {
			t.Errorf("push from %s: %d, want 204", subscription, res.StatusCode)
		}
	}
	push("stale", "from-stale")
	push("gcp-local-console", "from-console")
	// Events arrive in order, so the first one shows whether the stale push ran.
	if ev := receive(t, e.rt.Events); ev.Headers["Ce-Id"] != "from-console" {
		t.Fatalf("first event: %+v, want the console's", ev)
	}
}
