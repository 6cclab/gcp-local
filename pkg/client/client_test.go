package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"cloud.google.com/go/storage"
	"google.golang.org/api/iterator"

	"local-stack/pkg/localstack"
	lspubsub "local-stack/pkg/pubsub"
	lssecrets "local-stack/pkg/secretmanager"
	lsstorage "local-stack/pkg/storage"
)

// serve runs h like `local-stack start` does: HTTP/1 and unencrypted HTTP/2
// on one port, with the health check answering this process's pid.
func serve(t *testing.T, h http.Handler) string {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == localstack.HealthPath {
			json.NewEncoder(w).Encode(localstack.Health{Status: "ok", PID: os.Getpid()})
			return
		}
		h.ServeHTTP(w, r)
	}))
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	t.Cleanup(srv.Close)
	return srv.URL
}

// startStack runs Storage, Pub/Sub and Secret Manager in-process and records
// them in a run state under pid, as `local-stack start` would.
func startStack(t *testing.T, pid int) {
	dir := t.TempDir()
	t.Setenv("LOCAL_STACK_HOME", t.TempDir())
	for _, v := range []string{"STORAGE_EMULATOR_HOST", "PUBSUB_EMULATOR_HOST", "GOOGLE_CLOUD_PROJECT"} {
		t.Setenv(v, "") // restored after the test; SetEndpoints sets them
	}
	st, err := lsstorage.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ps, err := lspubsub.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })
	sm, err := lssecrets.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sm.Close() })
	psH, err := ps.Handler()
	if err != nil {
		t.Fatal(err)
	}
	smH, err := sm.Handler()
	if err != nil {
		t.Fatal(err)
	}
	// BigQuery: an answer to a datasets list, recording the path asked.
	bq := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bigqueryPaths = append(bigqueryPaths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"kind":"bigquery#datasetList"}`))
	})
	rs := localstack.RunState{PID: pid, Services: []localstack.RunningService{
		{Name: "bigquery", URL: serve(t, bq)},
		{Name: "storage", URL: serve(t, st.Handler())},
		{Name: "pubsub", URL: serve(t, psH)},
		{Name: "secretmanager", URL: serve(t, smH)},
	}}
	if err := localstack.WriteRunState(rs); err != nil {
		t.Fatal(err)
	}
}

var bigqueryPaths []string

func TestSetEndpoints(t *testing.T) {
	ctx := context.Background()
	startStack(t, os.Getpid())
	ep, err := SetEndpoints("my-project")
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("GOOGLE_CLOUD_PROJECT") != "my-project" || !strings.HasPrefix(os.Getenv("STORAGE_EMULATOR_HOST"), "http://") {
		t.Errorf("env: project %q, storage %q", os.Getenv("GOOGLE_CLOUD_PROJECT"), os.Getenv("STORAGE_EMULATOR_HOST"))
	}

	// Cloud Storage and Pub/Sub, configured only by the environment.
	gcs, err := storage.NewClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer gcs.Close()
	if err := gcs.Bucket("my-project-data").Create(ctx, "my-project", nil); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	ps, err := pubsub.NewClient(ctx, "my-project")
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()
	if _, err := ps.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: "projects/my-project/topics/orders"}); err != nil {
		t.Fatalf("create topic: %v", err)
	}

	// Secret Manager, over gRPC and REST, configured by the options.
	create := &secretmanagerpb.CreateSecretRequest{Parent: "projects/my-project", Secret: &secretmanagerpb.Secret{
		Replication: &secretmanagerpb.Replication{Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}}}}}
	grpcClient, err := secretmanager.NewClient(ctx, ep.GRPC("secretmanager")...)
	if err != nil {
		t.Fatal(err)
	}
	defer grpcClient.Close()
	create.SecretId = "over-grpc"
	if _, err := grpcClient.CreateSecret(ctx, create); err != nil {
		t.Fatalf("gRPC: %v", err)
	}
	restClient, err := secretmanager.NewRESTClient(ctx, ep.REST("secretmanager")...)
	if err != nil {
		t.Fatal(err)
	}
	defer restClient.Close()
	create.SecretId = "over-rest"
	if _, err := restClient.CreateSecret(ctx, create); err != nil {
		t.Fatalf("REST: %v", err)
	}

	// BigQuery's Go client, configured by the options.
	bqc, err := bigquery.NewClient(ctx, "my-project", ep.REST("bigquery")...)
	if err != nil {
		t.Fatal(err)
	}
	defer bqc.Close()
	if _, err := bqc.Datasets(ctx).Next(); !errors.Is(err, iterator.Done) {
		t.Errorf("list datasets: %v", err)
	}
	if fmt.Sprint(bigqueryPaths) != "[/bigquery/v2/projects/my-project/datasets]" {
		t.Errorf("BigQuery paths: %v", bigqueryPaths)
	}

	// A service that isn't running fails with an address that says so.
	if u := ep.REST("functions")[0]; u == nil || ep.URL("functions") != "" {
		t.Errorf("functions isn't running, but URL = %q", ep.URL("functions"))
	}
}

func TestSetEndpointsNotRunning(t *testing.T) {
	t.Setenv("LOCAL_STACK_HOME", t.TempDir())
	if _, err := SetEndpoints("my-project"); err != errNotRunning {
		t.Errorf("no run state: %v", err)
	}
	// A run state left by a local-stack that's gone (its pid answers nowhere).
	startStack(t, os.Getpid()+1)
	if _, err := SetEndpoints("my-project"); err != errNotRunning {
		t.Errorf("stale run state: %v", err)
	}
	if _, err := SetEndpoints("Not A Project"); err == nil {
		t.Error("an invalid project ID was accepted")
	}
}

// A run state that puts a service anywhere but this machine is refused, and
// no variable is set, so a client can't reach Google Cloud through it.
func TestSetEndpointsRefusesAServiceThatIsNotLocal(t *testing.T) {
	t.Setenv("LOCAL_STACK_HOME", t.TempDir())
	for _, v := range []string{"STORAGE_EMULATOR_HOST", "PUBSUB_EMULATOR_HOST", "GOOGLE_CLOUD_PROJECT"} {
		t.Setenv(v, "")
	}
	up := serve(t, http.NotFoundHandler())
	for name, bad := range map[string]string{"Google": "https://pubsub.googleapis.com", "missing": ""} {
		rs := localstack.RunState{PID: os.Getpid(), Services: []localstack.RunningService{
			{Name: "storage", URL: up},
			{Name: "pubsub", URL: bad},
		}}
		if err := localstack.WriteRunState(rs); err != nil {
			t.Fatal(err)
		}
		ep, err := SetEndpoints("my-project")
		if err == nil || ep != nil || !strings.Contains(err.Error(), "Refusing to set up clients") {
			t.Errorf("%s: ep = %v, err = %v", name, ep, err)
		}
		if os.Getenv("STORAGE_EMULATOR_HOST") != "" || os.Getenv("GOOGLE_CLOUD_PROJECT") != "" {
			t.Errorf("%s: variables were set despite the refusal", name)
		}
	}
}
