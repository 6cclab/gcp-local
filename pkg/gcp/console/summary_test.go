package console

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	btadminpb "cloud.google.com/go/bigtable/admin/apiv2/adminpb"
	fsadminpb "cloud.google.com/go/firestore/apiv1/admin/adminpb"
	"cloud.google.com/go/functions/apiv2/functionspb"
	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/redis/apiv1/redispb"
	"cloud.google.com/go/run/apiv2/runpb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"

	"github.com/6cclab/stackyard/pkg/containers/containerstest"
	"github.com/6cclab/stackyard/pkg/gcp/artifactregistry"
	"github.com/6cclab/stackyard/pkg/gcp/bigquery"
	"github.com/6cclab/stackyard/pkg/gcp/bigtable"
	"github.com/6cclab/stackyard/pkg/gcp/cloudsql"
	"github.com/6cclab/stackyard/pkg/gcp/compute"
	"github.com/6cclab/stackyard/pkg/gcp/datastore"
	"github.com/6cclab/stackyard/pkg/gcp/dns"
	"github.com/6cclab/stackyard/pkg/gcp/eventarc"
	"github.com/6cclab/stackyard/pkg/gcp/events"
	"github.com/6cclab/stackyard/pkg/gcp/firestore"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iam"
	"github.com/6cclab/stackyard/pkg/gcp/kms"
	"github.com/6cclab/stackyard/pkg/gcp/logging"
	"github.com/6cclab/stackyard/pkg/gcp/monitoring"
	"github.com/6cclab/stackyard/pkg/gcp/pubsub"
	"github.com/6cclab/stackyard/pkg/gcp/redis"
	"github.com/6cclab/stackyard/pkg/gcp/run"
	"github.com/6cclab/stackyard/pkg/gcp/scheduler"
	"github.com/6cclab/stackyard/pkg/gcp/secretmanager"
	"github.com/6cclab/stackyard/pkg/gcp/spanner"
	"github.com/6cclab/stackyard/pkg/gcp/storage"
	"github.com/6cclab/stackyard/pkg/gcp/tasks"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"cloud.google.com/go/cloudtasks/apiv2/cloudtaskspb"
	"cloud.google.com/go/eventarc/apiv1/eventarcpb"
	"cloud.google.com/go/kms/apiv1/kmspb"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"cloud.google.com/go/scheduler/apiv1/schedulerpb"
	"google.golang.org/genproto/googleapis/api/metric"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	ltype "google.golang.org/genproto/googleapis/logging/type"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// answersOK is a Redis server that answers every command with OK.
type answersOK struct{}

func (answersOK) Do(context.Context, string, string, ...string) (string, error) { return "OK", nil }

// waitFor waits for background work; the deadline is a backstop.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// sqlServer is a database server with no databases but its own.
type sqlServer struct{ cloudsql.Server }

func (sqlServer) Databases(context.Context) ([]cloudsql.Database, error) {
	return []cloudsql.Database{{Name: "postgres"}}, nil
}
func (sqlServer) Close() error { return nil }

func get(t *testing.T, h http.Handler, method, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	body, _ := io.ReadAll(rec.Result().Body)
	return rec.Code, string(body)
}

func TestSummary(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := storage.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ps, err := pubsub.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()
	sm, err := secretmanager.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sm.Close()
	ia, err := iam.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ia.Close()

	// Seed one of each, through the services' own APIs.
	if err := st.EnsureBucket("my-project", "my-project-data", "EU"); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	st.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/upload/storage/v1/b/my-project-data/o?uploadType=media&name=reports/q1.csv", strings.NewReader("a,b\n1,2\n")))
	if rec.Code != 200 {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}
	ps.CreateTopic(ctx, &pubsubpb.Topic{Name: "projects/my-project/topics/orders"})
	ps.CreateSubscription(ctx, &pubsubpb.Subscription{Name: "projects/my-project/subscriptions/orders-worker", Topic: "projects/my-project/topics/orders"})
	ps.Publish(ctx, &pubsubpb.PublishRequest{Topic: "projects/my-project/topics/orders", Messages: []*pubsubpb.PubsubMessage{{Data: []byte("1")}, {Data: []byte("2")}}})
	sec, err := sm.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: "projects/my-project", SecretId: "db-password", Secret: &secretmanagerpb.Secret{
		Replication: &secretmanagerpb.Replication{Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}}}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"first-value", "hunter2-do-not-show"} {
		sm.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: sec.Name, Payload: &secretmanagerpb.SecretPayload{Data: []byte(v)}})
	}
	ia.CreateServiceAccount(ctx, &adminpb.CreateServiceAccountRequest{Name: "projects/my-project", AccountId: "app-runner", ServiceAccount: &adminpb.ServiceAccount{DisplayName: "App runner"}})

	rs, err := run.Open(dir, run.Options{BaseURL: "http://localhost:9006", Runtime: containerstest.New()})
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	op, err := rs.CreateService(ctx, &runpb.CreateServiceRequest{Parent: "projects/my-project/locations/europe-west1", ServiceId: "web",
		Service: &runpb.Service{Template: &runpb.RevisionTemplate{Containers: []*runpb.Container{{Image: "example.com/web:1"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if done, err := rs.WaitOperation(ctx, &longrunningpb.WaitOperationRequest{Name: op.Name}); err != nil || !done.Done {
		t.Fatalf("deploy: %v %v", done, err)
	}

	jop, err := rs.CreateJob(ctx, &runpb.CreateJobRequest{Parent: "projects/my-project/locations/europe-west1", JobId: "reindex",
		Job: &runpb.Job{Template: &runpb.ExecutionTemplate{TaskCount: 2, Template: &runpb.TaskTemplate{Containers: []*runpb.Container{{Image: "example.com/reindex:1"}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if done, err := rs.WaitOperation(ctx, &longrunningpb.WaitOperationRequest{Name: jop.Name}); err != nil || !done.Done {
		t.Fatalf("create job: %v %v", done, err)
	}
	rop, err := rs.RunJob(ctx, &runpb.RunJobRequest{Name: "projects/my-project/locations/europe-west1/jobs/reindex"})
	if err != nil {
		t.Fatal(err)
	}
	ran, err := rs.WaitOperation(ctx, &longrunningpb.WaitOperationRequest{Name: rop.Name})
	if err != nil || !ran.Done {
		t.Fatalf("run job: %v %v", ran, err)
	}
	execution := &runpb.Execution{}
	rop.Metadata.UnmarshalTo(execution)

	fs, err := firestore.Open(dir, firestore.Options{Runtime: containerstest.New(), ExportDelay: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	if _, err := fs.CreateDatabase(ctx, &fsadminpb.CreateDatabaseRequest{Parent: "projects/my-project", DatabaseId: "orders-db",
		Database: &fsadminpb.Database{LocationId: "eur3"}}); err != nil {
		t.Fatal(err)
	}

	bt, err := bigtable.Open(dir, bigtable.Options{Runtime: containerstest.New()})
	if err != nil {
		t.Fatal(err)
	}
	defer bt.Close()
	if _, err := bt.CreateInstance(ctx, &btadminpb.CreateInstanceRequest{Parent: "projects/my-project", InstanceId: "orders-bt",
		Instance: &btadminpb.Instance{DisplayName: "Orders", Type: btadminpb.Instance_PRODUCTION},
		Clusters: map[string]*btadminpb.Cluster{"orders-bt-c1": {Location: "projects/my-project/locations/europe-west1-b", ServeNodes: 1}}}); err != nil {
		t.Fatal(err)
	}
	ds, err := datastore.Open(dir, datastore.Options{Runtime: containerstest.New(), ExportDelay: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer ds.Close()

	lbs, err := compute.Open(dir, compute.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer lbs.Close()
	ch, err := lbs.Handler()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range [][2]string{
		{"backendBuckets", `{"name":"site","bucketName":"my-project-data"}`},
		{"urlMaps", `{"name":"web","defaultService":"global/backendBuckets/site","hostRules":[{"hosts":["shop.example.com"],"pathMatcher":"m"}],"pathMatchers":[{"name":"m","defaultService":"global/backendBuckets/site"}]}`},
		{"targetHttpsProxies", `{"name":"web","urlMap":"global/urlMaps/web"}`},
		{"forwardingRules", `{"name":"web-https","target":"global/targetHttpsProxies/web"}`},
	} {
		rec := httptest.NewRecorder()
		ch.ServeHTTP(rec, httptest.NewRequest("POST", "/compute/v1/projects/my-project/global/"+c[0], strings.NewReader(c[1])))
		if rec.Code != 200 {
			t.Fatalf("create %s: %d %s", c[0], rec.Code, rec.Body)
		}
	}
	lbURL := lbs.LoadBalancers("my-project")[0].URL

	tq, err := tasks.Open(dir, tasks.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer tq.Close()
	if _, err := tq.CreateQueue(ctx, &cloudtaskspb.CreateQueueRequest{Parent: "projects/my-project/locations/europe-west1",
		Queue: &cloudtaskspb.Queue{Name: "projects/my-project/locations/europe-west1/queues/emails"}}); err != nil {
		t.Fatal(err)
	}
	tq.PauseQueue(ctx, &cloudtaskspb.PauseQueueRequest{Name: "projects/my-project/locations/europe-west1/queues/emails"})
	for i := 0; i < 2; i++ {
		tq.CreateTask(ctx, &cloudtaskspb.CreateTaskRequest{Parent: "projects/my-project/locations/europe-west1/queues/emails",
			Task: &cloudtaskspb.Task{MessageType: &cloudtaskspb.Task_HttpRequest{HttpRequest: &cloudtaskspb.HttpRequest{Url: "http://localhost:1/x"}}}})
	}

	sc, err := scheduler.Open(dir, scheduler.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()
	if _, err := sc.CreateJob(ctx, &schedulerpb.CreateJobRequest{Parent: "projects/my-project/locations/europe-west1", Job: &schedulerpb.Job{
		Name: "projects/my-project/locations/europe-west1/jobs/nightly-report", Schedule: "0 3 * * *", TimeZone: "Europe/Lisbon",
		Target: &schedulerpb.Job_PubsubTarget{PubsubTarget: &schedulerpb.PubsubTarget{TopicName: "projects/my-project/topics/orders", Data: []byte("x")}},
	}}); err != nil {
		t.Fatal(err)
	}

	ar, err := artifactregistry.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ar.Close()
	for id, format := range map[string]artifactregistrypb.Repository_Format{"containers": artifactregistrypb.Repository_DOCKER, "js": artifactregistrypb.Repository_NPM} {
		if _, err := ar.CreateRepository(ctx, &artifactregistrypb.CreateRepositoryRequest{Parent: "projects/my-project/locations/europe-west1", RepositoryId: id,
			Repository: &artifactregistrypb.Repository{Format: format}}); err != nil {
			t.Fatal(err)
		}
	}

	ea, err := eventarc.Open(dir, eventarc.Options{BaseURL: "http://localhost:9013", Events: events.Plumbing{PubSub: ps}, Run: rs})
	if err != nil {
		t.Fatal(err)
	}
	defer ea.Close()
	if _, err := ea.CreateTrigger(ctx, &eventarcpb.CreateTriggerRequest{Parent: "projects/my-project/locations/europe-west1", TriggerId: "orders-to-web",
		Trigger: &eventarcpb.Trigger{EventFilters: []*eventarcpb.EventFilter{{Attribute: "type", Value: events.PubSubPublished}},
			Destination: &eventarcpb.Destination{Descriptor_: &eventarcpb.Destination_CloudRun{CloudRun: &eventarcpb.CloudRun{Service: "web", Path: "/events"}}},
			Transport:   &eventarcpb.Transport{Intermediary: &eventarcpb.Transport_Pubsub{Pubsub: &eventarcpb.Pubsub{Topic: "projects/my-project/topics/orders"}}}}}); err != nil {
		t.Fatal(err)
	}

	rd, err := redis.Open(dir, redis.Options{Runtime: containerstest.New(), Client: answersOK{}})
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	if _, err := rd.CreateInstance(ctx, &redispb.CreateInstanceRequest{Parent: "projects/my-project/locations/europe-west1", InstanceId: "sessions",
		Instance: &redispb.Instance{MemorySizeGb: 2, RedisVersion: "REDIS_7_0", Tier: redispb.Instance_STANDARD_HA}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the Redis instance to be ready", func() bool { return strings.Contains(rd.Summaries("my-project")[0].State, "ready") })

	lg, err := logging.Open(dir, logging.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer lg.Close()
	lg.Write(&loggingpb.LogEntry{LogName: "projects/my-project/logs/run.googleapis.com%2Fstderr", Severity: ltype.LogSeverity_ERROR,
		Payload: &loggingpb.LogEntry_TextPayload{TextPayload: "panic: card <declined>"}},
		&loggingpb.LogEntry{LogName: "projects/my-project/logs/app", Payload: &loggingpb.LogEntry_TextPayload{TextPayload: "started"}})

	mon, err := monitoring.Open(dir, monitoring.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer mon.Close()
	if _, err := mon.CreateTimeSeries(ctx, &monitoringpb.CreateTimeSeriesRequest{Name: "projects/my-project", TimeSeries: []*monitoringpb.TimeSeries{
		{Metric: &metric.Metric{Type: "custom.googleapis.com/queue_depth"}, Resource: &monitoredres.MonitoredResource{Type: "global"},
			Points: []*monitoringpb.Point{{Interval: &monitoringpb.TimeInterval{EndTime: timestamppb.Now()}, Value: &monitoringpb.TypedValue{Value: &monitoringpb.TypedValue_Int64Value{Int64Value: 3}}}}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := mon.CreateNotificationChannel(ctx, &monitoringpb.CreateNotificationChannelRequest{Name: "projects/my-project", NotificationChannel: &monitoringpb.NotificationChannel{
		Type: "email", Labels: map[string]string{"email_address": "oncall@example.com"}}}); err != nil {
		t.Fatal(err)
	}

	km, err := kms.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer km.Close()
	if _, err := km.CreateKeyRing(ctx, &kmspb.CreateKeyRingRequest{Parent: "projects/my-project/locations/europe-west1", KeyRingId: "app"}); err != nil {
		t.Fatal(err)
	}
	if _, err := km.CreateCryptoKey(ctx, &kmspb.CreateCryptoKeyRequest{Parent: "projects/my-project/locations/europe-west1/keyRings/app", CryptoKeyId: "orders-data",
		CryptoKey: &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT}}); err != nil {
		t.Fatal(err)
	}

	zs, err := dns.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer zs.Close()
	for _, x := range []struct{ path, body string }{ // in order: the zone, then its record
		{"managedZones", `{"name":"example-com","dnsName":"example.com."}`},
		{"managedZones/example-com/changes", `{"additions":[{"name":"www.example.com.","type":"A","ttl":300,"rrdatas":["192.0.2.1"]}]}`},
	} {
		path, body := x.path, x.body
		rec := httptest.NewRecorder()
		zs.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/dns/v1/projects/my-project/"+path, strings.NewReader(body)))
		if rec.Code != 200 {
			t.Fatalf("create %s: %d %s", path, rec.Code, rec.Body)
		}
	}

	sqlSvc, err := cloudsql.Open(dir, cloudsql.Options{Runtime: containerstest.New(), Dial: func(context.Context, string, string, string) (cloudsql.Server, error) {
		return sqlServer{}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer sqlSvc.Close()
	sqlAPI, err := sqlSvc.Handler()
	if err != nil {
		t.Fatal(err)
	}
	sqlReq := httptest.NewRequest("POST", "/sql/v1beta4/projects/my-project/instances", strings.NewReader(
		`{"name":"orders-db","region":"europe-west1","databaseVersion":"POSTGRES_16","settings":{"tier":"db-f1-micro"}}`))
	if rec := httptest.NewRecorder(); func() int { sqlAPI.ServeHTTP(rec, sqlReq); return rec.Code }() != 200 {
		t.Fatalf("create instance: %s", rec.Body)
	}
	for deadline := time.Now().Add(30 * time.Second); len(sqlSvc.Summaries("my-project")) == 0 || sqlSvc.Summaries("my-project")[0].State != "RUNNABLE"; time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the instance never became RUNNABLE")
		}
	}

	// Spanner: an instance and a database as the service records them (the
	// first read creates the tables).
	sp, err := spanner.Open(dir, spanner.Options{Runtime: containerstest.New()})
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	if _, err := sp.Summaries("my-project"); err != nil {
		t.Fatal(err)
	}
	spdb, err := gcplocal.OpenProjectDB(dir, "my-project")
	if err != nil {
		t.Fatal(err)
	}
	defer spdb.Close()
	for _, q := range []string{
		`INSERT INTO spanner_instances (name, spec) VALUES ('projects/my-project/instances/main', '{"config":"projects/my-project/instanceConfigs/regional-europe-west1","nodeCount":2}')`,
		`INSERT INTO spanner_databases (name, spec) VALUES ('projects/my-project/instances/main/databases/shop', '{"dialect":"GOOGLE_STANDARD_SQL","ddl":["CREATE TABLE orders (id INT64) PRIMARY KEY (id)","CREATE INDEX o ON orders (id)","CREATE TABLE items (id INT64) PRIMARY KEY (id)"]}')`,
	} {
		if _, err := spdb.Exec(q); err != nil {
			t.Fatal(err)
		}
	}

	// BigQuery: a dataset as the service records it, without an emulator.
	bq, err := bigquery.Open(dir, bigquery.Options{Runtime: containerstest.New()})
	if err != nil {
		t.Fatal(err)
	}
	defer bq.Close()
	if _, err := bq.Summaries("my-project"); err != nil { // creates its tables
		t.Fatal(err)
	}
	if _, err := spdb.Exec(`INSERT INTO bigquery_datasets (dataset, access, created, modified) VALUES ('analytics', '[{"role":"OWNER"},{"role":"READER"}]', 1796397616000, 1796397616000)`); err != nil {
		t.Fatal(err)
	}

	d := &Services{CloudSQL: sqlSvc, BigQuery: bq,
		Storage: st, PubSub: ps, Secrets: sm, IAM: ia, Run: rs, Firestore: fs, Bigtable: bt, Datastore: ds, Compute: lbs, Tasks: tq, Scheduler: sc, KMS: km,
		ArtifactRegistry: ar, Eventarc: ea, Logging: lg, Monitoring: mon, DNS: zs, Redis: rd, Spanner: sp, RegistryHost: func() string { return "localhost:9012" }}
	c := &Console{StateDir: dir, DefaultProject: "my-project", Home: t.TempDir(), Services: d}
	h := c.Mount(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) }))

	// Every section the old dashboard showed, as data: what each service
	// holds, with the facts the GCP APIs don't return.
	code, body := get(t, h, "GET", "/_gcp-local/api/v1/projects/my-project/summary")
	if code != 200 {
		t.Fatalf("summary: %d %s", code, body)
	}
	for _, want := range []string{
		`"Name":"my-project-data","Location":"EU","Objects":1,"Bytes":8`, // a bucket's objects and size
		`"Name":"projects/my-project/subscriptions/orders-worker","Topic":"projects/my-project/topics/orders","Push":"","Backlog":{"Messages":2`,
		`"Name":"projects/my-project/secrets/db-password","Versions":2,"Latest":"2 (enabled)"`,
		`"Email":"app-runner@my-project.iam.gserviceaccount.com"`,
		`"Functions":{"Running":false`, // not running: no functions service
		`"ID":"web","Location":"europe-west1","State":"ready","URL":"http://localhost:9006/my-project/europe-west1/web","Image":"example.com/web:1"`,
		`"ID":"reindex"`, `"Executions":1`, `"LastStatus":"succeeded"`,
		`"ID":"orders-db","Created":true,"Location":"eur3"`, `"State":"not started"`,
		`"ID":"orders-bt","Type":"PRODUCTION","Clusters":["orders-bt-c1"]`,
		`"forwardingRule":"web-https","url":"` + lbURL + `","Protocol":"HTTPS"`, `"Hosts":["shop.example.com"]`,
		`"ID":"emails","Location":"europe-west1","State":"paused","Rate":500,"Waiting":2,"Running":0`,
		`"ID":"nightly-report","Location":"europe-west1","Schedule":"0 3 * * *","TimeZone":"Europe/Lisbon","State":"enabled","Target":"Pub/Sub: orders"`,
		`"Ring":"app","ID":"orders-data","Location":"europe-west1","Purpose":"encrypt decrypt","Algorithm":"GOOGLE_SYMMETRIC_ENCRYPTION"`,
		`"URI":"europe-west1-docker.pkg.dev/my-project/containers","LocalURI":"localhost:9012/my-project/containers"`, `"Format":"npm"`,
		`"ID":"orders-to-web","Location":"europe-west1","Event":"google.cloud.pubsub.topic.v1.messagePublished","Source":"topic orders","Destination":"Cloud Run: web/events"`,
		`"ID":"run.googleapis.com/stderr","Entries":1`,
		`"Type":"custom.googleapis.com/queue_depth","Series":1`, `"Alerting":{"Policies":0,"Channels":1,"Uptime":0,"Dashboards":0}`,
		`"Name":"example-com","DNSName":"example.com.","Visibility":"public","RecordSets":3`, // NS, SOA and the A record
		`"ID":"sessions","Location":"europe-west1","Version":"REDIS_7_0","Tier":"STANDARD_HA","Address":"gcp-local.localhost:`, `"MemoryGB":2`,
		`"ID":"orders-db","Region":"europe-west1","Version":"POSTGRES_16","State":"RUNNABLE","Address":"127.0.0.1:`,
		`"ID":"main","Config":"regional-europe-west1","Capacity":"2 nodes","Databases":[{"ID":"shop","Dialect":"GoogleSQL","Tables":2}]`,
		`"BigQuery":{"Running":true,"Err":"","Rows":[{"ID":"analytics","Access":2,"Created":"2026-12-04T15:20:16Z"}]`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("summary lacks %s", want)
		}
	}
	if strings.Contains(body, "hunter2") || strings.Contains(body, "first-value") {
		t.Error("the summary shows a secret's value")
	}
	// An empty project has every section, empty.
	if code, body := get(t, h, "GET", "/_gcp-local/api/v1/projects/other-project/summary"); code != 200 || !strings.Contains(body, `"Buckets":{"Running":true,"Err":"","Rows":null}`) || !strings.Contains(body, `"SQL":{"Running":true,"Err":"","Rows":null}`) {
		t.Errorf("empty project: %d %s", code, body)
	}
	if code, _ := get(t, h, "GET", "/_gcp-local/api/v1/projects/Not_Valid/summary"); code != 404 {
		t.Errorf("invalid project: %d", code)
	}

	// The locations the project's resources are in, for listing each.
	if code, body := get(t, h, "GET", "/_gcp-local/api/v1/projects/my-project/locations"); code != 200 || strings.TrimSpace(body) != `["europe-west1"]` {
		t.Errorf("locations: %d %s", code, body)
	}

	// Build and task logs.
	task := execution.Name + "/tasks/" + execution.Name[strings.LastIndex(execution.Name, "/")+1:] + "-task1"
	if code, log := get(t, h, "GET", "/_gcp-local/api/v1/task-log?task="+task); code != 200 || log != "--- attempt 1 ---\nran example.com/reindex:1\n" {
		t.Errorf("task log: %d %q", code, log)
	}
	// An alert policy's incidents: a list, empty here (the alerting tests
	// in pkg/gcp/monitoring open some).
	for _, p := range []string{"projects/my-project/alertPolicies/123", "nonsense", "projects/Not_Valid/alertPolicies/1"} {
		if code, body := get(t, h, "GET", "/_gcp-local/api/v1/incidents?policy="+p); code != 200 || strings.TrimSpace(body) != "[]" {
			t.Errorf("incidents of %s: %d %s", p, code, body)
		}
	}
	if code, _ := get(t, h, "GET", "/_gcp-local/api/v1/task-log?task=nonsense"); code != 404 {
		t.Errorf("bad task log: %d", code)
	}
	if code, _ := get(t, h, "GET", "/_gcp-local/api/v1/build-log?function=projects/my-project/locations/europe-west1/functions/x"); code != 404 {
		t.Errorf("build log without functions: %d", code)
	}
	if code, _ := get(t, h, "POST", "/_gcp-local/api/v1/projects/my-project/summary"); code != http.StatusMethodNotAllowed {
		t.Errorf("POST to a read-only endpoint: %d", code)
	}
	if code, _ := get(t, h, "GET", "/storage/v1/b"); code != http.StatusTeapot {
		t.Errorf("API paths go to the gateway: %d", code)
	}
}

func TestTriggerText(t *testing.T) {
	for want, et := range map[string]*functionspb.EventTrigger{
		"HTTP":            nil,
		"Pub/Sub: orders": {EventType: "google.cloud.pubsub.topic.v1.messagePublished", PubsubTopic: "projects/p/topics/orders"},
		"Cloud Storage: uploads (finalized)": {EventType: "google.cloud.storage.object.v1.finalized", PubsubTopic: "projects/p/topics/eventarc-x",
			EventFilters: []*functionspb.EventFilter{{Attribute: "bucket", Value: "uploads"}}},
	} {
		if got := triggerText(et); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
