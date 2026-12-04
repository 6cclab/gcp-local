package eventarc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	eventarc "cloud.google.com/go/eventarc/apiv1"
	"cloud.google.com/go/eventarc/apiv1/eventarcpb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"local-stack/pkg/events"
	"local-stack/pkg/pubsub"
	"local-stack/pkg/storage"
)

const loc = "projects/my-project/locations/europe-west1"

// received is a CloudEvent a destination got.
type received struct {
	path   string
	header http.Header
	body   []byte
}

// fakeRun is Cloud Run with one service, served by an httptest server that
// records what it gets and answers with the codes queued.
type fakeRun struct {
	srv   *httptest.Server
	got   chan received
	mu    sync.Mutex
	codes []int
}

func newFakeRun(t *testing.T) *fakeRun {
	f := &fakeRun{got: make(chan received, 100)}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		code := 200
		if len(f.codes) > 0 {
			code, f.codes = f.codes[0], f.codes[1:]
		}
		f.mu.Unlock()
		w.WriteHeader(code)
		f.got <- received{r.URL.Path, r.Header.Clone(), b}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeRun) GetService(_ context.Context, r *runpb.GetServiceRequest) (*runpb.Service, error) {
	if r.Name != loc+"/services/processor" {
		return nil, status.Error(codes.NotFound, "no such service")
	}
	return &runpb.Service{Name: r.Name, Uri: f.srv.URL + "/my-project/europe-west1/processor"}, nil
}

func (f *fakeRun) next(t *testing.T) received {
	t.Helper()
	select {
	case r := <-f.got:
		return r
	case <-time.After(30 * time.Second): // backstop
		t.Fatal("no event delivered")
		return received{}
	}
}

type env struct {
	t      *testing.T
	ctx    context.Context
	ps     *pubsub.Service
	st     *storage.Service
	stSrv  *httptest.Server
	run    *fakeRun
	svc    *Service
	client *eventarc.Client
}

func newEnv(t *testing.T) *env {
	dir := t.TempDir()
	e := &env{t: t, ctx: context.Background(), run: newFakeRun(t)}
	var err error
	if e.st, err = storage.Open(dir, nil); err != nil {
		t.Fatal(err)
	}
	e.stSrv = httptest.NewServer(e.st.Handler())
	if e.ps, err = pubsub.Open(dir, nil); err != nil { // real clock: push delivery is part of the flow
		t.Fatal(err)
	}
	e.st.SetNotifier(e.ps, e.stSrv.URL)
	srv := httptest.NewUnstartedServer(nil)
	if e.svc, err = Open(dir, Options{BaseURL: "http://" + srv.Listener.Addr().String(), Events: events.Plumbing{PubSub: e.ps, Storage: e.st}, Run: e.run,
		Now: func() time.Time { return time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC) }}); err != nil {
		t.Fatal(err)
	}
	h, err := e.svc.Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv.Config.Handler = h
	srv.Start()
	if e.client, err = eventarc.NewRESTClient(e.ctx, option.WithEndpoint(srv.URL), option.WithoutAuthentication()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		e.client.Close()
		srv.Close()
		e.svc.Close()
		e.ps.Close()
		e.stSrv.Close()
		e.st.Close()
	})
	return e
}

func (e *env) create(id string, tr *eventarcpb.Trigger) *eventarcpb.Trigger {
	e.t.Helper()
	op, err := e.client.CreateTrigger(e.ctx, &eventarcpb.CreateTriggerRequest{Parent: loc, TriggerId: id, Trigger: tr})
	if err != nil {
		e.t.Fatal(err)
	}
	got, err := op.Wait(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

func toRun(path string) *eventarcpb.Destination {
	return &eventarcpb.Destination{Descriptor_: &eventarcpb.Destination_CloudRun{CloudRun: &eventarcpb.CloudRun{Service: "processor", Path: path}}}
}

func typeFilter(t string) *eventarcpb.EventFilter {
	return &eventarcpb.EventFilter{Attribute: "type", Value: t}
}

func TestPubSubToCloudRun(t *testing.T) {
	e := newEnv(t)
	if _, err := e.ps.CreateTopic(e.ctx, &pubsubpb.Topic{Name: "projects/my-project/topics/orders"}); err != nil {
		t.Fatal(err)
	}
	tr := e.create("orders", &eventarcpb.Trigger{
		EventFilters:   []*eventarcpb.EventFilter{typeFilter(events.PubSubPublished)},
		Destination:    toRun("/events"),
		ServiceAccount: "events@my-project.iam.gserviceaccount.com",
		Transport:      &eventarcpb.Transport{Intermediary: &eventarcpb.Transport_Pubsub{Pubsub: &eventarcpb.Pubsub{Topic: "projects/my-project/topics/orders"}}},
	})
	sub := tr.GetTransport().GetPubsub().GetSubscription()
	if tr.GetDestination().GetCloudRun().Region != "europe-west1" || !strings.HasPrefix(sub, "projects/my-project/subscriptions/eventarc-europe-west1-orders-") || tr.Uid == "" {
		t.Fatalf("created: %v", tr)
	}

	pub, err := e.ps.Publish(e.ctx, &pubsubpb.PublishRequest{Topic: "projects/my-project/topics/orders", Messages: []*pubsubpb.PubsubMessage{{Data: []byte("order-1")}}})
	if err != nil {
		t.Fatal(err)
	}
	got := e.run.next(t)
	var push struct{ Message struct{ Data []byte } }
	json.Unmarshal(got.body, &push)
	if got.path != "/my-project/europe-west1/processor/events" || got.header.Get("Ce-Type") != events.PubSubPublished ||
		got.header.Get("Ce-Id") != pub.MessageIds[0] || got.header.Get("Ce-Source") != "//pubsub.googleapis.com/projects/my-project/topics/orders" ||
		string(push.Message.Data) != "order-1" || !strings.HasPrefix(got.header.Get("Authorization"), "Bearer ") || got.header.Get("Ce-Location") != "europe-west1" {
		t.Errorf("event: %s %v %s", got.path, got.header, got.body)
	}
	// The token is for the trigger's service account.
	claims := strings.Split(strings.TrimPrefix(got.header.Get("Authorization"), "Bearer "), ".")[1]
	raw, _ := base64.RawURLEncoding.DecodeString(claims)
	if !strings.Contains(string(raw), "events@my-project.iam.gserviceaccount.com") {
		t.Errorf("token claims: %s", raw)
	}

	// Deleting the trigger removes its subscription, not the user's topic.
	op, err := e.client.DeleteTrigger(e.ctx, &eventarcpb.DeleteTriggerRequest{Name: tr.Name})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(e.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ps.GetSubscription(e.ctx, &pubsubpb.GetSubscriptionRequest{Subscription: sub}); status.Code(err) != codes.NotFound {
		t.Errorf("subscription after delete: %v", err)
	}
	if _, err := e.ps.GetTopic(e.ctx, &pubsubpb.GetTopicRequest{Topic: "projects/my-project/topics/orders"}); err != nil {
		t.Errorf("the user's topic was deleted: %v", err)
	}
}

func TestStorageAndOwnTopic(t *testing.T) {
	e := newEnv(t)
	if err := e.st.EnsureBucket("my-project", "uploads", "EU"); err != nil {
		t.Fatal(err)
	}
	tr := e.create("uploads", &eventarcpb.Trigger{
		EventFilters: []*eventarcpb.EventFilter{typeFilter("google.cloud.storage.object.v1.finalized"), {Attribute: "bucket", Value: "uploads"}},
		Destination:  toRun(""),
		RetryPolicy:  &eventarcpb.Trigger_RetryPolicy{MaxAttempts: 1},
	})
	if !strings.HasPrefix(tr.GetTransport().GetPubsub().GetTopic(), "projects/my-project/topics/eventarc-europe-west1-uploads-") ||
		!strings.HasSuffix(tr.ServiceAccount, "-compute@developer.gserviceaccount.com") {
		t.Fatalf("created: %v", tr)
	}
	res, err := http.Post(e.stSrv.URL+"/upload/storage/v1/b/uploads/o?uploadType=media&name=in/a.txt", "text/plain", strings.NewReader("hello"))
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("upload: %v %v", res, err)
	}
	got := e.run.next(t)
	var obj struct{ Name, Bucket string }
	json.Unmarshal(got.body, &obj)
	if got.path != "/my-project/europe-west1/processor" || got.header.Get("Ce-Type") != "google.cloud.storage.object.v1.finalized" ||
		got.header.Get("Ce-Subject") != "objects/in/a.txt" || obj.Name != "in/a.txt" || obj.Bucket != "uploads" {
		t.Errorf("event: %s %v %s", got.path, got.header, got.body)
	}
	// A Pub/Sub trigger without a topic gets one, as Eventarc makes it; an
	// update to the destination keeps it.
	own := e.create("own-topic", &eventarcpb.Trigger{EventFilters: []*eventarcpb.EventFilter{typeFilter(events.PubSubPublished)}, Destination: toRun("/a")})
	topic := own.GetTransport().GetPubsub().GetTopic()
	op, err := e.client.UpdateTrigger(e.ctx, &eventarcpb.UpdateTriggerRequest{Trigger: &eventarcpb.Trigger{Name: own.Name, Destination: toRun("/b")},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"destination"}}})
	if err != nil {
		t.Fatal(err)
	}
	upd, err := op.Wait(e.ctx)
	if err != nil || upd.GetTransport().GetPubsub().GetTopic() != topic || upd.GetDestination().GetCloudRun().Path != "/b" {
		t.Fatalf("update: %v %v", upd, err)
	}
	e.ps.Publish(e.ctx, &pubsubpb.PublishRequest{Topic: topic, Messages: []*pubsubpb.PubsubMessage{{Data: []byte("x")}}})
	if got := e.run.next(t); got.path != "/my-project/europe-west1/processor/b" {
		t.Errorf("after the update: %s", got.path)
	}
	// Deleting it removes the topic it made.
	dop, _ := e.client.DeleteTrigger(e.ctx, &eventarcpb.DeleteTriggerRequest{Name: own.Name})
	dop.Wait(e.ctx)
	if _, err := e.ps.GetTopic(e.ctx, &pubsubpb.GetTopicRequest{Topic: topic}); status.Code(err) != codes.NotFound {
		t.Errorf("Eventarc's topic after delete: %v", err)
	}
}

// A failed delivery is answered with an error, so Pub/Sub redelivers it;
// with one attempt allowed, it's acknowledged anyway.
func TestDeliveryStatus(t *testing.T) {
	e := newEnv(t)
	if _, err := e.ps.CreateTopic(e.ctx, &pubsubpb.Topic{Name: "projects/my-project/topics/orders"}); err != nil {
		t.Fatal(err)
	}
	pubsubTo := &eventarcpb.Transport{Intermediary: &eventarcpb.Transport_Pubsub{Pubsub: &eventarcpb.Pubsub{Topic: "projects/my-project/topics/orders"}}}
	retrying := e.create("retrying", &eventarcpb.Trigger{EventFilters: []*eventarcpb.EventFilter{typeFilter(events.PubSubPublished)}, Destination: toRun(""), Transport: pubsubTo})
	once := e.create("once", &eventarcpb.Trigger{EventFilters: []*eventarcpb.EventFilter{typeFilter(events.PubSubPublished)}, Destination: toRun(""), Transport: pubsubTo,
		RetryPolicy: &eventarcpb.Trigger_RetryPolicy{MaxAttempts: 1}})
	h, _ := e.svc.Handler()
	// A storage trigger ignores other kinds of change.
	if err := e.st.EnsureBucket("my-project", "uploads", "EU"); err != nil {
		t.Fatal(err)
	}
	finalize := e.create("finalize", &eventarcpb.Trigger{EventFilters: []*eventarcpb.EventFilter{typeFilter("google.cloud.storage.object.v1.finalized"),
		{Attribute: "bucket", Value: "uploads"}}, Destination: toRun("")})
	deleted := `{"message":{"data":"e30=","messageId":"8","attributes":{"eventType":"OBJECT_DELETE","bucketId":"uploads","objectId":"a"}}}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, pushPath+finalize.Name, strings.NewReader(deleted)))
	select {
	case got := <-e.run.got:
		t.Errorf("a finalize trigger delivered %s", got.header.Get("Ce-Type"))
	default:
		if rec.Code != http.StatusNoContent {
			t.Errorf("other event: %d", rec.Code)
		}
	}
	push := `{"message":{"data":"eA==","messageId":"9","publishTime":"2026-12-03T12:00:00Z"},"subscription":"s"}`
	for _, c := range []struct {
		trigger string
		answer  int
		want    int
	}{
		{retrying.Name, 500, http.StatusBadGateway},
		{retrying.Name, 200, http.StatusNoContent},
		{once.Name, 500, http.StatusNoContent},
		{loc + "/triggers/gone", 0, http.StatusNoContent}, // acknowledged, so Pub/Sub stops
	} {
		e.run.mu.Lock()
		e.run.codes = []int{c.answer}
		e.run.mu.Unlock()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, pushPath+c.trigger, strings.NewReader(push)))
		if rec.Code != c.want {
			t.Errorf("%s answering %d: %d, want %d", c.trigger, c.answer, rec.Code, c.want)
		}
		if c.answer != 0 {
			e.run.next(t)
		}
	}
	// A destination that can't be reached is retried too.
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	unreachable := e.create("unreachable", &eventarcpb.Trigger{EventFilters: []*eventarcpb.EventFilter{typeFilter(events.PubSubPublished)}, Transport: pubsubTo,
		Destination: &eventarcpb.Destination{Descriptor_: &eventarcpb.Destination_HttpEndpoint{HttpEndpoint: &eventarcpb.HttpEndpoint{Uri: closed.URL + "/hook"}}}})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, pushPath+unreachable.Name, strings.NewReader(push)))
	if rec.Code != http.StatusBadGateway {
		t.Errorf("unreachable destination: %d", rec.Code)
	}
	// The dashboard shows what each trigger delivered.
	got := map[string]string{}
	for _, sum := range e.svc.Summaries("my-project") {
		got[sum.ID] = sum.LastEvent
	}
	if got["retrying"] != "2 events; last at 12:00:00, answered 200" || got["unreachable"] != "1 event; last at 12:00:00, couldn't reach it" || got["finalize"] != "" {
		t.Errorf("summaries: %q", got)
	}
}

func TestRejected(t *testing.T) {
	e := newEnv(t)
	for _, c := range []struct {
		name string
		tr   *eventarcpb.Trigger
		code codes.Code
	}{
		{"no type", &eventarcpb.Trigger{Destination: toRun("")}, codes.InvalidArgument},
		{"audit logs", &eventarcpb.Trigger{EventFilters: []*eventarcpb.EventFilter{typeFilter("google.cloud.audit.log.v1.written")}, Destination: toRun("")}, codes.Unimplemented},
		{"storage without bucket", &eventarcpb.Trigger{EventFilters: []*eventarcpb.EventFilter{typeFilter("google.cloud.storage.object.v1.finalized")}, Destination: toRun("")}, codes.InvalidArgument},
		{"missing service", &eventarcpb.Trigger{EventFilters: []*eventarcpb.EventFilter{typeFilter(events.PubSubPublished)},
			Destination: &eventarcpb.Destination{Descriptor_: &eventarcpb.Destination_CloudRun{CloudRun: &eventarcpb.CloudRun{Service: "nope"}}}}, codes.InvalidArgument},
		{"workflow", &eventarcpb.Trigger{EventFilters: []*eventarcpb.EventFilter{typeFilter(events.PubSubPublished)},
			Destination: &eventarcpb.Destination{Descriptor_: &eventarcpb.Destination_Workflow{Workflow: "w"}}}, codes.Unimplemented},
		{"operator", &eventarcpb.Trigger{EventFilters: []*eventarcpb.EventFilter{typeFilter(events.PubSubPublished), {Attribute: "x", Value: "y*", Operator: "match-path-pattern"}}, Destination: toRun("")}, codes.Unimplemented},
	} {
		if _, err := e.client.CreateTrigger(e.ctx, &eventarcpb.CreateTriggerRequest{Parent: loc, TriggerId: "t", Trigger: c.tr}); status.Code(err) != c.code {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	if p, err := e.client.GetProvider(e.ctx, &eventarcpb.GetProviderRequest{Name: loc + "/providers/storage.googleapis.com"}); err != nil || len(p.EventTypes) != 4 {
		t.Errorf("provider: %v %v", p, err)
	}
}
