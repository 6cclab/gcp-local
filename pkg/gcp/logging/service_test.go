package logging

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/logging"
	vkit "cloud.google.com/go/logging/apiv2"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/logging/logadmin"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/genproto/googleapis/api/distribution"
	"google.golang.org/genproto/googleapis/api/metric"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"gcp-local/pkg/gcp/pubsub"
	"gcp-local/pkg/gcp/storage"
)

const project = "my-project"

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) step(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type env struct {
	t      *testing.T
	ctx    context.Context
	clock  *clock
	svc    *Service
	ps     *pubsub.Service
	st     *storage.Service
	bq     *fakeBigQuery
	writer *logging.Client
	admin  *logadmin.Client
	config *vkit.ConfigClient
	rest   *vkit.Client
	addr   string // for gRPC clients
}

func newEnv(t *testing.T) *env {
	dir := t.TempDir()
	e := &env{t: t, ctx: context.Background(), clock: &clock{t: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}}
	var err error
	if e.ps, err = pubsub.Open(dir, e.clock.now); err != nil {
		t.Fatal(err)
	}
	if e.st, err = storage.Open(dir, e.clock.now); err != nil {
		t.Fatal(err)
	}
	e.bq = &fakeBigQuery{}
	if e.svc, err = Open(dir, Options{PubSub: e.ps, Storage: e.st, BigQuery: e.bq, Now: e.clock.now}); err != nil {
		t.Fatal(err)
	}
	h, err := e.svc.Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	e.addr = srv.Listener.Addr().String()
	grpcOpts := []option.ClientOption{option.WithEndpoint(srv.Listener.Addr().String()), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))}
	if e.writer, err = logging.NewClient(e.ctx, "projects/"+project, grpcOpts...); err != nil {
		t.Fatal(err)
	}
	if e.admin, err = logadmin.NewClient(e.ctx, "projects/"+project, grpcOpts...); err != nil {
		t.Fatal(err)
	}
	if e.config, err = vkit.NewConfigClient(e.ctx, grpcOpts...); err != nil {
		t.Fatal(err)
	}
	if e.rest, err = vkit.NewRESTClient(e.ctx, option.WithEndpoint(srv.URL), option.WithoutAuthentication()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		e.writer.Close()
		e.admin.Close()
		e.config.Close()
		e.rest.Close()
		srv.Close()
		e.svc.Close()
		e.ps.Close()
		e.st.Close()
	})
	return e
}

// write writes entries to a log as the logging library does.
func (e *env) write(log string, entries ...logging.Entry) {
	e.t.Helper()
	// A common resource stops the library probing for one.
	l := e.writer.Logger(log, logging.CommonResource(&monitoredres.MonitoredResource{Type: "global", Labels: map[string]string{"project_id": project}}))
	for _, en := range entries {
		if en.Timestamp.IsZero() {
			en.Timestamp = e.clock.now() // the library would stamp the wall clock
		}
		if err := l.LogSync(e.ctx, en); err != nil {
			e.t.Fatal(err)
		}
	}
}

// read returns what a filter matches, through logadmin.
func (e *env) read(filter string, opts ...logadmin.EntriesOption) []*logging.Entry {
	e.t.Helper()
	// The library writes a diagnostic-log entry once per process, and
	// without a timestamp in the filter it reads only the last 24 hours of
	// the wall clock.
	filter = strings.TrimSpace(`NOT log_id("diagnostic-log") timestamp>="2000-01-01T00:00:00Z" ` + filter)
	it := e.admin.Entries(e.ctx, append([]logadmin.EntriesOption{logadmin.Filter(filter)}, opts...)...)
	var out []*logging.Entry
	for {
		en, err := it.Next()
		if err == iterator.Done {
			return out
		}
		if err != nil {
			e.t.Fatal(err)
		}
		out = append(out, en)
	}
}

func payloads(entries []*logging.Entry) string {
	var p []string
	for _, en := range entries {
		switch v := en.Payload.(type) {
		case string:
			p = append(p, v)
		default:
			b, _ := json.Marshal(v)
			p = append(p, string(b))
		}
	}
	return strings.Join(p, ",")
}

func TestWriteAndRead(t *testing.T) {
	e := newEnv(t)
	e.write("app", logging.Entry{Payload: "starting", Severity: logging.Info})
	e.clock.step(time.Second)
	e.write("app", logging.Entry{Payload: map[string]any{"message": "card declined", "order": 42}, Severity: logging.Error, Labels: map[string]string{"env": "dev"}})
	e.clock.step(time.Second)
	e.write("run.googleapis.com/stdout", logging.Entry{Payload: "GET /health 200"})

	if got := payloads(e.read(`severity>=WARNING`)); got != `{"message":"card declined","order":42}` {
		t.Errorf("errors: %s", got)
	}
	if got := payloads(e.read(`log_id("app")`, logadmin.NewestFirst())); got != `{"message":"card declined","order":42},starting` {
		t.Errorf("app, newest first: %s", got)
	}
	if got := payloads(e.read(`jsonPayload.order=42 AND labels.env="dev"`)); !strings.Contains(got, "card declined") {
		t.Errorf("by payload and label: %s", got)
	}
	if got := payloads(e.read(`logName="projects/my-project/logs/run.googleapis.com%2Fstdout"`)); got != "GET /health 200" {
		t.Errorf("by log name: %s", got)
	}
	if got := e.read(`resource.type="global" AND resource.labels.project_id="my-project"`); len(got) != 3 {
		t.Errorf("the library's default resource: %d entries", len(got))
	}
	if got := e.read(`timestamp>="2026-12-03T12:00:01Z"`); len(got) != 2 {
		t.Errorf("by time: %d", len(got))
	}

	// Pages, through REST.
	var all []string
	it := e.rest.ListLogEntries(e.ctx, &loggingpb.ListLogEntriesRequest{ResourceNames: []string{"projects/" + project}, Filter: `NOT log_id("diagnostic-log")`, PageSize: 2})
	for {
		res, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, res.InsertId)
	}
	if len(all) != 3 {
		t.Errorf("paged read: %d entries", len(all))
	}
	page, err := e.svc.ListLogEntries(e.ctx, &loggingpb.ListLogEntriesRequest{ResourceNames: []string{"projects/" + project}, Filter: `NOT log_id("diagnostic-log")`, PageSize: 2})
	if err != nil || len(page.Entries) != 2 || page.NextPageToken == "" {
		t.Fatalf("first page: %v %v", page, err)
	}
	next, err := e.svc.ListLogEntries(e.ctx, &loggingpb.ListLogEntriesRequest{ResourceNames: []string{"projects/" + project}, Filter: `NOT log_id("diagnostic-log")`, PageSize: 2, PageToken: page.NextPageToken})
	if err != nil || len(next.Entries) != 1 || next.NextPageToken != "" || next.Entries[0].GetTextPayload() != "GET /health 200" {
		t.Errorf("second page: %v %v", next, err)
	}
	if whole, _ := e.svc.ListLogEntries(e.ctx, &loggingpb.ListLogEntriesRequest{ResourceNames: []string{"projects/" + project}, Filter: `NOT log_id("diagnostic-log")`, PageSize: 3}); whole.GetNextPageToken() != "" {
		t.Errorf("a page holding everything has a next page: %q", whole.GetNextPageToken())
	}
	// An entry keeps the time it says it happened.
	e.write("late", logging.Entry{Payload: "from yesterday", Timestamp: e.clock.now().Add(-24 * time.Hour)})
	if got := e.read(`log_id("late")`); len(got) != 1 || !got[0].Timestamp.Equal(e.clock.now().Add(-24*time.Hour)) {
		t.Errorf("late entry: %+v", got)
	}

	logs, err := e.svc.ListLogs(e.ctx, &loggingpb.ListLogsRequest{Parent: "projects/" + project})
	names := strings.Join(logs.GetLogNames(), " ")
	if err != nil || !strings.Contains(names, "projects/my-project/logs/app ") || !strings.HasSuffix(names, " projects/my-project/logs/run.googleapis.com%2Fstdout") {
		t.Errorf("logs: %v %v", logs, err)
	}
	if err := e.admin.DeleteLog(e.ctx, "app"); err != nil {
		t.Fatal(err)
	}
	if got := payloads(e.read("")); got != "from yesterday,GET /health 200" {
		t.Errorf("after deleting app: %s", got)
	}
	if err := e.admin.DeleteLog(e.ctx, "app"); status.Code(err) != codes.NotFound {
		t.Errorf("deleting it again: %v", err)
	}

	for _, bad := range []*loggingpb.ListLogEntriesRequest{
		{},
		{ResourceNames: []string{"projects/" + project}, Filter: "severity="},
		{ResourceNames: []string{"projects/" + project}, OrderBy: "severity"},
		{ResourceNames: []string{"folders/1"}},
	} {
		if _, err := e.svc.ListLogEntries(e.ctx, bad); err == nil {
			t.Errorf("%v: accepted", bad)
		}
	}
}

// fakeBigQuery records the rows it's given, as JSON.
type fakeBigQuery struct {
	mu    sync.Mutex
	calls []string
}

func (f *fakeBigQuery) AppendRows(_ context.Context, dataset, table string, partitioned bool, timeColumns []string, rows []map[string]any) (int, error) {
	b, _ := json.Marshal(rows)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf("%s %s partitioned=%v %v %s", dataset, table, partitioned, timeColumns, b))
	return 0, nil
}

func TestBigQuerySinks(t *testing.T) {
	e := newEnv(t)
	for _, s := range []*loggingpb.LogSink{
		{Name: "app", Destination: "bigquery.googleapis.com/projects/my-project/datasets/logs", Filter: `log_id("app")`},
		{Name: "audit", Destination: "bigquery.googleapis.com/projects/my-project/datasets/audit", Filter: `log_id("audit-trail.v1")`,
			Options: &loggingpb.LogSink_BigqueryOptions{BigqueryOptions: &loggingpb.BigQueryOptions{UsePartitionedTables: true}}},
	} {
		if _, err := e.config.CreateSink(e.ctx, &loggingpb.CreateSinkRequest{Parent: "projects/" + project, Sink: s}); err != nil {
			t.Fatal(err)
		}
	}
	e.write("app", logging.Entry{Payload: map[string]any{"@type": "x", "user-id": 7, "1st": true}, Severity: logging.Error, Labels: map[string]string{"team": "payments"}},
		logging.Entry{Payload: "plain"})
	e.write("audit-trail.v1", logging.Entry{Payload: "login"})
	e.svc.bqPending.Wait()

	e.bq.mu.Lock()
	defer e.bq.mu.Unlock()
	if len(e.bq.calls) != 3 {
		t.Fatalf("calls: %q", e.bq.calls)
	}
	// One table a day, named after the log; names BigQuery takes.
	for i, want := range []string{
		`projects/my-project/datasets/logs app_20261203 partitioned=false [timestamp receiveTimestamp] [{"insertId":`,
		`"jsonPayload":{"_1st":true,"_type":"x","user_id":7},"labels":{"team":"payments"},"logName":"projects/my-project/logs/app"`,
		`"severity":"ERROR","timestamp":"2026-12-03T12:00:00Z"}]`,
	} {
		if !strings.Contains(e.bq.calls[0], want) {
			t.Errorf("first row lacks %d %s: %s", i, want, e.bq.calls[0])
		}
	}
	if !strings.Contains(e.bq.calls[1], `app_20261203`) || !strings.Contains(e.bq.calls[1], `"textPayload":"plain"`) {
		t.Errorf("second: %s", e.bq.calls[1])
	}
	// Partitioned: one table for the log.
	if !strings.HasPrefix(e.bq.calls[2], "projects/my-project/datasets/audit audit_trail_v1 partitioned=true") {
		t.Errorf("partitioned: %s", e.bq.calls[2])
	}
}

func TestEntryRow(t *testing.T) {
	row := entryRow(&loggingpb.LogEntry{LogName: "projects/p/logs/a", Payload: &loggingpb.LogEntry_ProtoPayload{ProtoPayload: &anypb.Any{TypeUrl: "type.googleapis.com/x.Y"}}})
	if _, ok := row["protoPayload"]; ok || row["logName"] != "projects/p/logs/a" {
		t.Errorf("row: %v", row)
	}
	if got := sinkTable("cloudaudit.googleapis.com/activity", time.Date(2026, 1, 2, 23, 0, 0, 0, time.FixedZone("x", -3600)), false); got != "cloudaudit_googleapis_com_activity_20260103" {
		t.Errorf("table: %s", got)
	}
	if got := columnName("9-lives"); got != "_9_lives" {
		t.Errorf("column: %s", got)
	}
}

func TestSinks(t *testing.T) {
	e := newEnv(t)
	if _, err := e.ps.CreateTopic(e.ctx, &pubsubpb.Topic{Name: "projects/my-project/topics/errors"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ps.CreateSubscription(e.ctx, &pubsubpb.Subscription{Name: "projects/my-project/subscriptions/errors", Topic: "projects/my-project/topics/errors"}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.EnsureBucket(project, "my-project-archive", "EU"); err != nil {
		t.Fatal(err)
	}
	sink := func(name, dest, filter string) *loggingpb.LogSink {
		s, err := e.config.CreateSink(e.ctx, &loggingpb.CreateSinkRequest{Parent: "projects/" + project, Sink: &loggingpb.LogSink{Name: name, Destination: dest, Filter: filter}})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	errs := sink("errors", "pubsub.googleapis.com/projects/my-project/topics/errors", "severity>=ERROR")
	if errs.WriterIdentity != "serviceAccount:service-"+projectNumber()+"@gcp-sa-logging.iam.gserviceaccount.com" {
		t.Errorf("writer identity: %s", errs.WriterIdentity)
	}
	sink("archive", "storage.googleapis.com/my-project-archive", `log_id("audit")`)
	if _, err := e.config.CreateBucket(e.ctx, &loggingpb.CreateBucketRequest{Parent: "projects/my-project/locations/europe-west1", BucketId: "payments",
		Bucket: &loggingpb.LogBucket{RetentionDays: 90}}); err != nil {
		t.Fatal(err)
	}
	pay, err := e.config.CreateSink(e.ctx, &loggingpb.CreateSinkRequest{Parent: "projects/" + project, Sink: &loggingpb.LogSink{Name: "payments",
		Destination: "logging.googleapis.com/projects/my-project/locations/europe-west1/buckets/payments", Filter: `labels.team="payments"`,
		Exclusions: []*loggingpb.LogExclusion{{Name: "health", Filter: `textPayload="health check"`}}}})
	if err != nil {
		t.Fatal(err)
	}
	if pay.WriterIdentity != "" {
		t.Errorf("a bucket in the same project needs no writer: %s", pay.WriterIdentity)
	}
	// Payments' debug entries stay out of _Default.
	if _, err := e.config.CreateExclusion(e.ctx, &loggingpb.CreateExclusionRequest{Parent: "projects/" + project,
		Exclusion: &loggingpb.LogExclusion{Name: "payments-debug", Filter: `labels.team="payments" AND severity<=DEBUG`}}); err != nil {
		t.Fatal(err)
	}

	e.write("app", logging.Entry{Payload: "card declined", Severity: logging.Error, Labels: map[string]string{"team": "payments"}},
		logging.Entry{Payload: "retrying", Severity: logging.Debug, Labels: map[string]string{"team": "payments"}},
		logging.Entry{Payload: "health check", Labels: map[string]string{"team": "payments"}},
		logging.Entry{Payload: "fine", Severity: logging.Info})
	e.write("audit", logging.Entry{Payload: "login"})
	e.clock.step(time.Second)
	e.write("audit", logging.Entry{Payload: "logout"})

	// Pub/Sub got the error, as LogEntry JSON.
	pulled, err := e.ps.Pull(e.ctx, &pubsubpb.PullRequest{Subscription: "projects/my-project/subscriptions/errors", MaxMessages: 10})
	if err != nil || len(pulled.ReceivedMessages) != 1 {
		t.Fatalf("pull: %v %v", pulled, err)
	}
	msg := pulled.ReceivedMessages[0].Message
	var entry struct{ TextPayload, Severity, LogName string }
	json.Unmarshal(msg.Data, &entry)
	if entry.TextPayload != "card declined" || entry.Severity != "ERROR" || entry.LogName != "projects/my-project/logs/app" ||
		msg.Attributes["logging.googleapis.com/timestamp"] != "2026-12-03T12:00:00Z" {
		t.Errorf("message: %s %v", msg.Data, msg.Attributes)
	}

	// Cloud Storage got both audit entries in the hour's file.
	rc, _, err := e.st.ReadObject("my-project-archive", "audit/2026/12/03/12:00:00_12:59:59_S0.json", 0)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if lines := strings.Split(strings.TrimSpace(string(b)), "\n"); len(lines) != 2 || !strings.Contains(lines[0], "login") || !strings.Contains(lines[1], "logout") {
		t.Errorf("archive file: %s", b)
	}

	// The payments bucket has both payments entries; _Default lost the debug one.
	view := "projects/my-project/locations/europe-west1/buckets/payments/views/_AllLogs"
	if got := payloads(e.read("", logadmin.ProjectIDs(nil), resourceNames(view))); got != "card declined,retrying" {
		t.Errorf("payments bucket: %s", got)
	}
	if got := payloads(e.read(`log_id("app")`, resourceNames("projects/my-project/locations/global/buckets/_Default/views/_AllLogs"))); got != "card declined,health check,fine" {
		t.Errorf("_Default: %s", got)
	}
	// Reading the project reads every bucket, each entry once.
	if got := payloads(e.read(`log_id("app")`)); got != "card declined,retrying,health check,fine" {
		t.Errorf("project: %s", got)
	}

	// A disabled sink sends nothing.
	if _, err := e.config.UpdateSink(e.ctx, &loggingpb.UpdateSinkRequest{SinkName: "projects/my-project/sinks/errors", Sink: &loggingpb.LogSink{Disabled: true},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"disabled"}}}); err != nil {
		t.Fatal(err)
	}
	e.write("app", logging.Entry{Payload: "another", Severity: logging.Critical})
	if pulled, _ := e.ps.Pull(e.ctx, &pubsubpb.PullRequest{Subscription: "projects/my-project/subscriptions/errors", MaxMessages: 10, ReturnImmediately: true}); len(pulled.GetReceivedMessages()) != 0 {
		t.Errorf("a disabled sink delivered: %v", pulled)
	}

	sinks, err := e.svc.ListSinks(e.ctx, &loggingpb.ListSinksRequest{Parent: "projects/" + project})
	var names []string
	for _, s := range sinks.GetSinks() {
		names = append(names, s.Name)
	}
	if err != nil || strings.Join(names, " ") != "_Default _Required archive errors payments" {
		t.Errorf("sinks: %v %v", names, err)
	}
	for _, c := range []struct {
		name string
		err  error
		code codes.Code
	}{
		{"bad destination", ignore(e.config.CreateSink(e.ctx, &loggingpb.CreateSinkRequest{Parent: "projects/" + project, Sink: &loggingpb.LogSink{Name: "x", Destination: "example.com/x"}})), codes.InvalidArgument},
		{"bad filter", ignore(e.config.CreateSink(e.ctx, &loggingpb.CreateSinkRequest{Parent: "projects/" + project, Sink: &loggingpb.LogSink{Name: "x", Destination: "storage.googleapis.com/b", Filter: "a=("}})), codes.InvalidArgument},
		{"duplicate", ignore(e.config.CreateSink(e.ctx, &loggingpb.CreateSinkRequest{Parent: "projects/" + project, Sink: &loggingpb.LogSink{Name: "errors", Destination: "storage.googleapis.com/b"}})), codes.AlreadyExists},
		{"delete _Default", e.config.DeleteSink(e.ctx, &loggingpb.DeleteSinkRequest{SinkName: "projects/my-project/sinks/_Default"}), codes.FailedPrecondition},
		{"move _Default", ignore(e.config.UpdateSink(e.ctx, &loggingpb.UpdateSinkRequest{SinkName: "projects/my-project/sinks/_Default",
			Sink: &loggingpb.LogSink{Destination: "storage.googleapis.com/b"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"destination"}}})), codes.FailedPrecondition},
		{"change _Required", ignore(e.config.UpdateSink(e.ctx, &loggingpb.UpdateSinkRequest{SinkName: "projects/my-project/sinks/_Required", Sink: &loggingpb.LogSink{Disabled: true},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"disabled"}}})), codes.FailedPrecondition},
	} {
		if status.Code(c.err) != c.code {
			t.Errorf("%s: %v", c.name, c.err)
		}
	}
}

func ignore[T any](_ T, err error) error { return err }

func resourceNames(names ...string) logadmin.EntriesOption { return logadmin.ResourceNames(names) }

func projectNumber() string {
	s, _ := (&Service{}).GetSettings(context.Background(), &loggingpb.GetSettingsRequest{Name: "projects/" + project + "/settings"})
	id := s.KmsServiceAccountId
	return strings.TrimSuffix(strings.TrimPrefix(id, "service-"), "@gcp-sa-logging.iam.gserviceaccount.com")
}

func TestBucketsAndRetention(t *testing.T) {
	e := newEnv(t)
	def := "projects/my-project/locations/global/buckets/_Default"
	b, err := e.config.GetBucket(e.ctx, &loggingpb.GetBucketRequest{Name: def})
	if err != nil || b.RetentionDays != 30 || b.LifecycleState != loggingpb.LifecycleState_ACTIVE {
		t.Fatalf("_Default: %v %v", b, err)
	}
	if _, err := e.config.UpdateBucket(e.ctx, &loggingpb.UpdateBucketRequest{Name: def, Bucket: &loggingpb.LogBucket{RetentionDays: 7},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"retention_days"}}}); err != nil {
		t.Fatal(err)
	}
	e.write("app", logging.Entry{Payload: "old"})
	e.clock.step(6 * 24 * time.Hour)
	e.write("app", logging.Entry{Payload: "newer"})
	e.clock.step(2 * 24 * time.Hour) // "old" is now 8 days old
	e.write("app", logging.Entry{Payload: "newest"})
	if got := payloads(e.read("")); got != "newer,newest" {
		t.Errorf("after 8 days with 7 days' retention: %s", got)
	}

	// A locked bucket keeps its entries at least as long as it says.
	op, err := e.config.CreateBucketAsync(e.ctx, &loggingpb.CreateBucketRequest{Parent: "projects/my-project/locations/europe-west1", BucketId: "audit",
		Bucket: &loggingpb.LogBucket{RetentionDays: 365, Locked: true}})
	if err != nil {
		t.Fatal(err)
	}
	audit, err := op.Wait(e.ctx)
	if err != nil || audit.Name != "projects/my-project/locations/europe-west1/buckets/audit" || !audit.Locked {
		t.Fatalf("async create: %v %v", audit, err)
	}
	for _, c := range []struct {
		name string
		err  error
		code codes.Code
	}{
		{"shorten locked", ignore(e.config.UpdateBucket(e.ctx, &loggingpb.UpdateBucketRequest{Name: audit.Name, Bucket: &loggingpb.LogBucket{RetentionDays: 30, Locked: true},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"retention_days"}}})), codes.FailedPrecondition},
		{"unlock", ignore(e.config.UpdateBucket(e.ctx, &loggingpb.UpdateBucketRequest{Name: audit.Name, Bucket: &loggingpb.LogBucket{RetentionDays: 365},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"locked"}}})), codes.FailedPrecondition},
		{"delete locked", e.config.DeleteBucket(e.ctx, &loggingpb.DeleteBucketRequest{Name: audit.Name}), codes.FailedPrecondition},
		{"change _Required", ignore(e.config.UpdateBucket(e.ctx, &loggingpb.UpdateBucketRequest{Name: "projects/my-project/locations/global/buckets/_Required",
			Bucket: &loggingpb.LogBucket{RetentionDays: 500}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"retention_days"}}})), codes.FailedPrecondition},
		{"reserved ID", ignore(e.config.CreateBucket(e.ctx, &loggingpb.CreateBucketRequest{Parent: "projects/my-project/locations/global", BucketId: "_Mine"})), codes.InvalidArgument},
		{"duplicate", ignore(e.config.CreateBucket(e.ctx, &loggingpb.CreateBucketRequest{Parent: "projects/my-project/locations/europe-west1", BucketId: "audit"})), codes.AlreadyExists},
		{"too long", ignore(e.config.CreateBucket(e.ctx, &loggingpb.CreateBucketRequest{Parent: "projects/my-project/locations/global", BucketId: "x",
			Bucket: &loggingpb.LogBucket{RetentionDays: 4000}})), codes.InvalidArgument},
	} {
		if status.Code(c.err) != c.code {
			t.Errorf("%s: %v", c.name, c.err)
		}
	}

	// A view narrows a bucket; deleting the bucket removes its views and entries.
	if _, err := e.config.CreateBucket(e.ctx, &loggingpb.CreateBucketRequest{Parent: "projects/my-project/locations/global", BucketId: "scratch"}); err != nil {
		t.Fatal(err)
	}
	scratch := "projects/my-project/locations/global/buckets/scratch"
	if _, err := e.config.CreateSink(e.ctx, &loggingpb.CreateSinkRequest{Parent: "projects/" + project,
		Sink: &loggingpb.LogSink{Name: "scratch", Destination: "logging.googleapis.com/" + scratch}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.config.CreateView(e.ctx, &loggingpb.CreateViewRequest{Parent: scratch, ViewId: "errors", View: &loggingpb.LogView{Filter: `severity>=ERROR`}}); err != nil {
		t.Fatal(err)
	}
	e.write("app", logging.Entry{Payload: "boom", Severity: logging.Error}, logging.Entry{Payload: "ok"})
	if got := payloads(e.read("", resourceNames(scratch+"/views/errors"))); got != "boom" {
		t.Errorf("errors view: %s", got)
	}
	if err := e.config.DeleteBucket(e.ctx, &loggingpb.DeleteBucketRequest{Name: scratch}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.config.GetView(e.ctx, &loggingpb.GetViewRequest{Name: scratch + "/views/errors"}); status.Code(err) != codes.NotFound {
		t.Errorf("view after its bucket: %v", err)
	}
	if got := payloads(e.read(`textPayload="boom"`)); got != "boom" { // still in _Default
		t.Errorf("after deleting scratch: %s", got)
	}
	views, err := e.svc.ListViews(e.ctx, &loggingpb.ListViewsRequest{Parent: def})
	if err != nil || len(views.Views) != 2 {
		t.Errorf("_Default's views: %v %v", views, err)
	}
}

func TestMetrics(t *testing.T) {
	e := newEnv(t)
	m, err := e.svc.CreateLogMetric(e.ctx, &loggingpb.CreateLogMetricRequest{Parent: "projects/" + project, Metric: &loggingpb.LogMetric{Name: "errors", Filter: "severity>=ERROR"}})
	if err != nil {
		t.Fatal(err)
	}
	d := m.MetricDescriptor
	if d.Type != "logging.googleapis.com/user/errors" || d.MetricKind != metric.MetricDescriptor_DELTA || d.ValueType != metric.MetricDescriptor_INT64 || d.Unit != "1" {
		t.Errorf("descriptor: %v", d)
	}
	latency := &loggingpb.LogMetric{Name: "latency", Filter: `log_id("requests")`, ValueExtractor: "EXTRACT(jsonPayload.latency)"}
	if _, err := e.svc.CreateLogMetric(e.ctx, &loggingpb.CreateLogMetricRequest{Parent: "projects/" + project, Metric: latency}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("distribution without buckets: %v", err)
	}
	latency.BucketOptions = &distribution.Distribution_BucketOptions{Options: &distribution.Distribution_BucketOptions_ExponentialBuckets{
		ExponentialBuckets: &distribution.Distribution_BucketOptions_Exponential{NumFiniteBuckets: 10, GrowthFactor: 2, Scale: 1}}}
	got, err := e.svc.CreateLogMetric(e.ctx, &loggingpb.CreateLogMetricRequest{Parent: "projects/" + project, Metric: latency})
	if err != nil || got.MetricDescriptor.ValueType != metric.MetricDescriptor_DISTRIBUTION {
		t.Errorf("distribution: %v %v", got, err)
	}
	// Update creates a missing metric, and keeps an existing one's creation time.
	e.clock.step(time.Hour)
	upd, err := e.svc.UpdateLogMetric(e.ctx, &loggingpb.UpdateLogMetricRequest{MetricName: "projects/my-project/metrics/errors", Metric: &loggingpb.LogMetric{Filter: "severity>=CRITICAL"}})
	if err != nil || upd.Filter != "severity>=CRITICAL" || !upd.CreateTime.AsTime().Equal(m.CreateTime.AsTime()) || upd.UpdateTime.AsTime().Equal(m.CreateTime.AsTime()) {
		t.Errorf("update: %v %v", upd, err)
	}
	if _, err := e.svc.UpdateLogMetric(e.ctx, &loggingpb.UpdateLogMetricRequest{MetricName: "projects/my-project/metrics/new", Metric: &loggingpb.LogMetric{Filter: "x"}}); err != nil {
		t.Errorf("update creating: %v", err)
	}
	list, _ := e.svc.ListLogMetrics(e.ctx, &loggingpb.ListLogMetricsRequest{Parent: "projects/" + project})
	if len(list.GetMetrics()) != 3 {
		t.Errorf("metrics: %v", list)
	}
	if _, err := e.svc.DeleteLogMetric(e.ctx, &loggingpb.DeleteLogMetricRequest{MetricName: "projects/my-project/metrics/new"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.GetLogMetric(e.ctx, &loggingpb.GetLogMetricRequest{MetricName: "projects/my-project/metrics/new"}); status.Code(err) != codes.NotFound {
		t.Errorf("after delete: %v", err)
	}
}

// A log-based metric's samples: the entries it matches in a time range,
// with labels and values extracted.
func TestMetricSamples(t *testing.T) {
	e := newEnv(t)
	start := e.clock.now()
	e.write("payments", logging.Entry{Payload: map[string]any{"reason": "insufficient_funds", "latency": 0.25}, Severity: logging.Error},
		logging.Entry{Payload: map[string]any{"reason": "expired card", "latency": "1.5"}, Severity: logging.Error},
		logging.Entry{Payload: map[string]any{"reason": "fine"}, Severity: logging.Info},
		logging.Entry{Payload: map[string]any{"message": "no latency"}, Severity: logging.Error})
	e.clock.step(time.Minute)
	e.write("payments", logging.Entry{Payload: map[string]any{"reason": "later", "latency": 3}, Severity: logging.Error})

	if _, err := e.svc.CreateLogMetric(e.ctx, &loggingpb.CreateLogMetricRequest{Parent: "projects/" + project, Metric: &loggingpb.LogMetric{
		Name: "payment-errors", Filter: `log_id("payments") severity>=ERROR`,
		LabelExtractors: map[string]string{"reason": "EXTRACT(jsonPayload.reason)", "first_word": `REGEXP_EXTRACT(jsonPayload.reason, "^(\\w+)")`}}}); err != nil {
		t.Fatal(err)
	}
	_, got, err := e.svc.MetricSamples(project, "payment-errors", start, start.Add(time.Minute))
	if err != nil || len(got) != 3 {
		t.Fatalf("counter samples in the first minute: %v %v", got, err)
	}
	if got[0].Value != 1 || got[0].Labels["reason"] != "insufficient_funds" || got[1].Labels["first_word"] != "expired" || got[0].Resource.GetType() != "global" {
		t.Errorf("counter samples: %+v", got)
	}

	latency := &loggingpb.LogMetric{Name: "latency", Filter: `log_id("payments")`, ValueExtractor: "EXTRACT(jsonPayload.latency)",
		BucketOptions: &distribution.Distribution_BucketOptions{Options: &distribution.Distribution_BucketOptions_LinearBuckets{
			LinearBuckets: &distribution.Distribution_BucketOptions_Linear{NumFiniteBuckets: 4, Width: 1}}}}
	if _, err := e.svc.CreateLogMetric(e.ctx, &loggingpb.CreateLogMetricRequest{Parent: "projects/" + project, Metric: latency}); err != nil {
		t.Fatal(err)
	}
	_, got, err = e.svc.MetricSamples(project, "latency", start, start.Add(2*time.Minute))
	var values []float64
	for _, s := range got {
		values = append(values, s.Value)
	}
	if err != nil || fmt.Sprint(values) != "[0.25 1.5 3]" {
		t.Errorf("distribution values (entries without one skipped): %v %v", values, err)
	}

	for _, bad := range []string{"jsonPayload.reason", `REGEXP_EXTRACT(jsonPayload.reason, "no group")`, "EXTRACT()"} {
		_, err := e.svc.CreateLogMetric(e.ctx, &loggingpb.CreateLogMetricRequest{Parent: "projects/" + project, Metric: &loggingpb.LogMetric{
			Name: "bad", Filter: "severity>=ERROR", LabelExtractors: map[string]string{"x": bad}}})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("extractor %s: %v", bad, err)
		}
	}
}

// A tail gets new entries that match its filter, as they're written.
func TestTail(t *testing.T) {
	e := newEnv(t)
	c, err := vkit.NewClient(e.ctx, option.WithEndpoint(e.addr), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	e.write("app", logging.Entry{Payload: "before the tail"})
	ctx, cancel := context.WithTimeout(e.ctx, 30*time.Second) // backstop
	defer cancel()
	stream, err := c.TailLogEntries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&loggingpb.TailLogEntriesRequest{ResourceNames: []string{"projects/" + project}, Filter: "severity>=WARNING"}); err != nil {
		t.Fatal(err)
	}
	// The tail is registered once the service has it; write until the
	// first entry arrives, then check what follows.
	got := make(chan string, 100)
	go func() {
		for {
			res, err := stream.Recv()
			if err != nil {
				close(got)
				return
			}
			for _, en := range res.Entries {
				got <- en.GetTextPayload()
			}
		}
	}()
	waitTail(t, e.svc)
	e.write("app", logging.Entry{Payload: "info", Severity: logging.Info}, logging.Entry{Payload: "warning", Severity: logging.Warning})
	e.writeDirect(&loggingpb.LogEntry{LogName: "projects/my-project/logs/run.googleapis.com%2Fstderr", Payload: &loggingpb.LogEntry_TextPayload{TextPayload: "panic"}, Severity: 500})
	for _, want := range []string{"warning", "panic"} {
		if g := <-got; g != want {
			t.Errorf("tail got %q, want %q", g, want)
		}
	}
	if _, err := c.TailLogEntries(ctx); err != nil {
		t.Fatal(err)
	}
}

// waitTail waits until the service has registered a tail stream: the
// stream's first message is handled on the server's own goroutine.
func waitTail(t *testing.T, s *Service) {
	t.Helper()
	backstop := time.Now().Add(30 * time.Second)
	for {
		s.mu.Lock()
		n := len(s.tails)
		s.mu.Unlock()
		if n > 0 {
			return
		}
		if time.Now().After(backstop) {
			t.Fatal("the tail never registered")
		}
		time.Sleep(time.Millisecond) // polling for server-side state; the backstop bounds it
	}
}

// writeDirect writes through the service, as gcp-local's own services do.
func (e *env) writeDirect(entries ...*loggingpb.LogEntry) {
	e.svc.Write(entries...)
}
