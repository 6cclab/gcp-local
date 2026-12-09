package spanner

// Against the real emulator in Docker: runs only with
// STACKYARD_DOCKER_TESTS=1.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	instance "cloud.google.com/go/spanner/admin/instance/apiv1"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"google.golang.org/api/iterator"

	"github.com/6cclab/stackyard/pkg/containers"
)

func TestRealEmulator(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	// A backstop: the clients retry an unavailable service until it ends.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dir := t.TempDir()

	start := func() (*Service, *httptest.Server) {
		svc, err := Open(dir, Options{Runtime: &containers.Docker{}})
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
		t.Setenv("SPANNER_EMULATOR_HOST", strings.TrimPrefix(srv.URL, "http://"))
		return svc, srv
	}
	svc, srv := start()
	defer func() { svc.Close(); srv.Close() }()

	// The admin clients, as Terraform's configs name the instance config.
	ia, err := instance.NewInstanceAdminClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer ia.Close()
	da, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer da.Close()
	createOp, err := ia.CreateInstance(ctx, &instancepb.CreateInstanceRequest{
		Parent: "projects/my-project", InstanceId: "main",
		Instance: &instancepb.Instance{Config: "projects/my-project/instanceConfigs/regional-europe-west1", DisplayName: "Main", NodeCount: 1, Labels: map[string]string{"env": "dev"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := createOp.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	dbOp, err := da.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent: "projects/my-project/instances/main", CreateStatement: "CREATE DATABASE `shop`",
		ExtraStatements: []string{"CREATE TABLE orders (id INT64 NOT NULL, status STRING(20)) PRIMARY KEY (id)"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dbOp.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	ddlOp, err := da.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{
		Database: "projects/my-project/instances/main/databases/shop", Statements: []string{"CREATE INDEX ByStatus ON orders (status)"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ddlOp.Wait(ctx); err != nil {
		t.Fatal(err)
	}

	// Rows are the emulator's: write, read, query.
	const dbName = "projects/my-project/instances/main/databases/shop"
	c, err := spanner.NewClient(ctx, dbName)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Apply(ctx, []*spanner.Mutation{
		spanner.InsertMap("orders", map[string]any{"id": 1, "status": "new"}),
		spanner.InsertMap("orders", map[string]any{"id": 2, "status": "paid"}),
	}); err != nil {
		t.Fatal(err)
	}
	row, err := c.Single().ReadRow(ctx, "orders", spanner.Key{2}, []string{"status"})
	var status string
	if err != nil || row.Columns(&status) != nil || status != "paid" {
		t.Fatalf("read: %q %v", status, err)
	}
	if n := countOrders(t, c, "new"); n != 1 {
		t.Errorf("orders with status new: %d", n)
	}

	// IAM, which the emulator doesn't have, is gcp-local's.
	policy := `{"policy":{"bindings":[{"role":"roles/spanner.databaseUser","members":["user:a@example.com"]}]}}`
	res, err := http.Post(srv.URL+"/v1/"+dbName+":setIamPolicy", "application/json", strings.NewReader(policy))
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("setIamPolicy: %v %v", res, err)
	}
	res.Body.Close()

	// Instances, databases, DDL and rows survive a restart.
	c.Close()
	svc.Close()
	srv.Close()
	svc, srv = start()
	ia2, err := instance.NewInstanceAdminClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer ia2.Close()
	inst, err := ia2.GetInstance(ctx, &instancepb.GetInstanceRequest{Name: "projects/my-project/instances/main"})
	if err != nil || inst.DisplayName != "Main" || inst.NodeCount != 1 || inst.Labels["env"] != "dev" ||
		inst.Config != "projects/my-project/instanceConfigs/regional-europe-west1" {
		t.Fatalf("instance after a restart: %v %v", inst, err)
	}
	da2, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer da2.Close()
	ddl, err := da2.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: dbName})
	if err != nil || len(ddl.Statements) != 2 || !strings.Contains(ddl.Statements[1], "ByStatus") {
		t.Fatalf("ddl after a restart: %v %v", ddl, err)
	}
	c2, err := spanner.NewClient(ctx, dbName)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if n := countOrders(t, c2, "new"); n != 1 {
		t.Errorf("orders with status new after a restart: %d, want 1", n)
	}
	if n := countOrders(t, c2, "paid"); n != 1 {
		t.Errorf("orders with status paid after a restart: %d, want 1", n)
	}
	if _, err := c2.Apply(ctx, []*spanner.Mutation{spanner.InsertMap("orders", map[string]any{"id": 3, "status": "new"})}); err != nil {
		t.Errorf("write after a restart: %v", err)
	}
	res, err = http.Post(srv.URL+"/v1/"+dbName+":getIamPolicy", "application/json", strings.NewReader("{}"))
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("getIamPolicy: %v %v", res, err)
	}
	res.Body.Close()

	// Deleting the instance is recorded too.
	if err := ia2.DeleteInstance(ctx, &instancepb.DeleteInstanceRequest{Name: "projects/my-project/instances/main"}); err != nil {
		t.Fatal(err)
	}
	if sums, err := svc.Summaries("my-project"); err != nil || len(sums) != 0 {
		t.Errorf("recorded after delete: %v %v", sums, err)
	}
}

func countOrders(t *testing.T, c *spanner.Client, status string) int {
	t.Helper()
	it := c.Single().Query(context.Background(), spanner.Statement{SQL: "SELECT id FROM orders WHERE status = @s", Params: map[string]any{"s": status}})
	defer it.Stop()
	n := 0
	for {
		_, err := it.Next()
		if err == iterator.Done {
			return n
		}
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
}
