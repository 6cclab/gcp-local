package datastore

// Against the real emulator in Docker: runs only with
// STACKYARD_DOCKER_TESTS=1.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/datastore"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/containers"
)

type order struct {
	Customer string
	Total    int64
	Status   string
}

func TestDockerEmulator(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	ctx := context.Background()
	dir := t.TempDir()

	start := func() (*Service, *httptest.Server) {
		svc, err := Open(dir, Options{Runtime: &containers.Docker{}, ExportDelay: time.Hour})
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
		t.Setenv("DATASTORE_EMULATOR_HOST", strings.TrimPrefix(srv.URL, "http://"))
		return svc, srv
	}
	svc, srv := start()
	defer func() { svc.Close(); srv.Close() }()

	c, err := datastore.NewClient(ctx, "my-project")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Put, get, and a missing entity.
	k1 := datastore.NameKey("Order", "o1", nil)
	if _, err := c.Put(ctx, k1, &order{Customer: "ann", Total: 25, Status: "new"}); err != nil {
		t.Fatal(err)
	}
	var got order
	if err := c.Get(ctx, k1, &got); err != nil || got.Total != 25 {
		t.Fatalf("get: %+v %v", got, err)
	}
	if err := c.Get(ctx, datastore.NameKey("Order", "nope", nil), &got); err != datastore.ErrNoSuchEntity {
		t.Errorf("missing entity: %v", err)
	}
	// An insert that finds the entity already there is the emulator's
	// error, passed through (a trailers-only gRPC response).
	m := datastore.NewInsert(k1, &order{})
	if _, err := c.Mutate(ctx, m); status.Code(err) != codes.AlreadyExists {
		t.Errorf("insert of an existing entity: %v", err)
	}

	// Queries and transactions are the emulator's.
	if _, err := c.Put(ctx, datastore.NameKey("Order", "o2", nil), &order{Customer: "bob", Total: 5, Status: "new"}); err != nil {
		t.Fatal(err)
	}
	_, err = c.RunInTransaction(ctx, func(tx *datastore.Transaction) error {
		var o order
		if err := tx.Get(k1, &o); err != nil {
			return err
		}
		o.Total++
		_, err := tx.Put(k1, &o)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var orders []order
	if _, err := c.GetAll(ctx, datastore.NewQuery("Order").FilterField("Total", ">", 1).Order("-Total"), &orders); err != nil || len(orders) != 2 || orders[0].Total != 26 {
		t.Fatalf("query: %+v %v", orders, err)
	}
	if n, err := c.Count(ctx, datastore.NewQuery("Order")); err != nil || n != 2 {
		t.Errorf("count: %d %v", n, err)
	}

	// REST works over the same port.
	res, err := http.Post(srv.URL+"/v1/projects/my-project:runQuery", "application/json",
		strings.NewReader(`{"partitionId":{"projectId":"my-project"},"query":{"kind":[{"name":"Order"}]}}`))
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("REST query: %v %v", res, err)
	}
	res.Body.Close()

	sum, err := svc.Summary(ctx, "my-project")
	if err != nil || sum.State != StateRunning || strings.Join(sum.Kinds, ",") != "Order" {
		t.Errorf("summary: %+v %v", sum, err)
	}

	// Saved on stop, loaded on start.
	c.Close()
	svc.Close()
	srv.Close()
	svc, srv = start()
	c2, err := datastore.NewClient(ctx, "my-project")
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	it := c2.Run(ctx, datastore.NewQuery("Order"))
	n := 0
	for {
		var o order
		_, err := it.Next(&o)
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	if n != 2 {
		t.Errorf("entities after a restart: %d", n)
	}
	// Another project's data is separate.
	c3, _ := datastore.NewClient(ctx, "other-project")
	defer c3.Close()
	if n, err := c3.Count(ctx, datastore.NewQuery("Order")); err != nil || n != 0 {
		t.Errorf("other project: %d %v", n, err)
	}
}
