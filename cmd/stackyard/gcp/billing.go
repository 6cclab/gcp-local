package gcp

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	bq "google.golang.org/api/bigquery/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/bigquery"
	"github.com/6cclab/stackyard/pkg/gcp/billing"
	"github.com/6cclab/stackyard/pkg/gcp/pubsub"
)

func billingPublisher(ps *pubsub.Service, enforce *enforcement) func(context.Context, string, []byte, map[string]string) error {
	return func(ctx context.Context, topic string, data []byte, attrs map[string]string) error {
		if enforce.on && !enforce.guard.Allowed(billing.PublisherMember, "pubsub.topics.publish", topic) {
			return status.Errorf(codes.PermissionDenied, "Permission 'pubsub.topics.publish' denied on resource '%s'.", topic)
		}
		_, err := ps.Publish(ctx, &pubsubpb.PublishRequest{Topic: topic, Messages: []*pubsubpb.PubsubMessage{{Data: data, Attributes: attrs}}})
		return err
	}
}

func billingExporter(s *bigquery.Service) func(context.Context, string, string, []billing.ExportRow) error {
	return func(ctx context.Context, dataset, table string, rows []billing.ExportRow) error {
		parts := strings.Split(dataset, "/")
		in := &bq.TableDataInsertAllRequest{}
		for _, row := range rows {
			data := make(map[string]bq.JsonValue, len(row.Data))
			for k, v := range row.Data {
				data[k] = v
			}
			in.Rows = append(in.Rows, &bq.TableDataInsertAllRequestRows{InsertId: row.ID, Json: data})
		}
		return s.StreamRows(ctx, strings.Join([]string{parts[1], parts[3], table}, "."), billing.ExportSchema(), in)
	}
}

func runBilling(ctx context.Context, bill *billing.Service, stderr io.Writer) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := bill.Tick(ctx); err != nil && ctx.Err() == nil {
					fmt.Fprintln(stderr, "Advance Cloud Billing:", err)
				}
			}
		}
	}()
	return func() { cancel(); <-done }
}

func billingGateway(gateway, console http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/_gcp-local/billing/") {
			gateway.ServeHTTP(w, r)
			return
		}
		console.ServeHTTP(w, r)
	})
}
