package dashboard

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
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

	"local-stack/pkg/artifactregistry"
	"local-stack/pkg/bigtable"
	"local-stack/pkg/cloudsql"
	"local-stack/pkg/compute"
	"local-stack/pkg/containers/containerstest"
	"local-stack/pkg/datastore"
	"local-stack/pkg/dns"
	"local-stack/pkg/eventarc"
	"local-stack/pkg/events"
	"local-stack/pkg/firestore"
	"local-stack/pkg/iam"
	"local-stack/pkg/kms"
	"local-stack/pkg/localstack"
	"local-stack/pkg/logging"
	"local-stack/pkg/monitoring"
	"local-stack/pkg/pubsub"
	"local-stack/pkg/redis"
	"local-stack/pkg/run"
	"local-stack/pkg/scheduler"
	"local-stack/pkg/secretmanager"
	"local-stack/pkg/spanner"
	"local-stack/pkg/storage"
	"local-stack/pkg/tasks"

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

func TestDashboard(t *testing.T) {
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
	for path, body := range map[string]string{
		"managedZones":                     `{"name":"example-com","dnsName":"example.com."}`,
		"managedZones/example-com/changes": `{"additions":[{"name":"www.example.com.","type":"A","ttl":300,"rrdatas":["192.0.2.1"]}]}`,
	} {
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
	spdb, err := localstack.OpenProjectDB(dir, "my-project")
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

	d := &Dashboard{StateDir: dir, DefaultProject: "my-project", StorageURL: "http://localhost:9001", CloudSQL: sqlSvc,
		Storage: st, PubSub: ps, Secrets: sm, IAM: ia, Run: rs, Firestore: fs, Bigtable: bt, Datastore: ds, Compute: lbs, Tasks: tq, Scheduler: sc, KMS: km,
		ArtifactRegistry: ar, Eventarc: ea, Logging: lg, Monitoring: mon, DNS: zs, Redis: rd, Spanner: sp, RegistryHost: func() string { return "localhost:9012" }}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	h := d.Mount(next)

	code, page := get(t, h, "GET", "/_local-stack/projects/my-project")
	if code != 200 {
		t.Fatalf("project page: %d %s", code, page)
	}
	for _, want := range []string{
		`my-project-data</a>`,                                  // the bucket, linked
		`<td class="num">1</td><td class="num">8 B</td>`,       // one object, 8 bytes
		`<code>orders-worker</code>`, `<td class="num">2</td>`, // the subscription, two messages waiting
		`<code>db-password</code>`, `2 (enabled)`, // the secret's newest version
		`app-runner@my-project.iam.gserviceaccount.com`,
		`Cloud Run functions isn't running.`,
		`<a href="http://localhost:9006/my-project/europe-west1/web">web</a>`, `<code>example.com/web:1</code>`,
		`<code>run.googleapis.com/stderr</code>`, `filter=log_id%28%22run.googleapis.com%2Fstderr%22%29`,
		`<code>orders-to-web</code>`, `<code>google.cloud.pubsub.topic.v1.messagePublished</code>`, `<td>topic orders</td>`, `<td>Cloud Run: web/events</td>`,
		`<code>sessions</code>`, `<td class="ok">ready</td>`, `<code>REDIS_7_0</code>`, `<td>STANDARD_HA</td>`, `<td class="num">2 GB</td>`, `<code>local-stack.localhost:`,
		`<code>reindex</code>`, `<code>example.com/reindex:1</code>`, `<span class="ok">succeeded</span>`, `1 in all`,
		`task 1</a> <span class="ok">succeeded</span>`,
		`<code>orders-db</code>`, `<td>eur3</td>`, `The emulator starts with the first request for data.`,
		`<code>orders-bt</code>`, `<td>PRODUCTION</td>`, `<code>orders-bt-c1</code>`, `The emulator starts with the first request for data or tables.`,
		`The emulator starts with the first request.`,
		`<code>emails</code></td>`, `<td class="warn">paused</td>`, "<td class=\"num\">500</td>\n  <td class=\"num\">2</td>\n  <td class=\"num\">0</td>", // 500/s, 2 waiting, none running
		`<code>containers</code><div class="muted">europe-west1-docker.pkg.dev/my-project/containers</div>`, `<code>localhost:9012/my-project/containers/IMAGE</code>`,
		`<td>npm</td>`, `local-stack serves Docker repositories only`,
		`<code>orders-db</code></td>
  <td>europe-west1</td>
  <td><code>POSTGRES_16</code></td>
  <td class="ok">RUNNABLE</td>`, `<code>127.0.0.1:`, `none yet`,
		`<code>orders-data</code><div class="muted">app · europe-west1</div>`, `<td>encrypt decrypt</td>`, `<code>GOOGLE_SYMMETRIC_ENCRYPTION</code>`, `<span class="muted">doesn't rotate</span>`,
		`<code>nightly-report</code>`, `<code>0 3 * * *</code><div class="muted">Europe/Lisbon</div>`, `<code>Pub/Sub: orders</code>`, `<td class="ok">enabled</td>`,
		`0 alert policies · 1 notification channel · 0 uptime checks · 0 dashboards`, `<code>custom.googleapis.com/queue_depth</code></td>` + "\n  <td class=\"num\">1</td>",
		`<code>example-com</code>`, `<code>example.com.</code>`, "<td>public</td>\n  <td class=\"num\">3</td>", // NS, SOA and the A record
		`<code>main</code></td>`, `<td>regional-europe-west1</td>`, `<td>2 nodes</td>`, `<code>shop</code> <span class="muted">(GoogleSQL, 2 tables)</span>`,
		`<td>web-https</td>`, `<a href="` + lbURL + `">`, `HTTPS<div class="muted">served as HTTP</div>`, `<code>shop.example.com</code>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("project page lacks %q", want)
		}
	}
	if strings.Contains(page, "hunter2") || strings.Contains(page, "first-value") {
		t.Error("the project page shows a secret's value")
	}

	code, page = get(t, h, "GET", "/_local-stack/projects/my-project/buckets/my-project-data")
	if code != 200 || !strings.Contains(page, "reports/q1.csv") ||
		!strings.Contains(page, `href="http://localhost:9001/storage/v1/b/my-project-data/o/reports%2Fq1.csv?alt=media"`) {
		t.Errorf("bucket page: %d %s", code, page)
	}

	// An empty project still renders, with each section saying it's empty.
	if code, page := get(t, h, "GET", "/_local-stack/projects/other-project"); code != 200 || !strings.Contains(page, "No buckets in other-project.") || !strings.Contains(page, "No load balancers in other-project.") || !strings.Contains(page, "No metrics written to other-project.") || !strings.Contains(page, "No Redis instances in other-project.") {
		t.Errorf("empty project: %d", code)
	}
	// The logs page, filtered; text in entries is escaped.
	code, page = get(t, h, "GET", "/_local-stack/projects/my-project/logs?filter="+url.QueryEscape("severity>=ERROR"))
	if code != 200 || !strings.Contains(page, `<td class="sev-ERROR">ERROR</td>`) || !strings.Contains(page, "panic: card &lt;declined&gt;") || strings.Contains(page, "started") {
		t.Errorf("logs page: %d\n%s", code, page)
	}
	if code, page := get(t, h, "GET", "/_local-stack/projects/my-project/logs?filter="+url.QueryEscape("severity=(")); code != 200 || !strings.Contains(page, `<p class="bad">`) {
		t.Errorf("bad filter: %d\n%s", code, page)
	}
	if code, page := get(t, h, "GET", "/_local-stack/projects/other-project/logs"); code != 200 || !strings.Contains(page, "No entries in other-project yet.") {
		t.Errorf("empty logs page: %d\n%s", code, page)
	}
	if code, _ := get(t, h, "GET", "/"); code != http.StatusFound {
		t.Errorf("/ should redirect to the dashboard: %d", code)
	}
	if code, _ := get(t, h, "GET", "/_local-stack/"); code != http.StatusFound {
		t.Errorf("dashboard root should redirect to the default project: %d", code)
	}
	if code, _ := get(t, h, "POST", "/_local-stack/projects/my-project"); code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", code)
	}
	if code, log := get(t, h, "GET", "/_local-stack/task-log?task="+url.QueryEscape(execution.Name+"/tasks/"+execution.Name[strings.LastIndex(execution.Name, "/")+1:]+"-task1")); code != 200 || log != "--- attempt 1 ---\nran example.com/reindex:1\n" {
		t.Errorf("task log: %d %q", code, log)
	}
	if code, _ := get(t, h, "GET", "/_local-stack/task-log?task=nonsense"); code != 404 {
		t.Errorf("bad task log: %d", code)
	}
	if code, _ := get(t, h, "GET", "/_local-stack/build-log?function=projects/my-project/locations/europe-west1/functions/x"); code != 404 {
		t.Errorf("build log without functions: %d", code)
	}
	if code, _ := get(t, h, "GET", "/_local-stack/projects/Not_Valid"); code != 404 {
		t.Errorf("invalid project: %d", code)
	}
	// Everything else goes to the gateway.
	if code, _ := get(t, h, "GET", "/storage/v1/b"); code != http.StatusTeapot {
		t.Errorf("API path: %d", code)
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
