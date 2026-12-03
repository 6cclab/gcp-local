package firestore

// Against the real emulator in Docker: runs only with
// LOCAL_STACK_DOCKER_TESTS=1.

import (
	"context"
	"encoding/base64"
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

	"local-stack/pkg/containers"
)

func TestRealEmulator(t *testing.T) {
	if os.Getenv("LOCAL_STACK_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set LOCAL_STACK_DOCKER_TESTS=1")
	}
	ctx := context.Background()
	dir := t.TempDir()

	// Stands in for the functions port: records the trigger events.
	events := make(chan *http.Request, 10)
	bodies := make(chan string, 10)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fnSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		events <- r
		bodies <- string(b)
	}))
	fnSrv.Listener = ln
	fnSrv.Start()
	defer fnSrv.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())

	start := func() (*Service, *httptest.Server) {
		svc, err := Open(dir, Options{Runtime: &containers.Docker{}, FunctionsHost: "host.docker.internal:" + port, ExportDelay: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		h, err := svc.Handler()
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewUnstartedServer(h)
		srv.Config.Protocols = new(http.Protocols)
		srv.Config.Protocols.SetHTTP1(true)
		srv.Config.Protocols.SetUnencryptedHTTP2(true)
		srv.Start()
		t.Setenv("FIRESTORE_EMULATOR_HOST", strings.TrimPrefix(srv.URL, "http://"))
		return svc, srv
	}
	svc, srv := start()
	defer func() { svc.Close(); srv.Close() }()

	if err := svc.SetTrigger("my-project", "europe-west1-on-order-ab12", Trigger{
		EventType: "google.cloud.firestore.document.v1.created", Database: "(default)", Document: "orders/{orderId}", Pattern: true,
	}); err != nil {
		t.Fatal(err)
	}
	c, err := firestore.NewClient(ctx, "my-project")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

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

	// The trigger fired for the new order.
	select {
	case r := <-events:
		body := <-bodies
		if r.URL.Path != "/functions/projects/my-project/triggers/europe-west1-on-order-ab12" || r.Header.Get("Ce-Document") != "orders/o1" {
			t.Errorf("event: %s %v", r.URL.Path, r.Header)
		}
		// Base64 of the protobuf DocumentEventData Eventarc sends: the
		// functions port decodes it.
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(body))
		var data firestoredata.DocumentEventData
		if err != nil || proto.Unmarshal(raw, &data) != nil ||
			data.Value.GetName() != "projects/my-project/databases/(default)/documents/orders/o1" || data.Value.Fields["total"].GetIntegerValue() != 25 {
			t.Errorf("event body: %v %q", err, body)
		}
	case <-time.After(time.Minute): // backstop
		t.Fatal("the trigger never fired")
	}

	// Queries and transactions are the emulator's.
	c.Doc("orders/o2").Set(ctx, map[string]any{"total": 5, "status": "new"})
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

	// Saved on stop, loaded on start.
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
}
