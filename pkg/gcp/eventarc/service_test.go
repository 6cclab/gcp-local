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
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/gcp/events"
	"github.com/6cclab/stackyard/pkg/gcp/firestore"
	"github.com/6cclab/stackyard/pkg/gcp/pubsub"
	"github.com/6cclab/stackyard/pkg/gcp/storage"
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

// fakeFirestore records the triggers Eventarc sets up in Firestore.
type fakeFirestore struct {
	mu       sync.Mutex
	triggers map[string]firestore.Trigger // by project/ID
}

func (f *fakeFirestore) SetTrigger(project, id string, t firestore.Trigger) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.triggers[project+"/"+id] = t
	return nil
}

func (f *fakeFirestore) RemoveTrigger(project, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.triggers, project+"/"+id)
	return nil
}

// all returns the registered triggers by ID.
func (f *fakeFirestore) all() map[string]firestore.Trigger {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]firestore.Trigger{}
	for k, v := range f.triggers {
		out[strings.TrimPrefix(k, "my-project/")] = v
	}
	return out
}

type env struct {
	t      *testing.T
	fs     *fakeFirestore
	base   string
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
	e := &env{t: t, ctx: context.Background(), run: newFakeRun(t), fs: &fakeFirestore{triggers: map[string]firestore.Trigger{}}}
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
	e.base = "http://" + srv.Listener.Addr().String()
	if e.svc, err = Open(dir, Options{BaseURL: e.base, Events: events.Plumbing{PubSub: e.ps, Storage: e.st}, Run: e.run, Firestore: e.fs,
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
	// The console shows what each trigger delivered.
	got := map[string]string{}
	for _, sum := range e.svc.Summaries("my-project") {
		got[sum.ID] = sum.LastEvent
	}
	if got["retrying"] != "2 events; last at 12:00:00, answered 200" || got["unreachable"] != "1 event; last at 12:00:00, couldn't reach it" || got["finalize"] != "" {
		t.Errorf("summaries: %q", got)
	}
}

func documentFilters(document string) []*eventarcpb.EventFilter {
	return []*eventarcpb.EventFilter{typeFilter("google.cloud.firestore.document.v1.written"),
		{Attribute: "database", Value: "(default)"}, {Attribute: "namespace", Value: "(default)"},
		{Attribute: "document", Value: document, Operator: "match-path-pattern"}}
}

// A Firestore trigger is registered with Firestore, which posts its events
// to the Eventarc port; they reach the destination as Eventarc sends them.
func TestFirestoreTrigger(t *testing.T) {
	e := newEnv(t)
	h, _ := e.svc.Handler()
	tr := e.create("on-user", &eventarcpb.Trigger{EventFilters: documentFilters("users/{userId}"), Destination: toRun("/hook")})
	if tr.EventDataContentType != "application/protobuf" || tr.Transport != nil {
		t.Errorf("trigger: %v", tr)
	}
	reg := e.fs.all()
	if len(reg) != 1 {
		t.Fatalf("registered: %v", reg)
	}
	var id string
	for k, ft := range reg {
		id = k
		want := firestore.Trigger{EventType: "google.cloud.firestore.document.v1.written", Database: "(default)", Namespace: "(default)",
			Document: "users/{userId}", Pattern: true, Target: e.base + firestorePath + tr.Name, Retry: true}
		if !strings.HasPrefix(k, "eventarc-europe-west1-on-user-") || ft != want {
			t.Errorf("registered %s: %+v, want %+v", k, ft, want)
		}
	}

	// What Firestore posts: the event's headers and its protobuf data.
	post := func(name string) int {
		req := httptest.NewRequest(http.MethodPost, firestorePath+name, strings.NewReader("\x0a\x05alice"))
		req.Header.Set("Ce-Type", "google.cloud.firestore.document.v1.written")
		req.Header.Set("Ce-Document", "users/alice")
		req.Header.Set("Ce-Subject", "documents/users/alice")
		req.Header.Set("Ce-Source", "//firestore.googleapis.com/projects/my-project/databases/(default)")
		req.Header.Set("Content-Type", "application/protobuf")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := post(tr.Name); code != http.StatusNoContent {
		t.Fatalf("event: %d", code)
	}
	got := e.run.next(t)
	if got.path != "/my-project/europe-west1/processor/hook" || string(got.body) != "\x0a\x05alice" || got.header.Get("Content-Type") != "application/protobuf" ||
		got.header.Get("Ce-Document") != "users/alice" || got.header.Get("Ce-Subject") != "documents/users/alice" || got.header.Get("Ce-Location") != "europe-west1" ||
		got.header.Get("Ce-Type") != "google.cloud.firestore.document.v1.written" || !strings.HasPrefix(got.header.Get("Authorization"), "Bearer ") {
		t.Errorf("delivered: %s %q %v", got.path, got.body, got.header)
	}

	// A failure is answered with an error, so Firestore retries; an event for
	// a trigger that's gone is acknowledged.
	e.run.mu.Lock()
	e.run.codes = []int{500}
	e.run.mu.Unlock()
	if code := post(tr.Name); code != http.StatusBadGateway {
		t.Errorf("failed delivery: %d, want 502", code)
	}
	e.run.next(t)
	if code := post(loc + "/triggers/gone"); code != http.StatusNoContent {
		t.Errorf("event for a missing trigger: %d", code)
	}
	for _, sum := range e.svc.Summaries("my-project") {
		if sum.Source != "documents users/{userId}" || sum.LastEvent != "2 events; last at 12:00:00, answered 500" {
			t.Errorf("summary: %+v", sum)
		}
	}

	// Allowing one attempt replaces the registration with one that doesn't retry.
	upd := proto.Clone(tr).(*eventarcpb.Trigger)
	upd.RetryPolicy = &eventarcpb.Trigger_RetryPolicy{MaxAttempts: 1}
	op, err := e.client.UpdateTrigger(e.ctx, &eventarcpb.UpdateTriggerRequest{Trigger: upd, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"retry_policy"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(e.ctx); err != nil {
		t.Fatal(err)
	}
	reg = e.fs.all()
	if len(reg) != 1 {
		t.Fatalf("after the update: %v", reg)
	}
	for k, ft := range reg {
		if k == id || ft.Retry {
			t.Errorf("after the update: %s %+v", k, ft)
		}
	}
	// An update that changes nothing the emulator knows keeps the registration.
	before := e.fs.all()
	op, err = e.client.UpdateTrigger(e.ctx, &eventarcpb.UpdateTriggerRequest{Trigger: &eventarcpb.Trigger{Name: tr.Name, Destination: toRun("/other")},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"destination"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(e.ctx); err != nil {
		t.Fatal(err)
	}
	for k := range e.fs.all() {
		if _, ok := before[k]; !ok || len(e.fs.all()) != 1 {
			t.Errorf("a destination change replaced the registration: %v -> %v", before, e.fs.all())
		}
	}

	del, err := e.client.DeleteTrigger(e.ctx, &eventarcpb.DeleteTriggerRequest{Name: tr.Name})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := del.Wait(e.ctx); err != nil {
		t.Fatal(err)
	}
	if left := e.fs.all(); len(left) != 0 {
		t.Errorf("registrations left: %v", left)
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
		{"audit logs without required filters", &eventarcpb.Trigger{EventFilters: []*eventarcpb.EventFilter{typeFilter(auditWritten)}, Destination: toRun("")}, codes.InvalidArgument},
		{"storage without bucket", &eventarcpb.Trigger{EventFilters: []*eventarcpb.EventFilter{typeFilter("google.cloud.storage.object.v1.finalized")}, Destination: toRun("")}, codes.InvalidArgument},
		{"missing service", &eventarcpb.Trigger{EventFilters: []*eventarcpb.EventFilter{typeFilter(events.PubSubPublished)},
			Destination: &eventarcpb.Destination{Descriptor_: &eventarcpb.Destination_CloudRun{CloudRun: &eventarcpb.CloudRun{Service: "nope"}}}}, codes.InvalidArgument},
		{"workflow", &eventarcpb.Trigger{EventFilters: []*eventarcpb.EventFilter{typeFilter(events.PubSubPublished)},
			Destination: &eventarcpb.Destination{Descriptor_: &eventarcpb.Destination_Workflow{Workflow: "w"}}}, codes.InvalidArgument},
		{"firestore without a document", &eventarcpb.Trigger{EventFilters: []*eventarcpb.EventFilter{typeFilter("google.cloud.firestore.document.v1.created"),
			{Attribute: "database", Value: "(default)"}}, Destination: toRun("")}, codes.InvalidArgument},
		{"firestore wildcard without the operator", &eventarcpb.Trigger{EventFilters: []*eventarcpb.EventFilter{typeFilter("google.cloud.firestore.document.v1.created"),
			{Attribute: "database", Value: "(default)"}, {Attribute: "document", Value: "users/{id}"}}, Destination: toRun("")}, codes.InvalidArgument},
		{"firestore with a bucket", &eventarcpb.Trigger{EventFilters: append(documentFilters("users/{id}"), &eventarcpb.EventFilter{Attribute: "bucket", Value: "b"}), Destination: toRun("")}, codes.InvalidArgument},
		{"firestore as JSON", &eventarcpb.Trigger{EventFilters: documentFilters("users/{id}"), EventDataContentType: "application/json", Destination: toRun("")}, codes.InvalidArgument},
		{"operator on the type", &eventarcpb.Trigger{EventFilters: []*eventarcpb.EventFilter{{Attribute: "type", Value: events.PubSubPublished, Operator: "match-path-pattern"}}, Destination: toRun("")}, codes.Unimplemented},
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
