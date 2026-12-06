package functions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cloud.google.com/go/eventarc/apiv1/eventarcpb"
	"cloud.google.com/go/functions/apiv2/functionspb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gcp-local/pkg/gcp/eventarc"
	"gcp-local/pkg/gcp/run"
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
