package pubsub

// Export subscriptions through the Go client, against the real service in
// process. BigQuery and Cloud Storage are fakes of the interfaces the
// service writes to (the real ones are in the Terraform acceptance test).
// Time is the stepped clock: a file's duration passes when the test says so.

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/6cclab/stackyard/pkg/gcp/bigquery"
)

type fakeBQ struct {
	mu     sync.Mutex
	cols   map[string][]bigquery.Column
	rows   map[string][]map[string]any
	reject error // what InsertRows answers, when set
}

func (f *fakeBQ) TableColumns(_ context.Context, table string) ([]bigquery.Column, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.cols[table]
	if !ok {
		return nil, bigquery.ErrTableNotFound
	}
	return c, nil
}

func (f *fakeBQ) InsertRows(_ context.Context, table string, rows []map[string]any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reject != nil {
		return f.reject
	}
	f.rows[table] = append(f.rows[table], rows...)
	return nil
}

func (f *fakeBQ) table(name string, cols ...bigquery.Column) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cols[name] = cols
}

func (f *fakeBQ) tableRows(name string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.rows[name]...)
}

type fakeStore struct {
	mu      sync.Mutex
	buckets map[string]bool
	objects map[string]string // "bucket/name" -> body
}

func (f *fakeStore) WriteObject(bucket, name, _ string, r io.Reader) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.buckets[bucket] {
		return ErrNotFound
	}
	b, _ := io.ReadAll(r)
	f.objects[bucket+"/"+name] = string(b)
	return nil
}

func (f *fakeStore) names() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for n := range f.objects {
		out = append(out, n)
	}
	return out
}

func (f *fakeStore) body(name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.objects[name]
}

// eventually waits for an outcome. The deadline is a backstop for a hang.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("gave up waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

type exportEnv struct {
	*emulator
	bq    *fakeBQ
	store *fakeStore
}

func newExportEnv(t *testing.T) *exportEnv {
	e := &exportEnv{emulator: newEmulator(t), bq: &fakeBQ{cols: map[string][]bigquery.Column{}, rows: map[string][]map[string]any{}},
		store: &fakeStore{buckets: map[string]bool{"bkt": true}, objects: map[string]string{}}}
	e.svc.SetBigQuery(e.bq)
	e.svc.SetStorage(e.store)
	e.topic("tpc")
	return e
}

func (e *exportEnv) create(s *pubsubpb.Subscription) (*pubsubpb.Subscription, error) {
	s.Name, s.Topic = subName("xsub"), topicName("tpc")
	return e.client.SubscriptionAdminClient.CreateSubscription(context.Background(), s)
}

func (e *exportEnv) get() *pubsubpb.Subscription {
	e.t.Helper()
	s, err := e.client.SubscriptionAdminClient.GetSubscription(context.Background(), &pubsubpb.GetSubscriptionRequest{Subscription: subName("xsub")})
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

// backlog is the messages the subscription still holds.
func (e *exportEnv) backlog() int {
	e.svc.mu.Lock()
	defer e.svc.mu.Unlock()
	var n int
	db, _ := e.svc.db(project)
	db.QueryRow(`SELECT COUNT(*) FROM pubsub_deliveries WHERE subscription = ?`, subName("xsub")).Scan(&n)
	return n
}

func (e *exportEnv) bqState() pubsubpb.BigQueryConfig_State { return e.get().BigqueryConfig.State }
func (e *exportEnv) gcsState() pubsubpb.CloudStorageConfig_State {
	return e.get().CloudStorageConfig.State
}

var dataCol = bigquery.Column{Name: "data", Type: "STRING"}

func TestBigQuerySubscriptionWritesDataAndAcks(t *testing.T) {
	e := newExportEnv(t)
	e.bq.table("p.d.t", dataCol)
	sub, err := e.create(&pubsubpb.Subscription{BigqueryConfig: &pubsubpb.BigQueryConfig{Table: "p.d.t"}})
	if err != nil || sub.BigqueryConfig.State != pubsubpb.BigQueryConfig_ACTIVE {
		t.Fatalf("create: %v %v", sub, err)
	}
	e.publish("tpc", &pubsub.Message{Data: []byte("one")}, &pubsub.Message{Data: []byte("two")})
	eventually(t, "two rows", func() bool { return len(e.bq.tableRows("p.d.t")) == 2 })
	eventually(t, "the backlog to empty", func() bool { return e.backlog() == 0 })
	got := e.bq.tableRows("p.d.t")
	if got[0]["data"] != "one" || got[1]["data"] != "two" {
		t.Fatalf("rows %v", got)
	}
	// Written messages don't come back when their leases would have run out.
	e.advance(time.Hour)
	if e.backlog() != 0 || len(e.bq.tableRows("p.d.t")) != 2 {
		t.Fatalf("redelivered: backlog %d, rows %d", e.backlog(), len(e.bq.tableRows("p.d.t")))
	}
}

func TestBigQueryWritesMetadataColumns(t *testing.T) {
	e := newExportEnv(t)
	e.bq.table("p.d.t", dataCol, bigquery.Column{Name: "subscription_name", Type: "STRING"}, bigquery.Column{Name: "message_id", Type: "STRING"},
		bigquery.Column{Name: "publish_time", Type: "TIMESTAMP"}, bigquery.Column{Name: "attributes", Type: "JSON"})
	e.create(&pubsubpb.Subscription{BigqueryConfig: &pubsubpb.BigQueryConfig{Table: "p.d.t", WriteMetadata: true}})
	ids := e.publish("tpc", &pubsub.Message{Data: []byte("x"), Attributes: map[string]string{"k": "v"}})
	eventually(t, "a row", func() bool { return len(e.bq.tableRows("p.d.t")) == 1 })
	r := e.bq.tableRows("p.d.t")[0]
	if r["subscription_name"] != subName("xsub") || r["message_id"] != ids[0] || r["publish_time"] != "2026-12-03T12:00:00Z" || r["attributes"] != `{"k":"v"}` {
		t.Fatalf("row %v", r)
	}
}

func TestBigQueryUsesTheTablesSchema(t *testing.T) {
	e := newExportEnv(t)
	e.bq.table("p.d.t", bigquery.Column{Name: "name", Type: "STRING"}, bigquery.Column{Name: "age", Type: "INTEGER"})
	e.create(&pubsubpb.Subscription{BigqueryConfig: &pubsubpb.BigQueryConfig{Table: "p.d.t", UseTableSchema: true, DropUnknownFields: true}})
	e.publish("tpc", &pubsub.Message{Data: []byte(`{"name":"ann","age":3,"extra":"x"}`)})
	eventually(t, "a row", func() bool { return len(e.bq.tableRows("p.d.t")) == 1 })
	r := e.bq.tableRows("p.d.t")[0]
	if len(r) != 2 || r["name"] != "ann" || fmt.Sprint(r["age"]) != "3" {
		t.Fatalf("row %v", r)
	}
}

func TestBigQueryUsesTheTopicsSchema(t *testing.T) {
	e := newExportEnv(t)
	c := e.schemaClient()
	e.createSchema(c, "orders", pubsubpb.Schema_AVRO, avroV2)
	if err := e.topicWithSchema("typed", &pubsubpb.SchemaSettings{Schema: schemaName("orders"), Encoding: pubsubpb.Encoding_JSON}); err != nil {
		t.Fatal(err)
	}
	e.bq.table("p.d.t", bigquery.Column{Name: "id", Type: "STRING"}, bigquery.Column{Name: "qty", Type: "INTEGER"})
	_, err := e.client.SubscriptionAdminClient.CreateSubscription(context.Background(), &pubsubpb.Subscription{
		Name: subName("xsub"), Topic: topicName("typed"), BigqueryConfig: &pubsubpb.BigQueryConfig{Table: "p.d.t", UseTopicSchema: true}})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.publishRaw("typed", &pubsubpb.PubsubMessage{Data: []byte(`{"id":"a1","qty":4}`)}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a row", func() bool { return len(e.bq.tableRows("p.d.t")) == 1 })
	r := e.bq.tableRows("p.d.t")[0]
	if r["id"] != "a1" || fmt.Sprint(r["qty"]) != "4" {
		t.Fatalf("row %v", r)
	}
	// A table with a column fewer can't take the message, and says so.
	e.bq.table("p.d.t", bigquery.Column{Name: "id", Type: "STRING"})
	e.publishRaw("typed", &pubsubpb.PubsubMessage{Data: []byte(`{"id":"b2","qty":5}`)})
	eventually(t, "SCHEMA_MISMATCH", func() bool { return e.bqState() == pubsubpb.BigQueryConfig_SCHEMA_MISMATCH })
}

func TestBigQueryTopicSchemaNeedsATopicSchema(t *testing.T) {
	e := newExportEnv(t)
	_, err := e.create(&pubsubpb.Subscription{BigqueryConfig: &pubsubpb.BigQueryConfig{Table: "p.d.t", UseTopicSchema: true}})
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "has no schema") {
		t.Fatalf("got %v", err)
	}
}

func TestBigQueryMissingTableKeepsMessagesUntilItExists(t *testing.T) {
	e := newExportEnv(t)
	e.create(&pubsubpb.Subscription{BigqueryConfig: &pubsubpb.BigQueryConfig{Table: "p.d.t"}})
	e.publish("tpc", &pubsub.Message{Data: []byte("kept")})
	eventually(t, "NOT_FOUND", func() bool { return e.bqState() == pubsubpb.BigQueryConfig_NOT_FOUND })
	if e.backlog() != 1 {
		t.Fatalf("backlog %d, want the message kept", e.backlog())
	}
	e.bq.table("p.d.t", dataCol)
	e.advance(5 * time.Second) // inside the retry backoff
	if len(e.bq.tableRows("p.d.t")) != 0 {
		t.Fatal("retried before the backoff ended")
	}
	e.advance(10 * time.Second)
	eventually(t, "the row", func() bool { return len(e.bq.tableRows("p.d.t")) == 1 })
	eventually(t, "ACTIVE again", func() bool { return e.bqState() == pubsubpb.BigQueryConfig_ACTIVE })
	eventually(t, "an empty backlog", func() bool { return e.backlog() == 0 })
}

func TestBigQueryBadMessageStaysAndOthersGo(t *testing.T) {
	e := newExportEnv(t)
	e.bq.table("p.d.t", bigquery.Column{Name: "name", Type: "STRING"})
	e.create(&pubsubpb.Subscription{BigqueryConfig: &pubsubpb.BigQueryConfig{Table: "p.d.t", UseTableSchema: true}})
	e.publish("tpc", &pubsub.Message{Data: []byte(`{"name":"good"}`)}, &pubsub.Message{Data: []byte(`{"name":"x","other":1}`)}, &pubsub.Message{Data: []byte(`not json`)})
	eventually(t, "the good row", func() bool { return len(e.bq.tableRows("p.d.t")) == 1 })
	eventually(t, "SCHEMA_MISMATCH", func() bool { return e.bqState() == pubsubpb.BigQueryConfig_SCHEMA_MISMATCH })
	if e.backlog() != 2 {
		t.Fatalf("backlog %d, want the two bad messages", e.backlog())
	}
}

func TestBigQueryRejectedRowsReportMismatch(t *testing.T) {
	e := newExportEnv(t)
	e.bq.table("p.d.t", dataCol)
	e.bq.reject = fmt.Errorf("%w: no such field", bigquery.ErrRowsRejected)
	e.create(&pubsubpb.Subscription{BigqueryConfig: &pubsubpb.BigQueryConfig{Table: "p.d.t"}})
	e.publish("tpc", &pubsub.Message{Data: []byte("x")})
	eventually(t, "SCHEMA_MISMATCH", func() bool { return e.bqState() == pubsubpb.BigQueryConfig_SCHEMA_MISMATCH })
	if e.backlog() != 1 {
		t.Fatalf("backlog %d", e.backlog())
	}
}

func TestBigQuerySubscriptionWaitsForBigQuery(t *testing.T) {
	e := newExportEnv(t)
	e.svc.SetBigQuery(nil)
	e.create(&pubsubpb.Subscription{BigqueryConfig: &pubsubpb.BigQueryConfig{Table: "p.d.t"}})
	e.publish("tpc", &pubsub.Message{Data: []byte("x")})
	e.svc.Wake()
	if e.backlog() != 1 || e.bqState() != pubsubpb.BigQueryConfig_ACTIVE {
		t.Fatalf("backlog %d, state %v", e.backlog(), e.bqState())
	}
	e.bq.table("p.d.t", dataCol)
	e.svc.SetBigQuery(e.bq)
	eventually(t, "the row", func() bool { return len(e.bq.tableRows("p.d.t")) == 1 })
}

func gcs(c *pubsubpb.CloudStorageConfig) *pubsubpb.Subscription {
	return &pubsubpb.Subscription{CloudStorageConfig: c}
}

func TestStorageSubscriptionBatchesByDuration(t *testing.T) {
	e := newExportEnv(t)
	e.create(gcs(&pubsubpb.CloudStorageConfig{Bucket: "bkt", FilenamePrefix: "in/", FilenameSuffix: ".log", FilenameDatetimeFormat: "YYYY-MM-DD_hh-mm-ss", MaxDuration: durationpb.New(2 * time.Minute)}))
	e.publish("tpc", &pubsub.Message{Data: []byte("a")}, &pubsub.Message{Data: []byte("b")})
	eventually(t, "the messages to be batched", func() bool { return e.backlog() == 2 })
	e.advance(time.Minute)
	e.svc.Wake()
	if n := e.store.names(); len(n) != 0 {
		t.Fatalf("written before max_duration: %v", n)
	}
	e.publish("tpc", &pubsub.Message{Data: []byte("c")})
	e.advance(61 * time.Second) // two minutes after the first message
	eventually(t, "one object", func() bool { return len(e.store.names()) == 1 })
	name := e.store.names()[0]
	if !strings.HasPrefix(name, "bkt/in/2026-12-03_12-00-00_") || !strings.HasSuffix(name, ".log") {
		t.Fatalf("object name %q", name)
	}
	if got := e.store.body(name); got != "a\nb\nc\n" {
		t.Fatalf("body %q", got)
	}
	eventually(t, "an empty backlog", func() bool { return e.backlog() == 0 })
}

func TestStorageSubscriptionCutsFilesAtMaxBytes(t *testing.T) {
	e := newExportEnv(t)
	e.create(gcs(&pubsubpb.CloudStorageConfig{Bucket: "bkt", MaxBytes: 1000}))
	big := strings.Repeat("x", 600)
	e.publish("tpc", &pubsub.Message{Data: []byte(big)}, &pubsub.Message{Data: []byte(big)}, &pubsub.Message{Data: []byte("tail")})
	eventually(t, "a file of the first two", func() bool { return len(e.store.names()) == 1 })
	if got := e.store.body(e.store.names()[0]); got != big+"\n"+big+"\n" {
		t.Fatalf("body of %d bytes", len(got))
	}
	if e.backlog() != 1 {
		t.Fatalf("backlog %d, want the tail waiting for its file", e.backlog())
	}
}

func TestStorageSubscriptionWritesAvro(t *testing.T) {
	e := newExportEnv(t)
	e.create(gcs(&pubsubpb.CloudStorageConfig{Bucket: "bkt", MaxMessages: 1000,
		OutputFormat: &pubsubpb.CloudStorageConfig_AvroConfig_{AvroConfig: &pubsubpb.CloudStorageConfig_AvroConfig{WriteMetadata: true}}}))
	e.publish("tpc", &pubsub.Message{Data: []byte("a")})
	eventually(t, "batched", func() bool { return e.backlog() == 1 })
	e.advance(5 * time.Minute)
	eventually(t, "an object", func() bool { return len(e.store.names()) == 1 })
	rows := readAvro(t, []byte(e.store.body(e.store.names()[0])))
	if len(rows) != 1 || string(rows[0]["data"].([]byte)) != "a" || rows[0]["subscription_name"] != subName("xsub") {
		t.Fatalf("rows %v", rows)
	}
}

func TestStorageSubscriptionFlushesOnStop(t *testing.T) {
	e := newExportEnv(t)
	e.create(gcs(&pubsubpb.CloudStorageConfig{Bucket: "bkt"}))
	e.publish("tpc", &pubsub.Message{Data: []byte("last")})
	eventually(t, "batched", func() bool { return e.backlog() == 1 })
	e.stop()
	names := e.store.names()
	if len(names) != 1 || e.store.body(names[0]) != "last\n" {
		t.Fatalf("objects %v", names)
	}
}

func TestStorageMissingBucketKeepsMessages(t *testing.T) {
	e := newExportEnv(t)
	e.create(gcs(&pubsubpb.CloudStorageConfig{Bucket: "later", MaxBytes: 1000}))
	e.publish("tpc", &pubsub.Message{Data: []byte(strings.Repeat("y", 1000))})
	eventually(t, "NOT_FOUND", func() bool { return e.gcsState() == pubsubpb.CloudStorageConfig_NOT_FOUND })
	if e.backlog() != 1 {
		t.Fatalf("backlog %d", e.backlog())
	}
	e.store.mu.Lock()
	e.store.buckets["later"] = true
	e.store.mu.Unlock()
	e.advance(11 * time.Second)
	eventually(t, "the object", func() bool { return len(e.store.names()) == 1 })
	eventually(t, "ACTIVE again", func() bool { return e.gcsState() == pubsubpb.CloudStorageConfig_ACTIVE })
}

func TestExportSubscriptionsRefuseOtherDelivery(t *testing.T) {
	e := newExportEnv(t)
	e.bq.table("p.d.t", dataCol)
	e.create(&pubsubpb.Subscription{BigqueryConfig: &pubsubpb.BigQueryConfig{Table: "p.d.t"}})
	_, err := e.client.SubscriptionAdminClient.Pull(context.Background(), &pubsubpb.PullRequest{Subscription: subName("xsub"), MaxMessages: 1, ReturnImmediately: true})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "BigQuery") {
		t.Errorf("pull: %v", err)
	}
	stream, err := e.client.SubscriptionAdminClient.StreamingPull(context.Background())
	if err == nil {
		err = stream.Send(&pubsubpb.StreamingPullRequest{Subscription: subName("xsub"), StreamAckDeadlineSeconds: 10})
		if err == nil {
			_, err = stream.Recv()
		}
	}
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("streaming pull: %v", err)
	}
	err = e.client.SubscriptionAdminClient.ModifyPushConfig(context.Background(), &pubsubpb.ModifyPushConfigRequest{
		Subscription: subName("xsub"), PushConfig: &pubsubpb.PushConfig{PushEndpoint: "http://localhost:1/"}})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("push: %v", err)
	}
	if _, err := e.client.SubscriptionAdminClient.CreateSubscription(context.Background(), &pubsubpb.Subscription{
		Name: subName("both"), Topic: topicName("tpc"), PushConfig: &pubsubpb.PushConfig{PushEndpoint: "http://localhost:1/"},
		CloudStorageConfig: &pubsubpb.CloudStorageConfig{Bucket: "bkt"}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("push and storage: %v", err)
	}
}
