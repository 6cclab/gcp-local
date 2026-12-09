package eventarc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
	"cloud.google.com/go/eventarc/apiv1/eventarcpb"
	publishing "cloud.google.com/go/eventarc/publishing/apiv1"
	"cloud.google.com/go/eventarc/publishing/apiv1/publishingpb"
	"cloud.google.com/go/functions/apiv2/functionspb"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	secrets "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	wf "cloud.google.com/go/workflows/apiv1"
	"cloud.google.com/go/workflows/apiv1/workflowspb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	wfexec "google.golang.org/api/workflowexecutions/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/events"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/logging"
	"github.com/6cclab/stackyard/pkg/gcp/secretmanager"
	"github.com/6cclab/stackyard/pkg/gcp/workflows"
)

func TestPubSubPathPatternAttributes(t *testing.T) {
	for _, attribute := range []string{"type", "topic", "resourceName"} {
		trigger := &eventarcpb.Trigger{EventFilters: []*eventarcpb.EventFilter{{Attribute: "type", Value: events.PubSubPublished}}}
		if attribute == "type" {
			trigger.EventFilters[0].Operator = "match-path-pattern"
		} else {
			trigger.EventFilters = append(trigger.EventFilters, &eventarcpb.EventFilter{Attribute: attribute, Value: "projects/my-project/topics/*", Operator: "match-path-pattern"})
		}
		if _, err := sourceOf(trigger); err == nil {
			t.Errorf("Pub/Sub accepted path pattern on %s", attribute)
		}
	}
}

func TestAuditTriggerFromSecretManagerClients(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	now := e.svc.opts.Now()
	var ticks atomic.Int64
	clock := func() time.Time { return now.Add(time.Duration(ticks.Load()) * time.Second) }
	logs, err := logging.Open(dir, logging.Options{Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	secretService, err := secretmanager.Open(dir, clock)
	if err != nil {
		t.Fatal(err)
	}
	defer secretService.Close()
	secretService.SetProjectNumbers(true)
	h, err := secretService.Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(logging.Audit{StateDir: dir, Logs: logs, Now: clock, OnEntry: e.svc.AuditEntry}.Wrap(h))
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	defer srv.Close()
	ctx := context.Background()
	e.create("audit", &eventarcpb.Trigger{
		EventFilters: []*eventarcpb.EventFilter{
			{Attribute: "type", Value: auditWritten}, {Attribute: "serviceName", Value: "secretmanager.googleapis.com"},
			{Attribute: "methodName", Value: "google.cloud.secretmanager.v1.SecretManagerService.CreateSecret"},
			{Attribute: "resourceName", Value: "/projects/" + gcplocal.ProjectNumber("my-project") + "/secrets/test-*", Operator: "match-path-pattern"},
		},
		Destination: httpDestination(e.run.srv.URL),
	})
	restClient, err := secrets.NewRESTClient(ctx, option.WithEndpoint(srv.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer restClient.Close()
	grpcClient, err := secrets.NewClient(ctx, option.WithEndpoint(srv.Listener.Addr().String()), option.WithoutAuthentication(), option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer grpcClient.Close()
	for _, test := range []struct {
		id     string
		client *secrets.Client
	}{{"test-rest", restClient}, {"test-grpc", grpcClient}} {
		ticks.Add(1)
		secret, err := test.client.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{
			Parent: "projects/my-project", SecretId: test.id, Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		got := e.run.next(t)
		var payload struct {
			ProtoPayload struct{ ResourceName, MethodName string }
		}
		if err := json.Unmarshal(got.body, &payload); err != nil {
			t.Fatal(err)
		}
		if got.header.Get("Ce-Type") != auditWritten || payload.ProtoPayload.ResourceName != secret.Name || !strings.HasSuffix(payload.ProtoPayload.MethodName, ".CreateSecret") {
			t.Fatalf("audit event: %v %s", got.header, got.body)
		}
	}
	entries, err := logs.ListLogEntries(ctx, &loggingpb.ListLogEntriesRequest{ResourceNames: []string{"projects/my-project"}, Filter: `log_id("cloudaudit.googleapis.com/activity")`})
	if err != nil || len(entries.GetEntries()) != 2 {
		t.Fatalf("activity logs: %v, %v", entries, err)
	}
}

func httpDestination(uri string) *eventarcpb.Destination {
	return &eventarcpb.Destination{Descriptor_: &eventarcpb.Destination_HttpEndpoint{HttpEndpoint: &eventarcpb.HttpEndpoint{Uri: uri}}}
}

func TestChannelPublishingAndWorkflowDestination(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	flowService, err := workflows.Open(t.TempDir(), workflows.Options{Now: e.svc.opts.Now})
	if err != nil {
		t.Fatal(err)
	}
	defer flowService.Close()
	// The Eventarc server reads options for each delivery. No delivery can
	// start until the triggers below exist.
	e.svc.opts.Executions = flowService
	h, err := flowService.Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	opts := []option.ClientOption{option.WithEndpoint(srv.URL), option.WithoutAuthentication()}
	wc, err := wf.NewRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer wc.Close()
	ex, err := wfexec.NewService(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	deployed, err := wc.CreateWorkflow(ctx, &workflowspb.CreateWorkflowRequest{
		Parent: loc, WorkflowId: "from-event", Workflow: &workflowspb.Workflow{SourceCode: &workflowspb.Workflow_SourceContents{SourceContents: "main:\n  params: [event]\n  steps:\n    - done:\n        return: ${event.data}\n"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	workflow, err := deployed.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	op, err := e.client.CreateChannel(ctx, &eventarcpb.CreateChannelRequest{Parent: loc, ChannelId: "partner", Channel: &eventarcpb.Channel{}})
	if err != nil {
		t.Fatal(err)
	}
	channel, err := op.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	connectionOp, err := e.client.CreateChannelConnection(ctx, &eventarcpb.CreateChannelConnectionRequest{
		Parent: loc, ChannelConnectionId: "provider", ChannelConnection: &eventarcpb.ChannelConnection{Channel: channel.Name, ActivationToken: channel.ActivationToken},
	})
	if err != nil {
		t.Fatal(err)
	}
	connection, err := connectionOp.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if connection.ActivationToken != "" {
		t.Fatal("connection returned an input-only field")
	}
	active, err := e.client.GetChannel(ctx, &eventarcpb.GetChannelRequest{Name: channel.Name})
	if err != nil || active.GetState() != eventarcpb.Channel_ACTIVE || active.GetActivationToken() != "" {
		t.Fatalf("connected channel: %v %v", active, err)
	}
	const eventType = "example.order.created"
	filter := []*eventarcpb.EventFilter{{Attribute: "type", Value: eventType}}
	e.create("partner-http", &eventarcpb.Trigger{Channel: channel.Name, EventFilters: filter, Destination: httpDestination(e.run.srv.URL)})
	e.create("partner-workflow", &eventarcpb.Trigger{Channel: channel.Name, EventFilters: filter,
		Destination: &eventarcpb.Destination{Descriptor_: &eventarcpb.Destination_Workflow{Workflow: workflow.Name}},
	})
	client, err := publishing.NewPublisherRESTClient(ctx, option.WithEndpoint(e.base), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	event := []string{`{"specversion":"1.0","source":"urn:example:orders","type":"example.order.created","id":"1","data":{"order":17}}`}
	if _, err := client.PublishChannelConnectionEvents(ctx, &publishingpb.PublishChannelConnectionEventsRequest{ChannelConnection: connection.Name, TextEvents: event}); err != nil {
		t.Fatal(err)
	}
	got := e.run.next(t)
	if got.header.Get("Ce-Type") != eventType || string(got.body) != `{"order":17}` {
		t.Fatalf("event: %v %s", got.header, got.body)
	}
	runs, err := ex.Projects.Locations.Workflows.Executions.List(workflow.Name).View("FULL").Do()
	if err != nil || len(runs.Executions) != 1 || !strings.Contains(runs.Executions[0].Argument, `"data":{"order":17}`) {
		t.Fatalf("executions: %v %v", runs, err)
	}
	if _, err := client.PublishEvents(ctx, &publishingpb.PublishEventsRequest{Channel: channel.Name, TextEvents: event}); err != nil {
		t.Fatal(err)
	}
	if got := e.run.next(t); got.header.Get("Ce-Id") != "1" {
		t.Fatalf("direct publish: %v", got.header)
	}
	if _, err := e.client.ListChannels(ctx, &eventarcpb.ListChannelsRequest{Parent: loc}).Next(); err == iterator.Done {
		t.Fatal("channel missing from list")
	} else if err != nil {
		t.Fatal(err)
	}
	if _, err := client.PublishEvents(ctx, &publishingpb.PublishEventsRequest{Channel: channel.Name, TextEvents: []string{`{}`}}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("bad event: %v", err)
	}
}

type testCluster struct{ endpoint, ca string }

func (c testCluster) GetCluster(_ context.Context, req *containerpb.GetClusterRequest) (*containerpb.Cluster, error) {
	if req.GetName() != "projects/my-project/locations/europe-west1-b/clusters/local" {
		return nil, status.Error(codes.NotFound, "cluster missing")
	}
	return &containerpb.Cluster{Endpoint: c.endpoint, MasterAuth: &containerpb.MasterAuth{ClusterCaCertificate: c.ca}}, nil
}

type testFunction struct{ uri string }

func (f testFunction) GetFunction(_ context.Context, req *functionspb.GetFunctionRequest) (*functionspb.Function, error) {
	if req.GetName() != loc+"/functions/receiver" {
		return nil, status.Error(codes.NotFound, "function missing")
	}
	return &functionspb.Function{Name: req.Name, Url: f.uri}, nil
}

func TestHTTPDeliveryToGKEAndFunction(t *testing.T) {
	ctx := context.Background()
	got := make(chan received, 2)
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/default/services/receiver" {
			io.WriteString(w, `{"spec":{"ports":[{"port":8080}]}}`)
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		body, _ := io.ReadAll(r.Body)
		got <- received{path: r.URL.Path, header: r.Header.Clone(), body: body}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer backend.Close()
	pemCA := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: backend.Certificate().Raw})
	s, err := Open(t.TempDir(), Options{Client: backend.Client(),
		Clusters:  testCluster{endpoint: strings.TrimPrefix(backend.URL, "https://"), ca: base64.StdEncoding.EncodeToString(pemCA)},
		Functions: testFunction{uri: backend.URL + "/my-project/europe-west1/receiver"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	n := triggerName{Project: "my-project", Location: "europe-west1", ID: "target"}
	gkeDestination := &eventarcpb.Destination{Descriptor_: &eventarcpb.Destination_Gke{Gke: &eventarcpb.GKE{
		Cluster: "local", Location: "europe-west1-b", Namespace: "default", Service: "receiver", Path: "events/receive",
	}}}
	fnDestination := &eventarcpb.Destination{Descriptor_: &eventarcpb.Destination_CloudFunction{CloudFunction: loc + "/functions/receiver"}}
	for _, test := range []struct {
		dest *eventarcpb.Destination
		path string
	}{
		{gkeDestination, "/api/v1/namespaces/default/services/receiver:8080/proxy/events/receive"},
		{fnDestination, "/my-project/europe-west1/receiver"},
	} {
		code := s.deliver(ctx, n, &eventarcpb.Trigger{Destination: test.dest, ServiceAccount: "event-delivery@my-project.iam.gserviceaccount.com"},
			map[string]string{"Ce-Type": "example.test", "Content-Type": "application/json"}, []byte(`{"ok":true}`))
		if code != http.StatusNoContent {
			t.Fatalf("delivery to %s returned %d", test.path, code)
		}
		event := <-got
		if event.path != test.path || event.header.Get("Ce-Type") != "example.test" || event.header.Get("Authorization") == "" || string(event.body) != `{"ok":true}` {
			t.Fatalf("delivery to %s: %+v", test.path, event)
		}
	}
}
