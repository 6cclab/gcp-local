package firestore

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/googleapis/google-cloudevents-go/cloud/firestoredata"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestEventType(t *testing.T) {
	for in, want := range map[string]bool{
		"google.cloud.firestore.document.v1.created":                     true,
		"google.cloud.firestore.document.v1.updated":                     true,
		"google.cloud.firestore.document.v1.deleted":                     true,
		"google.cloud.firestore.document.v1.written":                     true,
		"google.cloud.firestore.document.v1.written.withAuthContext":     true,
		"google.cloud.firestore.document.v1.created.withAuthContext":     true,
		"google.cloud.firestore.document.v1.renamed":                     false,
		"google.cloud.firestore.document.v1.":                            false,
		"google.cloud.storage.object.v1.finalized":                       false,
		"google.cloud.firestore.document.v1.written.withAuthContext.foo": false,
	} {
		if got := EventType(in); got != want {
			t.Errorf("EventType(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestNewTrigger(t *testing.T) {
	const written = "google.cloud.firestore.document.v1.written"
	db := Filter{"database", "(default)", ""}
	pattern := func(v string) Filter { return Filter{"document", v, "match-path-pattern"} }
	tests := map[string]struct {
		filters []Filter
		want    Trigger
		err     string // part of the error message; empty means none
	}{
		"exact document": {[]Filter{db, {"document", "users/alice", ""}},
			Trigger{EventType: written, Database: "(default)", Document: "users/alice"}, ""},
		"wildcard": {[]Filter{db, pattern("users/{userId}")},
			Trigger{EventType: written, Database: "(default)", Document: "users/{userId}", Pattern: true}, ""},
		"star and double star": {[]Filter{db, pattern("users/*/posts/**")},
			Trigger{EventType: written, Database: "(default)", Document: "users/*/posts/**", Pattern: true}, ""},
		"wildcard with a multi-segment capture": {[]Filter{db, pattern("users/{path=**}")},
			Trigger{EventType: written, Database: "(default)", Document: "users/{path=**}", Pattern: true}, ""},
		"namespace": {[]Filter{db, {"namespace", "tenant", ""}, pattern("users/{id}")},
			Trigger{EventType: written, Database: "(default)", Namespace: "tenant", Document: "users/{id}", Pattern: true}, ""},
		"no database":                   {[]Filter{pattern("users/{id}")}, Trigger{}, "needs the event filters database and document"},
		"no document":                   {[]Filter{db}, Trigger{}, "needs the event filters database and document"},
		"unknown filter":                {[]Filter{db, {"bucket", "b", ""}, pattern("users/{id}")}, Trigger{}, "not bucket"},
		"operator on database":          {[]Filter{{"database", "(default)", "match-path-pattern"}, pattern("users/{id}")}, Trigger{}, "not database"},
		"wildcard without the operator": {[]Filter{db, {"document", "users/{id}", ""}}, Trigger{}, "need the match-path-pattern operator"},
		"leading slash":                 {[]Filter{db, pattern("/users/{id}")}, Trigger{}, "without a leading, trailing or doubled slash"},
		"doubled slash":                 {[]Filter{db, pattern("users//x")}, Trigger{}, "without a leading, trailing or doubled slash"},
		"unclosed wildcard":             {[]Filter{db, pattern("users/{id")}, Trigger{}, "write a wildcard as"},
		"empty wildcard":                {[]Filter{db, pattern("users/{}")}, Trigger{}, "write a wildcard as"},
		"bad capture":                   {[]Filter{db, pattern("users/{id=x}")}, Trigger{}, "write a wildcard as"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := NewTrigger(written, tc.filters)
			if tc.err != "" {
				if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("error = %v, want InvalidArgument containing %q", err, tc.err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Errorf("got %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

func TestEventHeaders(t *testing.T) {
	in := http.Header{}
	in.Set("Ce-Source", "//firestore.googleapis.com/projects/projects/my-project/databases/(default)")
	in.Set("Ce-Document", "orders/o1")
	in.Set("Ce-Subject", "documents/orders/o1")
	in.Set("Ce-Datacontenttype", "application/protobuf")
	in.Set("User-Agent", "Google-HTTP-Java-Client")
	in.Set("Content-Type", "application/protobuf")
	got := EventHeaders(in)
	if got.Get("Ce-Source") != "//firestore.googleapis.com/projects/my-project/databases/(default)" {
		t.Errorf("ce-source: %q", got.Get("Ce-Source"))
	}
	if got.Get("Ce-Document") != "orders/o1" || got.Get("Ce-Subject") != "documents/orders/o1" || got.Get("Content-Type") != "application/protobuf" {
		t.Errorf("headers: %v", got)
	}
	if got.Get("Ce-Datacontenttype") != "" {
		t.Errorf("ce-datacontenttype was kept next to content-type: %v", got)
	}
	if got.Get("User-Agent") != "" {
		t.Errorf("a header that isn't a CloudEvent's was kept: %v", got)
	}
	// A source that's already right stays.
	in.Set("Ce-Source", "//firestore.googleapis.com/projects/my-project/databases/(default)")
	if got := EventHeaders(in).Get("Ce-Source"); got != "//firestore.googleapis.com/projects/my-project/databases/(default)" {
		t.Errorf("ce-source: %q", got)
	}
}

func TestEventBody(t *testing.T) {
	data := []byte("\x0a\x05alice")
	if got := EventBody([]byte(base64.StdEncoding.EncodeToString(data) + "\n")); string(got) != string(data) {
		t.Errorf("base64: %q", got)
	}
	if got := EventBody(data); string(got) != string(data) {
		t.Errorf("raw: %q", got)
	}
}

func str(s string) *firestoredata.Value {
	return &firestoredata.Value{ValueType: &firestoredata.Value_StringValue{StringValue: s}}
}

func num(n int64) *firestoredata.Value {
	return &firestoredata.Value{ValueType: &firestoredata.Value_IntegerValue{IntegerValue: n}}
}

func obj(f fields) *firestoredata.Value {
	return &firestoredata.Value{ValueType: &firestoredata.Value_MapValue{MapValue: &firestoredata.MapValue{Fields: f}}}
}

func arr(v ...*firestoredata.Value) *firestoredata.Value {
	return &firestoredata.Value{ValueType: &firestoredata.Value_ArrayValue{ArrayValue: &firestoredata.ArrayValue{Values: v}}}
}

type fields = map[string]*firestoredata.Value

func TestChangedFields(t *testing.T) {
	tests := map[string]struct {
		old, now fields
		want     string // the paths, comma-separated
	}{
		"nothing changed":      {fields{"a": num(1)}, fields{"a": num(1)}, ""},
		"a changed field":      {fields{"a": num(1), "b": num(2)}, fields{"a": num(1), "b": num(3)}, "b"},
		"an added field":       {fields{"a": num(1)}, fields{"a": num(1), "z": str("x")}, "z"},
		"a removed field":      {fields{"a": num(1), "z": str("x")}, fields{"a": num(1)}, "z"},
		"several, sorted":      {fields{"c": num(1), "a": num(1)}, fields{"c": num(2), "a": num(2), "b": num(2)}, "a,b,c"},
		"a type change":        {fields{"a": num(1)}, fields{"a": str("1")}, "a"},
		"inside a map":         {fields{"m": obj(fields{"x": num(1), "y": num(1)})}, fields{"m": obj(fields{"x": num(1), "y": num(2)})}, "m.y"},
		"a map that appears":   {fields{}, fields{"m": obj(fields{"x": num(1)})}, "m"},
		"a map becomes a leaf": {fields{"m": obj(fields{"x": num(1)})}, fields{"m": num(1)}, "m"},
		"an array is a leaf":   {fields{"l": arr(num(1), num(2))}, fields{"l": arr(num(1), num(3))}, "l"},
		"an equal array":       {fields{"l": arr(num(1))}, fields{"l": arr(num(1))}, ""},
		"quoted names":         {fields{"a b": num(1), "c`d": num(1)}, fields{"a b": num(2), "c`d": num(2)}, "`a b`,`c\\`d`"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := strings.Join(ChangedFields(&firestoredata.Document{Fields: tc.old}, &firestoredata.Document{Fields: tc.now}), ",")
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// EventBody lists what an update changed, since the emulator doesn't, and
// leaves other events as they are.
func TestEventBodyUpdateMask(t *testing.T) {
	doc := func(f fields) *firestoredata.Document {
		return &firestoredata.Document{Name: "projects/p/databases/(default)/documents/a/b", Fields: f}
	}
	encode := func(d *firestoredata.DocumentEventData) []byte {
		b, err := proto.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	decode := func(b []byte) *firestoredata.DocumentEventData {
		var d firestoredata.DocumentEventData
		if err := proto.Unmarshal(b, &d); err != nil {
			t.Fatal(err)
		}
		return &d
	}
	update := &firestoredata.DocumentEventData{OldValue: doc(fields{"a": num(1), "b": num(1)}), Value: doc(fields{"a": num(1), "b": num(2)})}
	for name, raw := range map[string][]byte{"raw": encode(update), "base64": []byte(base64.StdEncoding.EncodeToString(encode(update)))} {
		got := decode(EventBody(raw))
		if p := got.UpdateMask.GetFieldPaths(); len(p) != 1 || p[0] != "b" || got.Value.Fields["b"].GetIntegerValue() != 2 || got.OldValue.Fields["b"].GetIntegerValue() != 1 {
			t.Errorf("%s update: %v", name, got)
		}
	}
	// A mask that's there stays; creates and deletes have none.
	masked := &firestoredata.DocumentEventData{OldValue: update.OldValue, Value: update.Value, UpdateMask: &firestoredata.DocumentMask{FieldPaths: []string{"x"}}}
	if p := decode(EventBody(encode(masked))).UpdateMask.GetFieldPaths(); len(p) != 1 || p[0] != "x" {
		t.Errorf("a given mask: %v", p)
	}
	for name, d := range map[string]*firestoredata.DocumentEventData{
		"create": {Value: update.Value}, "delete": {OldValue: update.OldValue},
	} {
		if got := decode(EventBody(encode(d))); got.UpdateMask != nil {
			t.Errorf("%s got a mask: %v", name, got)
		}
	}
}

// waitLog stands in for the clock: each retry delay is sent to ch and ends
// at once.
type waitLog struct{ ch chan time.Duration }

func newWaitLog() *waitLog { return &waitLog{ch: make(chan time.Duration, 1000)} }

func (w *waitLog) wait(d time.Duration) <-chan time.Time {
	select {
	case w.ch <- d:
	default: // a runaway retry loop must not hang the test
	}
	c := make(chan time.Time, 1)
	c <- time.Time{}
	return c
}

// delays returns the delays asked for so far.
func (w *waitLog) delays() []time.Duration {
	var out []time.Duration
	for {
		select {
		case d := <-w.ch:
			out = append(out, d)
		default:
			return out
		}
	}
}

// deliveriesDone waits until every delivery has finished on its own, with
// no retry left; the deadline only catches one that never does.
func (e *env) deliveriesDone(t *testing.T) {
	t.Helper()
	done := make(chan struct{})
	go func() { e.svc.deliveries.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Minute): // backstop
		t.Fatal("a delivery never finished")
	}
}

// emit does what the emulator does for a document change: posts a CloudEvent,
// with base64 data, to the Firestore port.
func emit(t *testing.T, e *env, project, id, doc string, data []byte) {
	t.Helper()
	req, _ := http.NewRequest("POST", e.srv.URL+EventPathPrefix+project+"/triggers/"+id, strings.NewReader(base64.StdEncoding.EncodeToString(data)))
	req.Header.Set("Content-Type", "application/protobuf")
	req.Header.Set("Ce-Type", "google.cloud.firestore.document.v1.created")
	req.Header.Set("Ce-Source", "//firestore.googleapis.com/projects/projects/"+project+"/databases/(default)")
	req.Header.Set("Ce-Subject", "documents/"+doc)
	req.Header.Set("Ce-Document", doc)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("the emulator's post was answered %d, want 204", res.StatusCode)
	}
}

// target is where a trigger's events go: it answers each request with the
// next of answers (the last repeats) and records what it got.
type target struct {
	*httptest.Server
	got   chan *delivered
	calls atomic.Int32
}

type delivered struct {
	header http.Header
	body   string
}

func newTarget(t *testing.T, answers ...int) *target {
	tg := &target{got: make(chan *delivered, 100)}
	tg.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		n := int(tg.calls.Add(1))
		select {
		case tg.got <- &delivered{r.Header, string(b)}:
		default: // nobody's reading: a runaway retry loop must not hang the test
		}
		w.WriteHeader(answers[min(n, len(answers))-1])
	}))
	t.Cleanup(tg.Close)
	return tg
}

// next waits for the target's next request; the deadline only catches an
// event that never comes.
func (tg *target) next(t *testing.T) *delivered {
	t.Helper()
	select {
	case d := <-tg.got:
		return d
	case <-time.After(time.Minute): // backstop
		t.Fatal("the event never reached its target")
		return nil
	}
}

const written = "google.cloud.firestore.document.v1.written"

// An event from the emulator reaches the trigger's target as Eventarc sends
// it; an event for a trigger that's gone reaches nothing.
func TestEventDelivered(t *testing.T) {
	e := open(t, t.TempDir())
	tg := newTarget(t, 204)
	trig := Trigger{EventType: written, Database: "(default)", Document: "orders/{id}", Pattern: true, Target: tg.URL + "/fn"}
	if err := e.svc.SetTrigger("my-project", "europe-west1-on-order-ab12", trig); err != nil {
		t.Fatal(err)
	}
	data := []byte("\x0a\x05order")
	emit(t, e, "my-project", "europe-west1-on-order-ab12", "orders/o1", data)
	d := tg.next(t)
	if d.body != string(data) || d.header.Get("Content-Type") != "application/protobuf" ||
		d.header.Get("Ce-Source") != "//firestore.googleapis.com/projects/my-project/databases/(default)" ||
		d.header.Get("Ce-Document") != "orders/o1" || d.header.Get("Ce-Subject") != "documents/orders/o1" {
		t.Errorf("delivered: %q %v", d.body, d.header)
	}

	e.svc.RemoveTrigger("my-project", "europe-west1-on-order-ab12")
	emit(t, e, "my-project", "europe-west1-on-order-ab12", "orders/o2", data)
	emit(t, e, "my-project", "never-set", "orders/o3", data)
	e.close() // waits for deliveries in flight
	if n := tg.calls.Load(); n != 1 {
		t.Errorf("the target was called %d times, want 1", n)
	}
}

// A trigger that retries tries again, with Eventarc's backoff, until the
// target answers 2xx; one that doesn't retry drops the event.
func TestEventRetry(t *testing.T) {
	e := open(t, t.TempDir())
	trig := func(tg *target, retry bool) Trigger {
		return Trigger{EventType: written, Database: "(default)", Document: "orders/{id}", Pattern: true, Target: tg.URL, Retry: retry}
	}
	flaky := newTarget(t, 500, 503, 200)
	if err := e.svc.SetTrigger("my-project", "retries", trig(flaky, true)); err != nil {
		t.Fatal(err)
	}
	once := newTarget(t, 500)
	if err := e.svc.SetTrigger("my-project", "once", trig(once, false)); err != nil {
		t.Fatal(err)
	}

	emit(t, e, "my-project", "once", "orders/o1", []byte("a"))
	once.next(t)
	emit(t, e, "my-project", "retries", "orders/o1", []byte("b"))
	for i := 0; i < 3; i++ {
		if d := flaky.next(t); d.body != "b" {
			t.Errorf("attempt %d body: %q", i+1, d.body)
		}
	}
	e.deliveriesDone(t)
	if n := once.calls.Load(); n != 1 {
		t.Errorf("a trigger without retries was tried %d times, want 1", n)
	}
	if n := flaky.calls.Load(); n != 3 {
		t.Errorf("a retrying trigger was tried %d times, want 3 (two failures, then success)", n)
	}
	if got := e.waits.delays(); len(got) != 2 || got[0] != 10*time.Second || got[1] != 20*time.Second {
		t.Errorf("backoff: %v, want [10s 20s]", got)
	}
}

// A target that can't be reached counts as a failure too, and retries stop
// when the service does.
func TestEventRetryUnreachable(t *testing.T) {
	e := open(t, t.TempDir())
	tg := newTarget(t, 204)
	url := tg.URL
	tg.Close()
	trig := Trigger{EventType: written, Database: "(default)", Document: "orders/{id}", Pattern: true, Target: url, Retry: true}
	if err := e.svc.SetTrigger("my-project", "gone", trig); err != nil {
		t.Fatal(err)
	}
	emit(t, e, "my-project", "gone", "orders/o1", nil)
	for i := 0; i < 3; i++ {
		select {
		case <-e.waits.ch:
		case <-time.After(time.Minute): // backstop
			t.Fatalf("an unreachable target was retried %d times, want at least 3", i)
		}
	}
	e.close()
}
