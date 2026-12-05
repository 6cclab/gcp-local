package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
)

// checkBigQuery uses what examples/gcp/terraform/bigquery made, through Google's
// Go client: rows streamed into the table, read back through the view, a
// load job from gcp-local's Cloud Storage; and the IAM Terraform set.
func checkBigQuery(t *testing.T, base int, output func(string) string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute) // a backstop
	defer cancel()
	url := fmt.Sprintf("http://localhost:%d", base+portIndex("bigquery"))
	c, err := bigquery.NewClient(ctx, "my-project", option.WithEndpoint(url+"/bigquery/v2/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	type order struct {
		ID        int64
		Customer  string
		Total     *big.Rat  `bigquery:"total"`
		OrderedAt time.Time `bigquery:"ordered_at"`
	}
	at := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	orders := c.Dataset("analytics").Table("orders")
	if err := orders.Inserter().Put(ctx, []*order{
		{1, "ana", big.NewRat(42, 1), at},
		{2, "ben", big.NewRat(250, 1), at},
	}); err != nil {
		t.Fatal(err)
	}
	// The view keeps orders of 100 and over.
	it, err := c.Query("SELECT id, customer FROM analytics.big_orders").Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var big []string
	for {
		var row struct {
			ID       int64  `bigquery:"id"`
			Customer string `bigquery:"customer"`
		}
		if err := it.Next(&row); errors.Is(err, iterator.Done) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		big = append(big, fmt.Sprintf("%d %s", row.ID, row.Customer))
	}
	if strings.Join(big, ",") != "2 ben" {
		t.Errorf("big_orders: %v", big)
	}

	// A load job reads a CSV from gcp-local's Cloud Storage.
	storage := fmt.Sprintf("http://localhost:%d", base+portIndex("storage"))
	post(t, storage+"/storage/v1/b?project=my-project", "application/json", `{"name":"my-project-bq-loads"}`)
	post(t, storage+"/upload/storage/v1/b/my-project-bq-loads/o?uploadType=media&name=orders.csv", "text/csv", "3,cy,7.5,2026-12-04 10:00:00\n")
	gcs := bigquery.NewGCSReference("gs://my-project-bq-loads/orders.csv")
	job, err := orders.LoaderFrom(gcs).Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := job.Wait(ctx); err != nil || st.Err() != nil {
		t.Fatalf("load job: %v %v", err, st.Err())
	}
	md, err := orders.Metadata(ctx)
	if err != nil || md.NumRows != 3 {
		t.Errorf("orders after the load: %d rows, %v", md.NumRows, err)
	}

	// The log sink: an entry written to Cloud Logging lands in the
	// orders_app table. Delivery is in the background, so wait for it.
	logging := fmt.Sprintf("http://localhost:%d", base+portIndex("logging"))
	post(t, logging+"/v2/entries:write", "application/json", `{"entries":[{"logName":"projects/my-project/logs/orders-app","resource":{"type":"global"},`+
		`"severity":"WARNING","jsonPayload":{"message":"stock low","sku":"A-1"}}]}`)
	var landed string
	for landed == "" && ctx.Err() == nil {
		it, err := c.Query("SELECT jsonPayload.sku, severity FROM analytics.orders_app WHERE jsonPayload.message = 'stock low'").Read(ctx)
		if err != nil { // not there yet: the table is made with the first entry
			continue
		}
		var row []bigquery.Value
		if it.Next(&row) == nil {
			landed = fmt.Sprint(row)
		}
	}
	if landed != "[A-1 WARNING]" {
		t.Errorf("log sink row: %q (%v)", landed, ctx.Err())
	}
	if !strings.Contains(get(t, url+"/bigquery/v2/projects/my-project/datasets/analytics/tables/orders_app"), `"field":"timestamp"`) {
		t.Error("the sink's table isn't partitioned on timestamp")
	}

	// The Python and Node.js clients read BIGQUERY_EMULATOR_HOST; Node.js
	// leaves /bigquery/v2 out.
	if body := get(t, url+"/projects/my-project/datasets"); !strings.Contains(body, `"datasetId":"analytics"`) {
		t.Errorf("unprefixed datasets list: %s", body)
	}
	// IAM: the dataset's in its access list, the table's in its policy.
	var ds struct{ Access []map[string]string }
	json.Unmarshal([]byte(get(t, url+"/bigquery/v2/projects/my-project/datasets/analytics")), &ds)
	if a := fmt.Sprint(ds.Access); !strings.Contains(a, "groupByEmail:analysts@example.com") || !strings.Contains(a, "@gcp-sa-logging.iam.gserviceaccount.com") {
		t.Errorf("dataset access: %v", ds.Access)
	}
	if body := post(t, url+"/bigquery/v2/projects/my-project/datasets/analytics/tables/orders:getIamPolicy", "application/json", "{}"); !strings.Contains(body, "user:finance@example.com") {
		t.Errorf("table policy: %s", body)
	}
	if !strings.HasPrefix(output("service_account"), "bq-") {
		t.Errorf("service account: %q", output("service_account"))
	}
}

func get(t *testing.T, url string) string {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return string(b)
}

func post(t *testing.T, url, contentType, body string) string {
	t.Helper()
	res, err := http.Post(url, contentType, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 300 {
		t.Fatalf("POST %s: %d %s", url, res.StatusCode, b)
	}
	return string(b)
}
