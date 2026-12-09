package run

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	monitoringclient "cloud.google.com/go/monitoring/apiv3/v2"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/monitoring"
)

func TestRequestMetrics(t *testing.T) {
	at := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { return at }
	metrics, err := monitoring.Open(t.TempDir(), monitoring.Options{Now: now, EvalEvery: -1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { metrics.Close() })
	h, err := metrics.Handler()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(h)
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	t.Cleanup(server.Close)
	ctx := context.Background()
	client, err := monitoringclient.NewMetricClient(ctx, option.WithEndpoint(strings.TrimPrefix(server.URL, "http://")), option.WithoutAuthentication(), option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	e := newEnvWith(t, func(o *Options) { o.Now, o.Metrics = now, metrics.Record })
	service := e.create("metrics", webService("example.com/web:1"))
	for range 2 {
		// A recorder callback runs before Forward returns, so the client can
		// read both samples without polling the server.
		response := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, service.Uri, nil)
		e.svc.serveInvoke(response, req)
		if response.Code != http.StatusOK {
			t.Fatalf("invocation = %d, %s", response.Code, response.Body)
		}
	}
	for _, metricType := range []string{"request_count", "request_latencies"} {
		filter := `metric.type="run.googleapis.com/` + metricType + `" AND resource.labels.service_name="metrics"`
		series, err := client.ListTimeSeries(ctx, &monitoringpb.ListTimeSeriesRequest{Name: "projects/my-project", Filter: filter,
			Interval: &monitoringpb.TimeInterval{StartTime: timestamppb.New(at.Add(-time.Minute)), EndTime: timestamppb.New(at)}}).Next()
		if err != nil {
			t.Fatal(err)
		}
		point := series.Points[0]
		count := point.Value.GetInt64Value() + point.Value.GetDistributionValue().GetCount()
		if count != 2 || !point.Interval.EndTime.AsTime().Equal(at) || series.Metric.Labels["response_code"] != "200" {
			t.Fatalf("%s series = %v", metricType, series)
		}
	}
}
