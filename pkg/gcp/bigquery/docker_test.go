package bigquery

// The real emulator in Docker, through Google's Go client. Runs only with
// STACKYARD_DOCKER_TESTS=1.

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"cloud.google.com/go/bigquery"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"

	"github.com/6cclab/stackyard/pkg/containers"
)

type order struct {
	ID       int64
	Customer string
}

func TestDockerRealEmulator(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	ctx := context.Background()
	dir := t.TempDir()
	serve := func() (*Service, *httptest.Server) {
		svc, err := Open(dir, Options{Runtime: &containers.Docker{}})
		if err != nil {
			t.Fatal(err)
		}
		return svc, httptest.NewServer(svc)
	}
	client := func(srv *httptest.Server, project string) *bigquery.Client {
		c, err := bigquery.NewClient(ctx, project, option.WithEndpoint(srv.URL+"/bigquery/v2/"), option.WithoutAuthentication())
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	svc, srv := serve()
	shop := client(srv, "shop-project")

	ds := shop.Dataset("sales")
	if err := ds.Create(ctx, &bigquery.DatasetMetadata{Location: "EU"}); err != nil {
		t.Fatal(err)
	}
	schema, _ := bigquery.InferSchema(order{})
	tbl := ds.Table("orders")
	if err := tbl.Create(ctx, &bigquery.TableMetadata{Schema: schema}); err != nil {
		t.Fatal(err)
	}
	if err := tbl.Inserter().Put(ctx, []*order{{1, "ana"}, {2, "ben"}}); err != nil {
		t.Fatal(err)
	}
	md, err := ds.Metadata(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if md.FullID != "shop-project:sales" || len(md.Access) != 3 || md.CreationTime.IsZero() {
		t.Errorf("dataset metadata: id %q, %d access entries, created %v", md.FullID, len(md.Access), md.CreationTime)
	}
	access := append(md.Access, &bigquery.AccessEntry{Role: bigquery.ReaderRole, EntityType: bigquery.UserEmailEntity, Entity: "ana@example.com"})
	if _, err := ds.Update(ctx, bigquery.DatasetMetadataToUpdate{Access: access}, ""); err != nil {
		t.Fatal(err)
	}

	// Logging's sink rows: a table made, then made again with more columns,
	// keeping its rows.
	sink := "projects/shop-project/datasets/sales"
	if _, err := svc.AppendRows(ctx, sink, "app_20261204", false, []string{"timestamp"}, []map[string]any{
		{"timestamp": "2026-12-04T09:00:00.5Z", "textPayload": "first", "labels": map[string]any{"team": "a"}},
	}); err != nil {
		t.Fatal(err)
	}
	if skipped, err := svc.AppendRows(ctx, sink, "app_20261204", false, []string{"timestamp"}, []map[string]any{
		{"timestamp": "2026-12-04T09:01:00Z", "jsonPayload": map[string]any{"message": "second", "n": 2.5, "tags": []any{"x"}}, "labels": map[string]any{"team": "b", "zone": "eu"}},
	}); err != nil || skipped != 0 {
		t.Fatalf("widen: %d skipped, %v", skipped, err)
	}
	logs, err := shop.Query("SELECT FORMAT_TIMESTAMP('%T', timestamp) AS t, COALESCE(textPayload, jsonPayload.message) AS m, labels.team AS team, jsonPayload.n AS n " +
		"FROM sales.app_20261204 ORDER BY timestamp").Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for {
		var row []bigquery.Value
		if err := logs.Next(&row); errors.Is(err, iterator.Done) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, fmt.Sprint(row))
	}
	if strings.Join(lines, ",") != "[09:00:00 first a <nil>],[09:01:00 second b 2.5]" {
		t.Errorf("sink rows: %v", lines)
	}

	// Another project has its own emulator, which doesn't see shop-project's.
	other := client(srv, "other-project")
	if _, err := other.Dataset("sales").Metadata(ctx); !isNotFound(err) {
		t.Errorf("other-project sees sales: %v", err)
	}
	if err := other.Dataset("sales").Create(ctx, nil); err != nil {
		t.Errorf("other-project can't have its own sales: %v", err)
	}

	// Stopped and started again, the data and the access list are there.
	srv.Close()
	svc.Close()
	svc, srv = serve()
	defer svc.Close()
	defer srv.Close()
	shop = client(srv, "shop-project")
	it, err := shop.Query("SELECT ID, Customer FROM sales.orders ORDER BY ID").Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []order
	for {
		var o order
		if err := it.Next(&o); errors.Is(err, iterator.Done) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		got = append(got, o)
	}
	if len(got) != 2 || got[0] != (order{1, "ana"}) || got[1] != (order{2, "ben"}) {
		t.Errorf("after restart, query returned %v", got)
	}
	md, err = shop.Dataset("sales").Metadata(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(md.Access) != 4 {
		t.Errorf("after restart, %d access entries, want 4", len(md.Access))
	}
	if err := shop.Dataset("sales").DeleteWithContents(ctx); err != nil {
		t.Errorf("delete with contents: %v", err)
	}
}

func isNotFound(err error) bool {
	var e *googleapi.Error
	return errors.As(err, &e) && e.Code == 404
}
