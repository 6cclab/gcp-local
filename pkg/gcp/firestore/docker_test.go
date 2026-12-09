package firestore

// Against the real emulator in Docker: runs only with
// STACKYARD_DOCKER_TESTS=1.

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	firestore "cloud.google.com/go/firestore"
	"github.com/googleapis/google-cloudevents-go/cloud/firestoredata"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/containers"
)

// event is what the target of a trigger got.
type event struct {
	trigger string // the last path segment the Firestore port posted it to
	header  http.Header
	data    *firestoredata.DocumentEventData
}

func TestDockerEmulator(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	ctx := context.Background()
	dir := t.TempDir()

	// Stands in for the functions and Eventarc ports: records the events the
	// Firestore port passes on.
	events := make(chan *event, 100)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		ev := &event{trigger: strings.TrimPrefix(r.URL.Path, "/"), header: r.Header, data: &firestoredata.DocumentEventData{}}
		if err := proto.Unmarshal(b, ev.data); err != nil {
			t.Errorf("the event for %s isn't a DocumentEventData: %v", ev.trigger, err)
		}
		events <- ev
	}))
	defer target.Close()

	start := func() (*Service, *httptest.Server) {
		// The emulator posts its events to the service's own port.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		_, port, _ := net.SplitHostPort(ln.Addr().String())
		svc, err := Open(dir, Options{Runtime: &containers.Docker{}, EventsHost: "host.docker.internal:" + port, ExportDelay: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		h, err := svc.Handler()
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewUnstartedServer(h)
		srv.Listener = ln
		srv.Config.Protocols = new(http.Protocols)
		srv.Config.Protocols.SetHTTP1(true)
		srv.Config.Protocols.SetUnencryptedHTTP2(true)
		srv.Start()
		t.Setenv("FIRESTORE_EMULATOR_HOST", strings.TrimPrefix(srv.URL, "http://"))
		return svc, srv
	}
	svc, srv := start()
	defer func() { svc.Close(); srv.Close() }()

	const prefix = "google.cloud.firestore.document.v1."
	for id, trig := range map[string]Trigger{
		"created": {EventType: prefix + "created", Document: "orders/{orderId}", Pattern: true},
		"updated": {EventType: prefix + "updated", Document: "orders/o1"}, // one document, not a pattern
		"deleted": {EventType: prefix + "deleted", Document: "orders/{orderId}", Pattern: true},
		"written": {EventType: prefix + "written", Document: "orders/{orderId}", Pattern: true},
	} {
		trig.Database, trig.Target = "(default)", target.URL+"/"+id
		if err := svc.SetTrigger("my-project", id, trig); err != nil {
			t.Fatal(err)
		}
	}
	c, err := firestore.NewClient(ctx, "my-project")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// expect waits for a trigger's event for a document. Events of different
	// triggers come in any order, so the others wait in pending; the deadline
	// only catches an event that never comes.
	var pending []*event
	expect := func(trigger, doc string) *event {
		t.Helper()
		for {
			for i, ev := range pending {
				if ev.trigger == trigger && ev.header.Get("Ce-Document") == doc {
					pending = append(pending[:i], pending[i+1:]...)
					// The triggers are named for their event types.
					if ev.header.Get("Ce-Type") != prefix+trigger {
						t.Errorf("%s trigger got event type %s", trigger, ev.header.Get("Ce-Type"))
					}
					return ev
				}
			}
			select {
			case ev := <-events:
				pending = append(pending, ev)
			case <-time.After(time.Minute): // backstop
				t.Fatalf("trigger %s never fired for %s", trigger, doc)
			}
		}
	}
	const orders = "projects/my-project/databases/(default)/documents/orders/"

	// A listener sees the writes that follow.
	it := c.Collection("orders").Where("total", ">", 10).Snapshots(ctx)
	defer it.Stop()
	if snap, err := it.Next(); err != nil || snap.Size != 0 {
		t.Fatalf("first snapshot: %v %v", snap, err)
	}
	if _, err := c.Doc("orders/o1").Set(ctx, map[string]any{"total": 25, "status": "new"}); err != nil {
		t.Fatal(err)
	}
	if snap, err := it.Next(); err != nil || snap.Size != 1 || snap.Changes[0].Doc.Ref.ID != "o1" {
		t.Fatalf("snapshot after a write: %v %v", snap, err)
	}

	// A new document: created and written fire, with the document as it is
	// now and no old one. The event is the protobuf DocumentEventData Eventarc
	// sends, with the headers Google sets.
	ev := expect("created", "orders/o1")
	if ev.data.Value.GetName() != orders+"o1" || ev.data.Value.Fields["total"].GetIntegerValue() != 25 || ev.data.OldValue != nil {
		t.Errorf("created data: %v", ev.data)
	}
	if h := ev.header; h.Get("Content-Type") != "application/protobuf" || h.Get("Ce-Subject") != "documents/orders/o1" ||
		h.Get("Ce-Source") != "//firestore.googleapis.com/projects/my-project/databases/(default)" || h.Get("Ce-Database") != "(default)" ||
		h.Get("Ce-Namespace") != "(default)" || h.Get("Ce-Project") != "my-project" || h.Get("Ce-Specversion") != "1.0" {
		t.Errorf("created headers: %v", h)
	}
	expect("written", "orders/o1")

	// A write to another collection matches no trigger.
	c.Doc("other/x").Set(ctx, map[string]any{"total": 1})

	// An update: the old document, the new one and what changed.
	if _, err := c.Doc("orders/o1").Update(ctx, []firestore.Update{{Path: "total", Value: 30}}); err != nil {
		t.Fatal(err)
	}
	ev = expect("updated", "orders/o1")
	if ev.data.OldValue.Fields["total"].GetIntegerValue() != 25 || ev.data.Value.Fields["total"].GetIntegerValue() != 30 ||
		strings.Join(ev.data.UpdateMask.GetFieldPaths(), ",") != "total" {
		t.Errorf("updated data: %v", ev.data)
	}
	expect("written", "orders/o1")

	// A delete: only the old document.
	if _, err := c.Doc("orders/o1").Delete(ctx); err != nil {
		t.Fatal(err)
	}
	ev = expect("deleted", "orders/o1")
	if ev.data.OldValue.Fields["total"].GetIntegerValue() != 30 || ev.data.Value != nil {
		t.Errorf("deleted data: %v", ev.data)
	}
	expect("written", "orders/o1")

	// The exact-document trigger ignores other documents, and nothing fired
	// for other/x.
	c.Doc("orders/o2").Set(ctx, map[string]any{"total": 5, "status": "new"})
	expect("created", "orders/o2")
	expect("written", "orders/o2")
	for _, ev := range pending {
		if ev.trigger == "updated" || ev.header.Get("Ce-Document") == "other/x" {
			t.Errorf("an event that shouldn't have fired: %s %s", ev.trigger, ev.header.Get("Ce-Document"))
		}
	}

	// Queries and transactions are the emulator's.
	c.Doc("orders/o1").Set(ctx, map[string]any{"total": 25, "status": "new"})
	err = c.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(c.Doc("orders/o1"))
		if err != nil {
			return err
		}
		return tx.Update(snap.Ref, []firestore.Update{{Path: "total", Value: snap.Data()["total"].(int64) + 1}})
	})
	if err != nil {
		t.Fatal(err)
	}
	docs, err := c.Collection("orders").OrderBy("total", firestore.Desc).Documents(ctx).GetAll()
	if err != nil || len(docs) != 2 || docs[0].Data()["total"] != int64(26) {
		t.Fatalf("query: %v %v", docs, err)
	}

	// Saved on stop, loaded on start; the triggers are kept and registered
	// with the new emulator.
	it.Stop()
	c.Close()
	svc.Close()
	srv.Close()
	svc, srv = start()
	c2, err := firestore.NewClient(ctx, "my-project")
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	iter := c2.Collection("orders").Documents(ctx)
	n := 0
	for {
		_, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	if n != 2 {
		t.Errorf("documents after a restart: %d", n)
	}
	if _, err := c2.Doc("orders/o3").Set(ctx, map[string]any{"total": 1}); err != nil {
		t.Fatal(err)
	}
	expect("created", "orders/o3")
}
