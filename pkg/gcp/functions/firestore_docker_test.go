package functions

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/eventarc/apiv1/eventarcpb"
	firestoreapi "cloud.google.com/go/firestore"
	"cloud.google.com/go/functions/apiv2/functionspb"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/eventarc"
	"github.com/6cclab/stackyard/pkg/gcp/firestore"
	"github.com/6cclab/stackyard/pkg/gcp/storage"
)

func TestDockerFunctionFirestoreWrite(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to run Docker tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	dir := t.TempDir()
	rt := &containers.Docker{Builder: os.Getenv("GCP_LOCAL_FUNCTIONS_BUILDER")}
	st, err := storage.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const bucket = "my-project-function-test"
	if err := st.EnsureBucket("my-project", bucket, "EU"); err != nil {
		t.Fatal(err)
	}
	source := zipOf(t, map[string]string{
		"package.json": `{"name":"firestore-function","version":"1.0.0","dependencies":{"@google-cloud/functions-framework":"^3.4.0"}}`,
		"index.js": `require('@google-cloud/functions-framework').cloudEvent('hello', event => {
			console.log('received ' + event.subject);
		});`,
	})
	if err := st.WriteObject(bucket, "source.zip", "application/zip", bytes.NewReader(source)); err != nil {
		t.Fatal(err)
	}
	logs := &logCollector{added: make(chan struct{}, 1)}
	svc, err := Open(dir, Options{Runtime: rt, Storage: st, Logs: logs})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	fsServer := httptest.NewUnstartedServer(nil)
	_, port, _ := net.SplitHostPort(fsServer.Listener.Addr().String())
	fs, err := firestore.Open(dir, firestore.Options{Runtime: rt, EventsHost: "host.docker.internal:" + port, ExportDelay: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	fsServer.Config.Handler, err = fs.Handler()
	if err != nil {
		t.Fatal(err)
	}
	fsServer.Config.Protocols = new(http.Protocols)
	fsServer.Config.Protocols.SetHTTP1(true)
	fsServer.Config.Protocols.SetUnencryptedHTTP2(true)
	fsServer.Start()
	defer fsServer.Close()
	t.Setenv("FIRESTORE_EMULATOR_HOST", strings.TrimPrefix(fsServer.URL, "http://"))

	eventServer := httptest.NewUnstartedServer(nil)
	events, err := eventarc.Open(dir, eventarc.Options{BaseURL: "http://" + eventServer.Listener.Addr().String(), Firestore: fs, Function: svc.DeliverEvent})
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	eventServer.Config.Handler, err = events.Handler()
	if err != nil {
		t.Fatal(err)
	}
	eventServer.Start()
	defer eventServer.Close()
	svc.SetEventarc(events)

	fn := httpFunction(&functionspb.StorageSource{Bucket: bucket, Object: "source.zip"})
	fn.EventTrigger = &functionspb.EventTrigger{
		EventType: "google.cloud.firestore.document.v1.written",
		EventFilters: []*functionspb.EventFilter{
			{Attribute: "database", Value: "(default)"},
			{Attribute: "document", Value: "orders/{orderId}", Operator: "match-path-pattern"},
		},
	}
	op, err := svc.CreateFunction(ctx, &functionspb.CreateFunctionRequest{Parent: parent, FunctionId: "on-write", Function: fn})
	if err != nil {
		t.Fatal(err)
	}
	done, err := svc.WaitOperation(ctx, &longrunningpb.WaitOperationRequest{Name: op.Name, Timeout: durationpb.New(8 * time.Minute)})
	if err != nil || !done.GetDone() || done.GetError() != nil {
		t.Fatalf("function deployment: %v, %v", done, err)
	}
	got := &functionspb.Function{}
	if err := done.GetResponse().UnmarshalTo(got); err != nil {
		t.Fatal(err)
	}
	trigger, err := events.GetTrigger(ctx, &eventarcpb.GetTriggerRequest{Name: got.GetEventTrigger().GetTrigger()})
	if err != nil || trigger.GetDestination().GetCloudFunction() != got.Name {
		t.Fatalf("managed trigger: %v, %v", trigger, err)
	}
	client, err := firestoreapi.NewClient(ctx, "my-project")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := client.Doc("orders/new-order").Set(ctx, map[string]any{"paid": true}); err != nil {
		t.Fatal(err)
	}
	logs.waitFor(t, func(log *loggingpb.LogEntry) bool {
		return log.GetTextPayload() == "received documents/orders/new-order"
	})
}
