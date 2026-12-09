package datastore

import (
	"archive/zip"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	client "cloud.google.com/go/datastore"
	datastoreadmin "cloud.google.com/go/datastore/admin/apiv1"
	"cloud.google.com/go/datastore/admin/apiv1/adminpb"
	fsadmin "cloud.google.com/go/firestore/apiv1/admin/adminpb"
	functionclient "cloud.google.com/go/functions/apiv2"
	"cloud.google.com/go/functions/apiv2/functionspb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"github.com/googleapis/google-cloudevents-go/cloud/datastoredata"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
	"github.com/6cclab/stackyard/pkg/gcp/firestore"
	"github.com/6cclab/stackyard/pkg/gcp/functions"
	"github.com/6cclab/stackyard/pkg/gcp/storage"
)

func TestDockerDatastoreAdminAndFunction(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	dir := t.TempDir()
	const project = "my-project"
	const bucket = "datastore-exports"
	store, err := storage.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.EnsureBucket(project, bucket, "EU"); err != nil {
		t.Fatal(err)
	}
	var clock atomic.Int64
	clock.Store(time.Date(2026, 2, 2, 10, 0, 0, 0, time.UTC).UnixNano())
	now := func() time.Time { return time.Unix(0, clock.Load()) }
	fs, err := firestore.Open(dir, firestore.Options{Now: now})
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	events := deployEntityFunction(t, ctx, dir, store, fs)
	start := func() (*Service, *httptest.Server) {
		svc, err := Open(dir, Options{
			Runtime: &containers.Docker{}, Events: fs, Storage: store, ExportDelay: time.Hour,
			Now: now,
		})
		if err != nil {
			t.Fatal(err)
		}
		h, err := svc.Handler()
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewUnstartedServer(h)
		srv.Config.Protocols = new(http.Protocols)
		srv.Config.Protocols.SetHTTP1(true)
		srv.Config.Protocols.SetUnencryptedHTTP2(true)
		srv.Start()
		t.Setenv("DATASTORE_EMULATOR_HOST", srv.Listener.Addr().String())
		return svc, srv
	}
	svc, srv := start()
	defer func() { srv.Close(); svc.Close() }()
	c, err := client.NewClient(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	const named = "entities-db"
	const namedDB = "projects/" + project + "/databases/" + named
	fs.SetDatastoreSnapshots(svc)
	if _, err := fs.CreateDatabase(ctx, &fsadmin.CreateDatabaseRequest{Parent: "projects/" + project, DatabaseId: named,
		Database: &fsadmin.Database{Type: fsadmin.Database_DATASTORE_MODE, LocationId: "eur3"},
	}); err != nil {
		t.Fatal(err)
	}
	namedClient, err := client.NewClientWithDatabase(ctx, project, named)
	if err != nil {
		t.Fatal(err)
	}
	key := client.NameKey("Order", "created", nil)
	if _, err := namedClient.Put(ctx, key, &order{Status: "new", Total: 17}); err != nil {
		t.Fatal(err)
	}
	namedClient.Close()
	select {
	case ev := <-events:
		var data datastoredata.EntityEventData
		if err := proto.Unmarshal([]byte(ev.Body), &data); err != nil {
			t.Fatal(err)
		}
		if ev.Headers["Ce-Type"] != "google.cloud.datastore.entity.v1.created" || ev.Headers["Ce-Entity"] != "Order/created" ||
			ev.Headers["Ce-Database"] != named || data.GetOldValue() != nil ||
			data.GetValue().GetEntity().GetProperties()["Total"].GetIntegerValue() != 17 {
			t.Fatalf("function event: %v %v", ev.Headers, &data)
		}
	case <-ctx.Done():
		t.Fatal("the Datastore write never reached the function")
	}

	if _, err := c.Put(ctx, key, &order{Status: "new", Total: 22}); err != nil {
		t.Fatal(err)
	}
	private := client.NameKey("Private", "excluded", nil)
	if _, err := c.Put(ctx, private, &order{Status: "new", Total: 30}); err != nil {
		t.Fatal(err)
	}
	q := client.NewQuery("Order").FilterField("Status", "=", "new").Order("-Total")
	var results []order
	if _, err := c.GetAll(ctx, q, &results); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("query without index: %v", err)
	}
	if _, err := c.Count(ctx, q); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("aggregation without index: %v", err)
	}
	// Index creation uses the REST Admin client, and polling goes to the
	// project-scoped Operations API on the same endpoint.
	a, err := datastoreadmin.NewDatastoreAdminRESTClient(ctx, option.WithEndpoint(srv.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	op, err := a.CreateIndex(ctx, &adminpb.CreateIndexRequest{ProjectId: project, Index: &adminpb.Index{
		Kind: "Order", Ancestor: adminpb.Index_NONE,
		Properties: []*adminpb.Index_IndexedProperty{{Name: "Status", Direction: adminpb.Index_ASCENDING}, {Name: "Total", Direction: adminpb.Index_DESCENDING}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetAll(ctx, q, &results); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("query with building index: %v", err)
	}
	clock.Add(int64(indexBuildTime))
	if err := svc.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := op.Poll(ctx); err != nil || !op.Done() {
		t.Fatalf("index operation: done %v, %v", op.Done(), err)
	}
	if _, err := c.GetAll(ctx, q, &results); err != nil || len(results) != 1 || results[0].Total != 22 {
		t.Fatalf("query with index: %v %v", results, err)
	}
	// Use the gRPC Admin transport for managed transfers.
	ga, err := datastoreadmin.NewDatastoreAdminClient(ctx, option.WithEndpoint(srv.Listener.Addr().String()),
		option.WithoutAuthentication(), option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer ga.Close()
	exp, err := ga.ExportEntities(ctx, &adminpb.ExportEntitiesRequest{ProjectId: project,
		OutputUrlPrefix: "gs://" + bucket + "/orders", EntityFilter: &adminpb.EntityFilter{Kinds: []string{"Order"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	exported, err := exp.Poll(ctx)
	if err != nil || !exp.Done() {
		t.Fatalf("export: %v %v", exported, err)
	}
	const target = "other-project"
	imp, err := ga.ImportEntities(ctx, &adminpb.ImportEntitiesRequest{ProjectId: target, InputUrl: exported.GetOutputUrl()})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if err := imp.Poll(ctx); err != nil || !imp.Done() {
		t.Fatalf("import: done %v, %v", imp.Done(), err)
	}
	other, err := client.NewClient(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	var copied order
	if err := other.Get(ctx, key, &copied); err != nil || copied.Total != 22 {
		t.Fatalf("imported: %v %v", copied, err)
	}
	if err := other.Get(ctx, private, &copied); err != client.ErrNoSuchEntity {
		t.Fatalf("excluded kind imported: %v", err)
	}
	// The Firestore Admin API also snapshots Datastore-mode databases.
	if _, err := fs.CreateBackupSchedule(ctx, &fsadmin.CreateBackupScheduleRequest{Parent: namedDB,
		BackupSchedule: &fsadmin.BackupSchedule{Retention: durationpb.New(7 * 24 * time.Hour),
			Recurrence: &fsadmin.BackupSchedule_DailyRecurrence{DailyRecurrence: &fsadmin.DailyRecurrence{}}},
	}); err != nil {
		t.Fatal(err)
	}

	clock.Add(int64(24 * time.Hour))
	if err := fs.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	const loc = "projects/" + project + "/locations/eur3"
	backups, err := fs.ListBackups(ctx, &fsadmin.ListBackupsRequest{Parent: loc})
	if err != nil || len(backups.GetBackups()) != 1 {
		t.Fatalf("Datastore backup: %v %v", backups, err)
	}
	backup := backups.GetBackups()[0].GetName()
	rop, err := fs.RestoreDatabase(ctx, &fsadmin.RestoreDatabaseRequest{Parent: loc, DatabaseId: "restored-entities", Backup: backup})
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	rop, err = fs.GetOperation(ctx, &longrunningpb.GetOperationRequest{Name: rop.GetName()})
	if err != nil || !rop.GetDone() || rop.GetError() != nil {
		t.Fatalf("Datastore restore: %v %v", rop, err)
	}
	rc, err := client.NewClientWithDatabase(ctx, project, "restored-entities")
	if err != nil {
		t.Fatal(err)
	}
	if err := rc.Get(ctx, key, &copied); err != nil || copied.Total != 17 {
		t.Fatalf("restored entity: %v %v", copied, err)
	}
	rc.Close()
	srv.Close()
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	svc, srv = start()
	fs.SetDatastoreSnapshots(svc)
	namedClient, err = client.NewClientWithDatabase(ctx, project, named)
	if err != nil {
		t.Fatal(err)
	}
	defer namedClient.Close()
	if err := namedClient.Get(ctx, key, &copied); err != nil || copied.Total != 17 {
		t.Fatalf("named database after restart: %v %v", copied, err)
	}
}

func deployEntityFunction(t *testing.T, ctx context.Context, dir string, store *storage.Service, fs *firestore.Service) <-chan containerstest.Echo {
	t.Helper()
	rt := containerstest.New()
	srv := httptest.NewUnstartedServer(nil)
	fn, err := functions.Open(dir, functions.Options{
		Firestore: fs, Runtime: rt, Storage: store, BaseURL: "http://" + srv.Listener.Addr().String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close(); fn.Close() })
	srv.Config.Handler, err = fn.Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv.Start()
	a, err := functionclient.NewFunctionRESTClient(ctx, option.WithEndpoint(srv.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	var source bytes.Buffer
	z := zip.NewWriter(&source)
	f, err := z.Create("index.js")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("exports.onEntity = () => {};")); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteObject("datastore-exports", "function.zip", "application/zip", &source); err != nil {
		t.Fatal(err)
	}
	op, err := a.CreateFunction(ctx, &functionspb.CreateFunctionRequest{
		Parent: "projects/my-project/locations/europe-west1", FunctionId: "on-entity",
		Function: &functionspb.Function{
			Environment: functionspb.Environment_GEN_2,
			BuildConfig: &functionspb.BuildConfig{
				Runtime: "nodejs22", EntryPoint: "onEntity", Source: &functionspb.Source{Source: &functionspb.Source_StorageSource{StorageSource: &functionspb.StorageSource{Bucket: "datastore-exports", Object: "function.zip"}}},
			},
			EventTrigger: &functionspb.EventTrigger{
				EventType: "google.cloud.datastore.entity.v1.created",
				EventFilters: []*functionspb.EventFilter{
					{Attribute: "database", Value: "entities-db"},
					{Attribute: "entity", Value: "Order/{id}", Operator: "match-path-pattern"},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := fn.WaitOperation(ctx, &longrunningpb.WaitOperationRequest{Name: op.Name(), Timeout: durationpb.New(20 * time.Second)})
	if err != nil || !res.GetDone() || res.GetError() != nil {
		t.Fatalf("deploy function: %v %v", res, err)
	}
	return rt.Events
}
