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
	"sync/atomic"
	"testing"
	"time"

	firestore "cloud.google.com/go/firestore"
	"cloud.google.com/go/firestore/apiv1/admin/adminpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/containers"
)

// A TTL sweep deletes through the real emulator, so a delete trigger fires
// for each expired document.
func TestDockerEmulatorTTL(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(now.UnixNano())

	got := make(chan string, 10) // the Ce-Document of each delete event
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		got <- r.Header.Get("Ce-Document")
	}))
	defer target.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	svc, err := Open(t.TempDir(), Options{Runtime: &containers.Docker{}, EventsHost: "host.docker.internal:" + port, ExportDelay: time.Hour, TTLInterval: time.Hour, Now: func() time.Time { return time.Unix(0, clock.Load()) }})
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
	defer func() { svc.Close(); srv.Close() }()
	t.Setenv("FIRESTORE_EMULATOR_HOST", strings.TrimPrefix(srv.URL, "http://"))

	err = svc.SetTrigger("my-project", "expired", Trigger{EventType: "google.cloud.firestore.document.v1.deleted", Database: "(default)",
		Document: "sessions/{id}", Pattern: true, Target: target.URL})
	if err != nil {
		t.Fatal(err)
	}
	c, err := firestore.NewClient(ctx, "my-project")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for id, at := range map[string]any{"old": now.Add(-time.Minute), "later": now.Add(time.Hour), "text": "yesterday"} {
		if _, err := c.Doc("sessions/"+id).Set(ctx, map[string]any{"expireAt": at}); err != nil {
			t.Fatal(err)
		}
	}
	field := "projects/my-project/databases/(default)/collectionGroups/sessions/fields/expireAt"
	if _, err := svc.UpdateField(ctx, &adminpb.UpdateFieldRequest{Field: &adminpb.Field{Name: field, TtlConfig: &adminpb.Field_TtlConfig{}}}); err != nil {
		t.Fatal(err)
	}

	if n, err := svc.ExpireDocuments(ctx); err != nil || n != 1 {
		t.Fatalf("sweep: %d %v", n, err)
	}
	select {
	case doc := <-got:
		if doc != "sessions/old" {
			t.Errorf("the delete trigger fired for %s", doc)
		}
	case <-time.After(time.Minute): // backstop
		t.Fatal("the delete trigger never fired for the expired document")
	}
	if _, err := c.Doc("sessions/old").Get(ctx); status.Code(err) != codes.NotFound {
		t.Errorf("expired document: %v", err)
	}
	for _, id := range []string{"later", "text"} {
		if _, err := c.Doc("sessions/" + id).Get(ctx); err != nil {
			t.Errorf("sessions/%s: %v", id, err)
		}
	}

	now = now.Add(2 * time.Hour)
	clock.Store(now.UnixNano())
	if n, err := svc.ExpireDocuments(ctx); err != nil || n != 1 {
		t.Fatalf("sweep two hours later: %d %v", n, err)
	}
}
