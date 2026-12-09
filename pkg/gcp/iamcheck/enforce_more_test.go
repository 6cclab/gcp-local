package iamcheck_test

// IAM enforcement for the services added after the first six, against the
// real service handlers (Docker ones with their fake runtime or behind a
// stand-in for the emulator), behind the Guard as `stackyard gcp start` wires
// them: denied without a role, allowed with Google's predefined role.

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"cloud.google.com/go/firestore/apiv1/firestorepb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/spanner/apiv1/spannerpb"
	workflowsclient "cloud.google.com/go/workflows/apiv1"
	"cloud.google.com/go/workflows/apiv1/workflowspb"
	executions "cloud.google.com/go/workflows/executions/apiv1"
	"cloud.google.com/go/workflows/executions/apiv1/executionspb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/6cclab/stackyard/pkg/containers/containerstest"
	"github.com/6cclab/stackyard/pkg/gcp/alloydb"
	"github.com/6cclab/stackyard/pkg/gcp/artifactregistry"
	"github.com/6cclab/stackyard/pkg/gcp/bigtable"
	"github.com/6cclab/stackyard/pkg/gcp/compute"
	"github.com/6cclab/stackyard/pkg/gcp/dataproc"
	"github.com/6cclab/stackyard/pkg/gcp/dns"
	"github.com/6cclab/stackyard/pkg/gcp/eventarc"
	"github.com/6cclab/stackyard/pkg/gcp/functions"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/gke"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/logging"
	"github.com/6cclab/stackyard/pkg/gcp/monitoring"
	"github.com/6cclab/stackyard/pkg/gcp/redis"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/gcp/run"
	"github.com/6cclab/stackyard/pkg/gcp/scheduler"
	"github.com/6cclab/stackyard/pkg/gcp/workflows"
)

const (
	viewer  = "gcp-local:user:viewer@example.com"
	manager = "gcp-local:user:manager@example.com"
)

// do sends a request to a service as a token and returns the status and body.
func (s *stack) do(t *testing.T, service, method, path, token, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, "http://"+s.addr[service]+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func (s *stack) dial(t *testing.T, service, token string) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient(s.addr[service], grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithPerRPCCredentials(bearer(token)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func (s *stack) grantProject(t *testing.T, role, member string) {
	t.Helper()
	s.grant(t, devProject, "projects/"+devProject, role, member)
}

func wantStatus(t *testing.T, what string, got int, body string, want int, contains string) {
	t.Helper()
	if got != want || !strings.Contains(body, contains) {
		t.Errorf("%s: %d %s, want %d containing %q", what, got, body, want, contains)
	}
}

// Every service's API: refused without a token, refused without the role,
// answered for a role that reads it. The role is the predefined one.
func TestServiceAPIs(t *testing.T) {
	s := newStack(t)
	dir := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	apiOf := func(prefix string) func(http.Handler) http.Handler {
		return func(h http.Handler) http.Handler { return s.guard.WrapAPI(h, prefix) }
	}

	rs, err := run.Open(dir, run.Options{Runtime: containerstest.New(), WrapAPI: apiOf("run")})
	must(err)
	t.Cleanup(func() { rs.Close() })
	h, err := rs.Handler()
	must(err)
	s.addr["run"] = serve(t, h)

	fns, err := functions.Open(dir, functions.Options{WrapAPI: apiOf("cloudfunctions")})
	must(err)
	t.Cleanup(func() { fns.Close() })
	h, err = fns.Handler()
	must(err)
	s.addr["functions"] = serve(t, h)

	sch, err := scheduler.Open(dir, scheduler.Options{})
	must(err)
	t.Cleanup(func() { sch.Close() })
	h, err = sch.Handler()
	must(err)
	s.addr["scheduler"] = serve(t, s.guard.Wrap(h))

	wf, err := workflows.Open(dir, workflows.Options{})
	must(err)
	t.Cleanup(func() { wf.Close() })
	h, err = wf.Handler()
	must(err)
	s.addr["workflows"] = serve(t, s.guard.Wrap(h))

	ea, err := eventarc.Open(dir, eventarc.Options{WrapAPI: apiOf("eventarc")})
	must(err)
	t.Cleanup(func() { ea.Close() })
	h, err = ea.Handler()
	must(err)
	s.addr["eventarc"] = serve(t, h)

	rd, err := redis.Open(dir, redis.Options{})
	must(err)
	t.Cleanup(func() { rd.Close() })
	h, err = rd.Handler()
	must(err)
	s.addr["redis"] = serve(t, s.guard.Wrap(h))

	adb, err := alloydb.Open(dir, alloydb.Options{})
	must(err)
	t.Cleanup(func() { adb.Close() })
	h, err = adb.Handler()
	must(err)
	s.addr["alloydb"] = serve(t, s.guard.Wrap(h))

	ar, err := artifactregistry.Open(dir, nil)
	must(err)
	t.Cleanup(func() { ar.Close() })
	ar.SetAPIGuard(apiOf("artifactregistry"))
	h, err = ar.Handler()
	must(err)
	s.addr["artifactregistry"] = serve(t, h)

	lg, err := logging.Open(dir, logging.Options{})
	must(err)
	t.Cleanup(func() { lg.Close() })
	h, err = lg.Handler()
	must(err)
	s.addr["logging"] = serve(t, s.guard.Wrap(h))

	mon, err := monitoring.Open(dir, monitoring.Options{})
	must(err)
	t.Cleanup(func() { mon.Close() })
	h, err = mon.Handler()
	must(err)
	s.addr["monitoring"] = serve(t, s.guard.Wrap(h))

	dp := dataproc.Open(dir, dataproc.Options{})
	t.Cleanup(func() { dp.Close() })
	h, err = dp.Handler()
	must(err)
	s.addr["dataproc"] = serve(t, s.guard.Wrap(h))

	gk, err := gke.Open(dir, nil, 3, nil)
	must(err)
	h, err = gk.Handler()
	must(err)
	s.addr["gke"] = serve(t, s.guard.Wrap(h))

	cs, err := compute.Open(dir, compute.Options{})
	must(err)
	t.Cleanup(func() { cs.Close() })
	h, err = cs.Handler()
	must(err)
	s.addr["compute"] = serve(t, s.guard.Wrap(h))

	bt, err := bigtable.Open(dir, bigtable.Options{})
	must(err)
	t.Cleanup(func() { bt.Close() })
	h, err = bt.Handler()
	must(err)
	s.addr["bigtable"] = serve(t, s.guard.WrapAPI(h, "bigtable"))

	zones, err := dns.Open(dir, nil)
	must(err)
	t.Cleanup(func() { zones.Close() })
	s.addr["dns"] = serve(t, s.guard.WrapDNS(zones.Handler()))

	const loc = "/projects/" + devProject + "/locations/europe-west1"
	for _, tc := range []struct {
		service, list, role, permission string
	}{
		{"run", "/v2" + loc + "/services", "roles/run.viewer", "run.services.list"},
		{"functions", "/v2" + loc + "/functions", "roles/cloudfunctions.viewer", "cloudfunctions.functions.list"},
		{"scheduler", "/v1" + loc + "/jobs", "roles/cloudscheduler.viewer", "cloudscheduler.jobs.list"},
		{"workflows", "/v1" + loc + "/workflows", "roles/workflows.viewer", "workflows.workflows.list"},
		{"eventarc", "/v1" + loc + "/triggers", "roles/eventarc.viewer", "eventarc.triggers.list"},
		{"redis", "/v1" + loc + "/instances", "roles/redis.viewer", "redis.instances.list"},
		{"alloydb", "/v1" + loc + "/clusters", "roles/alloydb.viewer", "alloydb.clusters.list"},
		{"artifactregistry", "/v1" + loc + "/repositories", "roles/artifactregistry.reader", "artifactregistry.repositories.list"},
		{"logging", "/v2/projects/" + devProject + "/sinks", "roles/logging.viewer", "logging.sinks.list"},
		{"monitoring", "/v3/projects/" + devProject + "/alertPolicies", "roles/monitoring.viewer", "monitoring.alertPolicies.list"},
		{"dataproc", "/v1/projects/" + devProject + "/regions/europe-west1/clusters", "roles/dataproc.viewer", "dataproc.clusters.list"},
		{"gke", "/v1" + loc + "/clusters", "roles/container.clusterViewer", "container.clusters.list"},
		{"compute", "/compute/v1/projects/" + devProject + "/global/networks", "roles/compute.viewer", "compute.networks.list"},
		{"bigtable", "/v2/projects/" + devProject + "/instances", "roles/bigtable.viewer", "bigtable.instances.list"},
		{"dns", "/dns/v1/projects/" + devProject + "/managedZones", "roles/dns.reader", "dns.managedZones.list"},
	} {
		t.Run(tc.service, func(t *testing.T) {
			code, body := s.do(t, tc.service, "GET", tc.list, "", "")
			wantStatus(t, "no token", code, body, 401, "")
			code, body = s.do(t, tc.service, "GET", tc.list, denied, "")
			wantStatus(t, "no role", code, body, 403, tc.permission)
			s.grantProject(t, tc.role, "user:viewer@example.com")
			code, body = s.do(t, tc.service, "GET", tc.list, viewer, "")
			wantStatus(t, "with "+tc.role, code, body, 200, "")
		})
	}

	// Reading doesn't write: a viewer can't create, the role that can does.
	t.Run("writes", func(t *testing.T) {
		const network = `{"name":"n1","autoCreateSubnetworks":false}`
		path := "/compute/v1/projects/" + devProject + "/global/networks"
		code, body := s.do(t, "compute", "POST", path, viewer, network)
		wantStatus(t, "viewer creates a network", code, body, 403, "compute.networks.create")
		s.grantProject(t, "roles/compute.networkAdmin", "user:manager@example.com")
		code, body = s.do(t, "compute", "POST", path, manager, network)
		wantStatus(t, "network admin creates a network", code, body, 200, "")

		const zone = `{"name":"zone1","dnsName":"example.com."}`
		path = "/dns/v1/projects/" + devProject + "/managedZones"
		code, body = s.do(t, "dns", "POST", path, viewer, zone)
		wantStatus(t, "reader creates a zone", code, body, 403, "dns.managedZones.create")
		s.grantProject(t, "roles/dns.admin", "user:manager@example.com")
		code, body = s.do(t, "dns", "POST", path, manager, zone)
		wantStatus(t, "dns admin creates a zone", code, body, 200, "")
		code, body = s.do(t, "dns", "POST", path+"/zone1/rrsets", viewer, `{"name":"a.example.com.","type":"A","ttl":60,"rrdatas":["127.0.0.1"]}`)
		wantStatus(t, "reader creates a record set", code, body, 403, "dns.resourceRecordSets.create")

		svc := `{"template":{"containers":[{"image":"gcr.io/shop/web"}]}}`
		path = "/v2/projects/" + devProject + "/locations/europe-west1/services?serviceId=web"
		code, body = s.do(t, "run", "POST", path, viewer, svc)
		wantStatus(t, "run viewer creates a service", code, body, 403, "run.services.create")
		s.grantProject(t, "roles/run.developer", "user:manager@example.com")
		code, body = s.do(t, "run", "POST", path, manager, svc)
		wantStatus(t, "run developer creates a service", code, body, 200, "")
	})
}

// A resource that runs as a service account needs actAs on the account.
func TestActAs(t *testing.T) {
	ctx := context.Background()
	s := newStack(t)
	dir := t.TempDir()
	const account = "app@" + devProject + ".iam.gserviceaccount.com"
	accountPolicy := "projects/" + devProject + "/serviceAccounts/" + account

	rs, err := run.Open(dir, run.Options{Runtime: containerstest.New(), WrapAPI: func(h http.Handler) http.Handler { return s.guard.WrapAPI(h, "run") }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rs.Close() })
	h, err := rs.Handler()
	if err != nil {
		t.Fatal(err)
	}
	s.addr["run"] = serve(t, h)
	sch, err := scheduler.Open(dir, scheduler.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sch.Close() })
	if h, err = sch.Handler(); err != nil {
		t.Fatal(err)
	}
	s.addr["scheduler"] = serve(t, s.guard.Wrap(h))

	s.grantProject(t, "roles/run.developer", "user:manager@example.com")
	s.grantProject(t, "roles/cloudscheduler.admin", "user:manager@example.com")
	s.grantProject(t, "roles/pubsub.admin", "user:manager@example.com")

	// Cloud Run: the revision's service account.
	service := func(id string) (int, string) {
		return s.do(t, "run", "POST", "/v2/projects/"+devProject+"/locations/europe-west1/services?serviceId="+id, manager,
			`{"template":{"serviceAccount":"`+account+`","containers":[{"image":"gcr.io/shop/web"}]}}`)
	}
	code, body := service("web")
	wantStatus(t, "run without actAs", code, body, 403,
		"Permission 'iam.serviceAccounts.actAs' denied on service account "+account)

	// Cloud Scheduler: an HTTP target that sends an OIDC token.
	job := func(id string) (int, string) {
		return s.do(t, "scheduler", "POST", "/v1/projects/"+devProject+"/locations/europe-west1/jobs", manager,
			`{"name":"projects/`+devProject+`/locations/europe-west1/jobs/`+id+`","schedule":"* * * * *","httpTarget":{"uri":"https://example.com/run","oidcToken":{"serviceAccountEmail":"`+account+`"}}}`)
	}
	code, body = job("nightly")
	wantStatus(t, "scheduler without actAs", code, body, 403, "iam.serviceAccounts.actAs")

	// Pub/Sub: a push subscription that sends an OIDC token.
	ps := s.pubsub(t, manager)
	defer ps.Close()
	topic := "projects/" + devProject + "/topics/events"
	if _, err := ps.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: topic}); err != nil {
		t.Fatal(err)
	}
	push := func(id string) error {
		_, err := ps.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{
			Name: "projects/" + devProject + "/subscriptions/" + id, Topic: topic,
			PushConfig: &pubsubpb.PushConfig{PushEndpoint: "https://example.com/push",
				AuthenticationMethod: &pubsubpb.PushConfig_OidcToken_{OidcToken: &pubsubpb.PushConfig_OidcToken{ServiceAccountEmail: account}}}})
		return err
	}
	wantCode(t, push("pusher"), codes.PermissionDenied, "iam.serviceAccounts.actAs")

	// A role on the project doesn't have to be the one: the account's own
	// policy grants it too.
	s.grant(t, devProject, accountPolicy, "roles/iam.serviceAccountUser", "user:manager@example.com")
	code, body = service("web")
	wantStatus(t, "run with actAs", code, body, 200, "")
	code, body = job("nightly")
	wantStatus(t, "scheduler with actAs", code, body, 200, "")
	if err := push("pusher"); err != nil {
		t.Errorf("push subscription with actAs: %v", err)
	}
	// The grant is for that account only.
	code, body = s.do(t, "run", "POST", "/v2/projects/"+devProject+"/locations/europe-west1/services?serviceId=other", manager,
		`{"template":{"serviceAccount":"other@`+devProject+`.iam.gserviceaccount.com","containers":[{"image":"gcr.io/shop/web"}]}}`)
	wantStatus(t, "another account", code, body, 403, "other@"+devProject+".iam.gserviceaccount.com")
}

// Under enforcement a dead-letter policy works only once Pub/Sub's service
// agent may publish to the dead-letter topic and consume the subscription.
func TestDeadLetterNeedsTheServiceAgent(t *testing.T) {
	ctx := context.Background()
	s := newStack(t)
	s.ps.SetDeadLetterCheck(s.guard.Allowed)
	s.grantProject(t, "roles/pubsub.admin", "user:admin@example.com")
	ps := s.pubsub(t, "gcp-local:user:admin@example.com")
	defer ps.Close()
	work := "projects/" + devProject + "/topics/work"
	dead := "projects/" + devProject + "/topics/work-dead"
	workSub := "projects/" + devProject + "/subscriptions/work-sub"
	deadSub := "projects/" + devProject + "/subscriptions/dead-sub"
	for _, n := range []string{work, dead} {
		if _, err := ps.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: n}); err != nil {
			t.Fatal(err)
		}
	}
	for _, sub := range []*pubsubpb.Subscription{{Name: deadSub, Topic: dead},
		{Name: workSub, Topic: work, DeadLetterPolicy: &pubsubpb.DeadLetterPolicy{DeadLetterTopic: dead, MaxDeliveryAttempts: 5}}} {
		if _, err := ps.SubscriptionAdminClient.CreateSubscription(ctx, sub); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ps.TopicAdminClient.Publish(ctx, &pubsubpb.PublishRequest{Topic: work, Messages: []*pubsubpb.PubsubMessage{{Data: []byte("poison")}}}); err != nil {
		t.Fatal(err)
	}
	pull := func(sub string) []*pubsubpb.ReceivedMessage {
		t.Helper()
		res, err := ps.SubscriptionAdminClient.Pull(ctx, &pubsubpb.PullRequest{Subscription: sub, MaxMessages: 1})
		if err != nil {
			t.Fatal(err)
		}
		return res.ReceivedMessages
	}
	nack := func(m *pubsubpb.ReceivedMessage) {
		t.Helper()
		if err := ps.SubscriptionAdminClient.ModifyAckDeadline(ctx, &pubsubpb.ModifyAckDeadlineRequest{
			Subscription: workSub, AckIds: []string{m.AckId}, AckDeadlineSeconds: 0}); err != nil {
			t.Fatal(err)
		}
	}
	for attempt := int32(1); attempt <= 5; attempt++ {
		m := pull(workSub)
		if len(m) != 1 || m[0].DeliveryAttempt != attempt {
			t.Fatalf("attempt %d: %v", attempt, m)
		}
		nack(m[0])
	}
	// Past the limit, but the service agent has no rights: the message
	// isn't forwarded and keeps being delivered.
	m := pull(workSub)
	if len(m) != 1 || string(m[0].Message.Data) != "poison" {
		t.Fatalf("without the agent's rights, the message should be redelivered: %v", m)
	}
	nack(m[0])
	if got := pull(deadSub); len(got) != 0 {
		t.Fatalf("forwarded without the agent's rights: %v", got)
	}

	agent := "serviceAccount:service-" + gcplocal.ProjectNumber(devProject) + "@gcp-sa-pubsub.iam.gserviceaccount.com"
	// Publishing alone isn't enough: it consumes the subscription too.
	s.grant(t, devProject, dead, "roles/pubsub.publisher", agent)
	if got := pull(workSub); len(got) != 1 {
		t.Fatalf("with only the publish right, the message should be redelivered: %v", got)
	} else {
		nack(got[0])
	}
	s.grant(t, devProject, workSub, "roles/pubsub.subscriber", agent)
	if got := pull(workSub); len(got) != 0 {
		t.Fatalf("still delivered after granting the agent: %v", got)
	}
	forwarded := pull(deadSub)
	if len(forwarded) != 1 || string(forwarded[0].Message.Data) != "poison" {
		t.Fatalf("dead-letter topic got %v", forwarded)
	}
}

// A workflow's connector calls carry its service account's token, so the
// service they call checks them as that account.
func TestWorkflowConnectorsRunAsTheServiceAccount(t *testing.T) {
	ctx := context.Background()
	s := newStack(t)
	const account = "flow@" + devProject + ".iam.gserviceaccount.com"
	var asked []string
	wf, err := workflows.Open(t.TempDir(), workflows.Options{
		Endpoints: map[string]string{"pubsub": "http://" + s.addr["pubsub"]},
		ConnectorToken: func(serviceAccount string) (string, error) {
			asked = append(asked, serviceAccount)
			_, email, _ := strings.Cut(serviceAccount, "/serviceAccounts/")
			token, _, err := s.tokens.Issue(email, time.Hour)
			return token, err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { wf.Close() })
	h, err := wf.Handler()
	if err != nil {
		t.Fatal(err)
	}
	addr := serve(t, h)
	s.addr["workflows"] = addr
	copts := []option.ClientOption{option.WithEndpoint(addr), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))}
	flows, err := workflowsclient.NewClient(ctx, copts...)
	if err != nil {
		t.Fatal(err)
	}
	defer flows.Close()
	exec, err := executions.NewClient(ctx, copts...)
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()

	const source = `main:
  steps:
    - make:
        call: googleapis.pubsub.v1.projects.topics.create
        args:
          name: projects/` + devProject + `/topics/from-workflow
    - done:
        return: ok
`
	op, err := flows.CreateWorkflow(ctx, &workflowspb.CreateWorkflowRequest{Parent: "projects/" + devProject + "/locations/europe-west1", WorkflowId: "flow",
		Workflow: &workflowspb.Workflow{ServiceAccount: "projects/" + devProject + "/serviceAccounts/" + account,
			SourceCode: &workflowspb.Workflow_SourceContents{SourceContents: source}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	run := func() *executionspb.Execution {
		t.Helper()
		ex, err := exec.CreateExecution(ctx, &executionspb.CreateExecutionRequest{Parent: "projects/" + devProject + "/locations/europe-west1/workflows/flow", Execution: &executionspb.Execution{}})
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(30 * time.Second) // a backstop
		for ex.State == executionspb.Execution_ACTIVE {
			if time.Now().After(deadline) {
				t.Fatalf("execution still active: %v", ex)
			}
			time.Sleep(time.Millisecond)
			if ex, err = exec.GetExecution(ctx, &executionspb.GetExecutionRequest{Name: ex.Name}); err != nil {
				t.Fatal(err)
			}
		}
		return ex
	}
	failed := run()
	if failed.State != executionspb.Execution_FAILED || !strings.Contains(failed.GetError().GetPayload(), "403") {
		t.Fatalf("a service account with no role: %v", failed)
	}
	if len(asked) == 0 || !strings.HasSuffix(asked[0], "/serviceAccounts/"+account) {
		t.Errorf("the connector asked for a token for %v", asked)
	}
	s.grantProject(t, "roles/pubsub.editor", "serviceAccount:"+account)
	if ok := run(); ok.State != executionspb.Execution_SUCCEEDED {
		t.Fatalf("with the role: %v", ok)
	}
}

// ---- Data planes, behind a stand-in for the emulator ----

type fakeFirestore struct {
	firestorepb.UnimplementedFirestoreServer
}

func (fakeFirestore) GetDocument(_ context.Context, r *firestorepb.GetDocumentRequest) (*firestorepb.Document, error) {
	return &firestorepb.Document{Name: r.Name}, nil
}

func (fakeFirestore) Commit(context.Context, *firestorepb.CommitRequest) (*firestorepb.CommitResponse, error) {
	return &firestorepb.CommitResponse{}, nil
}

type fakeSpanner struct {
	spannerpb.UnimplementedSpannerServer
}

func (fakeSpanner) CreateSession(context.Context, *spannerpb.CreateSessionRequest) (*spannerpb.Session, error) {
	return &spannerpb.Session{Name: "s"}, nil
}

func (fakeSpanner) ExecuteSql(context.Context, *spannerpb.ExecuteSqlRequest) (*spannerpb.ResultSet, error) {
	return &spannerpb.ResultSet{}, nil
}

func (fakeSpanner) Commit(context.Context, *spannerpb.CommitRequest) (*spannerpb.CommitResponse, error) {
	return &spannerpb.CommitResponse{}, nil
}

type fakeBigtable struct {
	bigtablepb.UnimplementedBigtableServer
}

func (fakeBigtable) ReadRows(*bigtablepb.ReadRowsRequest, bigtablepb.Bigtable_ReadRowsServer) error {
	return nil
}

func (fakeBigtable) MutateRow(context.Context, *bigtablepb.MutateRowRequest) (*bigtablepb.MutateRowResponse, error) {
	return &bigtablepb.MutateRowResponse{}, nil
}

func findService(t *testing.T, name string) protoreflect.ServiceDescriptor {
	t.Helper()
	d, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(name))
	if err != nil {
		t.Fatal(err)
	}
	return d.(protoreflect.ServiceDescriptor)
}

// emulator is a stand-in for an emulator behind a proxy: its gRPC server and
// a REST API that answers 200.
func emulator(g *grpc.Server) http.Handler {
	return rest.Mux(g, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, "{}")
	}))
}

func TestDataPlanes(t *testing.T) {
	ctx := context.Background()
	s := newStack(t)
	const reader, writer = "gcp-local:user:reader@example.com", "gcp-local:user:writer@example.com"
	routes := func(names ...string) *rest.Handler {
		t.Helper()
		var out []protoreflect.ServiceDescriptor
		for _, n := range names {
			out = append(out, findService(t, n))
		}
		r, err := iamcheck.Routes(out...)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	// Firestore and Datastore: documents and entities.
	fg := grpc.NewServer()
	firestorepb.RegisterFirestoreServer(fg, fakeFirestore{})
	s.addr["firestore"] = serve(t, s.guard.WrapRoutes(emulator(fg), "datastore", routes(iamcheck.FirestoreService)))
	s.addr["datastore"] = serve(t, s.guard.WrapRoutes(emulator(grpc.NewServer()), "datastore", routes(iamcheck.DatastoreService)))
	s.grantProject(t, "roles/datastore.viewer", "user:reader@example.com")
	s.grantProject(t, "roles/datastore.user", "user:writer@example.com")

	doc := "projects/" + devProject + "/databases/(default)/documents/cities/SF"
	for _, tc := range []struct {
		token string
		want  codes.Code
	}{{"", codes.Unauthenticated}, {denied, codes.PermissionDenied}, {reader, codes.OK}, {writer, codes.OK}} {
		_, err := firestorepb.NewFirestoreClient(s.dial(t, "firestore", tc.token)).GetDocument(ctx, &firestorepb.GetDocumentRequest{Name: doc})
		if got := status.Code(err); got != tc.want {
			t.Errorf("firestore GetDocument as %q: %v, want %v", tc.token, err, tc.want)
		}
	}
	del := &firestorepb.CommitRequest{Database: "projects/" + devProject + "/databases/(default)",
		Writes: []*firestorepb.Write{{Operation: &firestorepb.Write_Delete{Delete: doc}}}}
	_, err := firestorepb.NewFirestoreClient(s.dial(t, "firestore", reader)).Commit(ctx, del)
	wantCode(t, err, codes.PermissionDenied, "Missing or insufficient permissions")
	if _, err := firestorepb.NewFirestoreClient(s.dial(t, "firestore", writer)).Commit(ctx, del); err != nil {
		t.Errorf("the user role deletes: %v", err)
	}
	// The REST API of the same port.
	code, body := s.do(t, "firestore", "GET", "/v1/"+doc, denied, "")
	wantStatus(t, "REST get without a role", code, body, 403, "Missing or insufficient permissions")
	code, body = s.do(t, "firestore", "GET", "/v1/"+doc, reader, "")
	wantStatus(t, "REST get as a viewer", code, body, 200, "")
	commit := `{"writes":[{"delete":"` + doc + `"}]}`
	code, body = s.do(t, "firestore", "POST", "/v1/projects/"+devProject+"/databases/(default)/documents:commit", reader, commit)
	wantStatus(t, "REST delete as a viewer", code, body, 403, "")
	code, body = s.do(t, "firestore", "POST", "/v1/projects/"+devProject+"/databases/(default)/documents:commit", writer, commit)
	wantStatus(t, "REST delete as a user", code, body, 200, "")
	// Datastore: a lookup reads, a commit writes.
	code, body = s.do(t, "datastore", "POST", "/v1/projects/"+devProject+":lookup", denied, `{"keys":[]}`)
	wantStatus(t, "lookup without a role", code, body, 403, "")
	code, body = s.do(t, "datastore", "POST", "/v1/projects/"+devProject+":lookup", reader, `{"keys":[]}`)
	wantStatus(t, "lookup as a viewer", code, body, 200, "")
	insert := `{"mode":"NON_TRANSACTIONAL","mutations":[{"insert":{"key":{"path":[{"kind":"Task","name":"a"}]}}}]}`
	code, body = s.do(t, "datastore", "POST", "/v1/projects/"+devProject+":commit", reader, insert)
	wantStatus(t, "commit as a viewer", code, body, 403, "")
	code, body = s.do(t, "datastore", "POST", "/v1/projects/"+devProject+":commit", writer, insert)
	wantStatus(t, "commit as a user", code, body, 200, "")

	// Spanner: sessions and statements, with the role on one database.
	sg := grpc.NewServer()
	spannerpb.RegisterSpannerServer(sg, fakeSpanner{})
	s.addr["spanner"] = serve(t, s.guard.WrapRoutes(emulator(sg), "spanner", routes(iamcheck.SpannerService)))
	const orders = "projects/" + devProject + "/instances/prod/databases/orders"
	s.grant(t, devProject, orders, "roles/spanner.databaseReader", "user:reader@example.com")
	s.grant(t, devProject, orders, "roles/spanner.databaseUser", "user:writer@example.com")
	spanner := func(token string) spannerpb.SpannerClient {
		return spannerpb.NewSpannerClient(s.dial(t, "spanner", token))
	}
	_, err = spanner(denied).CreateSession(ctx, &spannerpb.CreateSessionRequest{Database: orders})
	wantCode(t, err, codes.PermissionDenied, "spanner.sessions.create")
	if _, err := spanner(reader).CreateSession(ctx, &spannerpb.CreateSessionRequest{Database: orders}); err != nil {
		t.Errorf("reader creates a session: %v", err)
	}
	if _, err := spanner(reader).ExecuteSql(ctx, &spannerpb.ExecuteSqlRequest{Session: orders + "/sessions/s1", Sql: "SELECT 1"}); err != nil {
		t.Errorf("reader selects: %v", err)
	}
	_, err = spanner(reader).Commit(ctx, &spannerpb.CommitRequest{Session: orders + "/sessions/s1"})
	wantCode(t, err, codes.PermissionDenied, "spanner.databases.write")
	if _, err := spanner(writer).Commit(ctx, &spannerpb.CommitRequest{Session: orders + "/sessions/s1"}); err != nil {
		t.Errorf("database user commits: %v", err)
	}
	// The role is on one database only.
	_, err = spanner(reader).ExecuteSql(ctx, &spannerpb.ExecuteSqlRequest{Session: "projects/" + devProject + "/instances/prod/databases/other/sessions/s1", Sql: "SELECT 1"})
	wantCode(t, err, codes.PermissionDenied, "spanner.databases.select")
	// Spanner's REST API (the gateway the emulator serves).
	code, body = s.do(t, "spanner", "POST", "/v1/"+orders+"/sessions/s1:executeSql", denied, `{"sql":"SELECT 1"}`)
	wantStatus(t, "REST select without a role", code, body, 403, "spanner.databases.select")
	code, body = s.do(t, "spanner", "POST", "/v1/"+orders+"/sessions/s1:executeSql", reader, `{"sql":"SELECT 1"}`)
	wantStatus(t, "REST select as a reader", code, body, 200, "")

	// Bigtable: rows.
	bg := grpc.NewServer()
	bigtablepb.RegisterBigtableServer(bg, fakeBigtable{})
	s.addr["bigtable-data"] = serve(t, s.guard.WrapAPI(emulator(bg), "bigtable"))
	const table = "projects/" + devProject + "/instances/web/tables/pages"
	s.grantProject(t, "roles/bigtable.reader", "user:reader@example.com")
	s.grantProject(t, "roles/bigtable.user", "user:writer@example.com")
	read := func(token string) error {
		stream, err := bigtablepb.NewBigtableClient(s.dial(t, "bigtable-data", token)).ReadRows(ctx, &bigtablepb.ReadRowsRequest{TableName: table})
		if err != nil {
			return err
		}
		_, err = stream.Recv()
		if err == io.EOF {
			return nil
		}
		return err
	}
	if err := read(reader); err != nil {
		t.Errorf("reader reads rows: %v", err)
	}
	if err := read(denied); status.Code(err) != codes.PermissionDenied {
		t.Errorf("read rows without a role: %v", err)
	}
	mutate := func(token string) error {
		_, err := bigtablepb.NewBigtableClient(s.dial(t, "bigtable-data", token)).MutateRow(ctx, &bigtablepb.MutateRowRequest{TableName: table, RowKey: []byte("k")})
		return err
	}
	wantCode(t, mutate(reader), codes.PermissionDenied, "bigtable.tables.mutateRows")
	if err := mutate(writer); err != nil {
		t.Errorf("user mutates rows: %v", err)
	}
}

// BigQuery's jobs need to create a job, and read the tables they query.
func TestBigQueryJobs(t *testing.T) {
	s := newStack(t)
	s.addr["bigquery"] = serve(t, s.guard.WrapBigQuery(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, "{}")
	})))
	const reader, jobUser = "gcp-local:user:reader@example.com", "gcp-local:user:jobuser@example.com"
	s.grantProject(t, "roles/bigquery.dataViewer", "user:reader@example.com")
	s.grantProject(t, "roles/bigquery.jobUser", "user:reader@example.com")
	s.grantProject(t, "roles/bigquery.jobUser", "user:jobuser@example.com")

	query := `{"configuration":{"query":{"query":"SELECT * FROM ` + "`" + devProject + `.sales.orders` + "`" + `"}}}`
	jobs := "/bigquery/v2/projects/" + devProject + "/jobs"
	code, body := s.do(t, "bigquery", "POST", jobs, denied, query)
	wantStatus(t, "no role", code, body, 403, "bigquery.jobs.create")
	code, body = s.do(t, "bigquery", "POST", jobs, jobUser, query)
	wantStatus(t, "jobUser can't read the table", code, body, 403, "bigquery.tables.getData")
	code, body = s.do(t, "bigquery", "POST", jobs, reader, query)
	wantStatus(t, "dataViewer and jobUser", code, body, 200, "")
	// dataViewer without jobUser can read the table's rows but not run a job.
	s.grantProject(t, "roles/bigquery.dataViewer", "user:viewer@example.com")
	code, body = s.do(t, "bigquery", "GET", "/bigquery/v2/projects/"+devProject+"/datasets/sales/tables/orders/data", viewer, "")
	wantStatus(t, "reading rows", code, body, 200, "")
	code, body = s.do(t, "bigquery", "POST", jobs, viewer, query)
	wantStatus(t, "viewer can't create a job", code, body, 403, "bigquery.jobs.create")
	// The emulator's own calls to Cloud Storage aren't BigQuery's API.
	code, body = s.do(t, "bigquery", "GET", "/storage/v1/b/bucket/o/object", "", "")
	wantStatus(t, "storage call", code, body, 200, "")
}
