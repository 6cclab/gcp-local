package logging

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	bq "cloud.google.com/go/bigquery"
	golog "cloud.google.com/go/logging"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/bigquery"
)

func TestClientLogAnalytics(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs the BigQuery emulator in Docker")
	}
	e := newEnv(t)
	engine, err := bigquery.Open(e.svc.stateDir, bigquery.Options{Runtime: &containers.Docker{}, Now: e.clock.now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { engine.Close() })
	e.svc.SetBigQuery(engine)
	engine.SetLinkedDatasets(e.svc.LinkedDatasets)
	srv := httptest.NewServer(engine)
	defer srv.Close()
	c, err := bq.NewClient(e.ctx, project, option.WithEndpoint(srv.URL+"/bigquery/v2/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	bucket := e.createBucket("projects/"+project, "analytics", &loggingpb.LogBucket{AnalyticsEnabled: true})
	e.createSink("projects/"+project, "analytics", "logging.googleapis.com/"+bucket.Name, `log_id("analytics")`, false, false)
	e.write("analytics", golog.Entry{Payload: map[string]any{"message": "first"}, Severity: golog.Error})
	op, err := e.config.CreateLink(e.ctx, &loggingpb.CreateLinkRequest{Parent: bucket.Name, LinkId: "analytics_logs"})
	if err != nil {
		t.Fatal(err)
	}
	link, err := op.Wait(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	md, err := c.Dataset("analytics_logs").Table("_AllLogs").Metadata(e.ctx)
	if err != nil || md.Type != bq.ViewTable {
		t.Fatalf("linked view metadata: %v %v", md, err)
	}
	run := func() int64 {
		t.Helper()
		query := c.Query("SELECT COUNT(*) FROM `my-project.analytics_logs._AllLogs` WHERE JSON_VALUE(json_payload, '$.message') IS NOT NULL")
		results, err := query.Read(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		var out []bq.Value
		if err := results.Next(&out); err != nil {
			t.Fatal(err)
		}
		return out[0].(int64)
	}
	if got := run(); got != 1 {
		t.Fatalf("first snapshot has %d entries", got)
	}
	e.clock.step(time.Second)
	e.write("analytics", golog.Entry{Payload: map[string]any{"message": "second"}})
	if got := run(); got != 2 {
		t.Fatalf("second snapshot has %d entries", got)
	}

	data, err := json.Marshal(map[string]string{"query": "SELECT COUNT(*) FROM `my-project.global.analytics._AllLogs`"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.Post(e.url+"v2/projects/"+project+":queryData", "application/json", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var result json.RawMessage
	if err := json.NewDecoder(res.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK || !strings.Contains(string(result), `"v":"2"`) {
		t.Fatalf("queryData status %d response %s", res.StatusCode, result)
	}
	if err := e.config.DeleteBucket(e.ctx, &loggingpb.DeleteBucketRequest{Name: bucket.Name}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("delete linked bucket: %v", err)
	}
	del, err := e.config.DeleteLink(e.ctx, &loggingpb.DeleteLinkRequest{Name: link.Name})
	if err != nil {
		t.Fatal(err)
	}
	if err := del.Wait(e.ctx); err != nil {
		t.Fatal(err)
	}
}
