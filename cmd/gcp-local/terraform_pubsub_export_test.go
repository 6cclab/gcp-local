package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/storage"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// checkPubSubExport uses what examples/gcp/terraform/pubsub-export made, through
// Google's Go clients: messages published to the topic end up as rows of the
// BigQuery table and, once a file reaches max_bytes, as one Cloud Storage
// object. Delivery is in the background, so each check waits for its outcome.
func checkPubSubExport(t *testing.T, base int, _ func(string) string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute) // a backstop
	defer cancel()
	conn, err := grpc.NewClient(fmt.Sprintf("localhost:%d", base+portIndex("pubsub")), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ps, err := pubsub.NewClient(ctx, "my-project", option.WithGRPCConn(conn))
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()

	for _, name := range []string{"events-to-bigquery", "events-to-storage"} {
		sub, err := ps.SubscriptionAdminClient.GetSubscription(ctx, &pubsubpb.GetSubscriptionRequest{Subscription: "projects/my-project/subscriptions/" + name})
		if err != nil {
			t.Fatal(err)
		}
		if sub.BigqueryConfig == nil && sub.CloudStorageConfig == nil {
			t.Fatalf("%s has no export config: %v", name, sub)
		}
	}

	big := strings.Repeat("x", 1000) // closes the file
	pub := ps.Publisher("events")
	defer pub.Stop()
	for _, data := range []string{"hello", big} {
		if _, err := pub.Publish(ctx, &pubsub.Message{Data: []byte(data), Attributes: map[string]string{"source": "test"}}).Get(ctx); err != nil {
			t.Fatal(err)
		}
	}

	bq, err := bigquery.NewClient(ctx, "my-project", option.WithEndpoint(fmt.Sprintf("http://localhost:%d/bigquery/v2/", base+portIndex("bigquery"))), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer bq.Close()
	var rows []string
	for len(rows) < 2 && ctx.Err() == nil {
		rows = nil
		it, err := bq.Query("SELECT data, subscription_name, attributes FROM export.events ORDER BY LENGTH(data)").Read(ctx)
		if err == nil {
			for {
				var row struct {
					Data             string `bigquery:"data"`
					SubscriptionName string `bigquery:"subscription_name"`
					Attributes       string `bigquery:"attributes"`
				}
				if err := it.Next(&row); errors.Is(err, iterator.Done) || err != nil {
					break
				}
				rows = append(rows, fmt.Sprintf("%d %s %s", len(row.Data), row.SubscriptionName, row.Attributes))
			}
		}
		time.Sleep(time.Second) // polling for the outcome; the backstop above bounds it
	}
	want := []string{
		`5 projects/my-project/subscriptions/events-to-bigquery {"source":"test"}`,
		`1000 projects/my-project/subscriptions/events-to-bigquery {"source":"test"}`,
	}
	if strings.Join(rows, "\n") != strings.Join(want, "\n") {
		t.Errorf("table rows:\n%s\nwant:\n%s", strings.Join(rows, "\n"), strings.Join(want, "\n"))
	}

	gcs, err := storage.NewClient(ctx, option.WithEndpoint(fmt.Sprintf("http://localhost:%d/storage/v1/", base+portIndex("storage"))), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer gcs.Close()
	bucket := gcs.Bucket("my-project-events-archive")
	var names []string
	for len(names) == 0 && ctx.Err() == nil {
		it := bucket.Objects(ctx, &storage.Query{Prefix: "events/"})
		for {
			attrs, err := it.Next()
			if err != nil {
				break
			}
			names = append(names, attrs.Name)
		}
		time.Sleep(time.Second) // polling for the outcome; the backstop above bounds it
	}
	if len(names) != 1 || !strings.HasSuffix(names[0], ".txt") {
		t.Fatalf("objects: %v", names)
	}
	r, err := bucket.Object(names[0]).NewReader(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	body, _ := io.ReadAll(r)
	if string(body) != "hello\n"+big+"\n" {
		t.Errorf("object %s has %d bytes: %.40q", names[0], len(body), body)
	}
}
