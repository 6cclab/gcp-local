package gcp

import (
	"errors"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"

	"github.com/6cclab/stackyard/pkg/containers"
	bqsvc "github.com/6cclab/stackyard/pkg/gcp/bigquery"
	"github.com/6cclab/stackyard/pkg/gcp/billing"
)

func TestBillingBigQueryExport(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	ctx := t.Context()
	root := t.TempDir()
	bq, err := bqsvc.Open(root, bqsvc.Options{Runtime: &containers.Docker{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { bq.Close() })
	bqs := httptest.NewServer(bq)
	t.Cleanup(bqs.Close)
	client, err := bigquery.NewClient(ctx, "my-project", option.WithEndpoint(bqs.URL+"/bigquery/v2/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	clock := newBillingTestClock(time.Date(2026, 4, 6, 15, 0, 0, 0, time.UTC))
	bill, srv := billingTestServer(t, root, billing.Options{
		Now: clock.now, Dataset: "projects/my-project/datasets/costs", Export: billingExporter(bq),
	})
	if err := client.Dataset("costs").Create(ctx, &bigquery.DatasetMetadata{Location: "US"}); err != nil {
		t.Fatal(err)
	}
	injectBillingCost(t, srv, "charged-project", 21.5)
	clock.step(time.Minute)
	if err := bill.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	clock.step(time.Minute)
	if err := bill.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	query := client.Query("SELECT project.id AS project, sku.description AS sku, cost, FORMAT_TIMESTAMP('%T', usage_start_time) AS started " +
		"FROM costs.gcp_billing_export_v1_000000_000000_000000")
	result, err := query.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var row struct {
		Project, SKU, Started string
		Cost                  float64
	}
	if err := result.Next(&row); err != nil || row.Project != "charged-project" || row.SKU != "General purpose instance core" ||
		row.Cost != 21.5 || row.Started != "15:00:00" {
		t.Fatalf("exported row = %+v, %v", row, err)
	}
	if err := result.Next(&row); !errors.Is(err, iterator.Done) {
		t.Fatalf("expected one exported row, next = %+v, %v", row, err)
	}
}
