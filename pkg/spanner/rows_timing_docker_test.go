package spanner

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	instance "cloud.google.com/go/spanner/admin/instance/apiv1"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
)

// TestRowsTiming measures saving and loading 10,000 rows, and checks they
// are all there after. It reports the times; it asserts none. Docker only.
func TestRowsTiming(t *testing.T) {
	if os.Getenv("GCP_LOCAL_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set GCP_LOCAL_DOCKER_TESTS=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute) // a backstop
	defer cancel()
	var clock atomic.Int64
	st := startRows(t, t.TempDir(), &clock)
	defer func() { st.stop() }()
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
	op, err := ia.CreateInstance(ctx, &instancepb.CreateInstanceRequest{Parent: "projects/my-project", InstanceId: "main",
		Instance: &instancepb.Instance{Config: "projects/my-project/instanceConfigs/regional-europe-west1", DisplayName: "Main", NodeCount: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	const name = "projects/my-project/instances/main/databases/big"
	dbOp, err := da.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{Parent: "projects/my-project/instances/main", CreateStatement: "CREATE DATABASE `big`",
		ExtraStatements: []string{"CREATE TABLE events (id INT64 NOT NULL, kind STRING(30), payload STRING(200), amount FLOAT64, happened TIMESTAMP) PRIMARY KEY (id)"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dbOp.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	c, err := spanner.NewClient(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	const rows = 10000
	for from := 0; from < rows; from += 1000 {
		var ms []*spanner.Mutation
		for i := from; i < from+1000; i++ {
			ms = append(ms, spanner.InsertMap("events", map[string]any{"id": i, "kind": "signup", "payload": strings.Repeat("x", 100), "amount": float64(i) / 3, "happened": time.Unix(1_700_000_000+int64(i), 0)}))
		}
		if _, err := c.Apply(ctx, ms); err != nil {
			t.Fatal(err)
		}
	}
	started := time.Now()
	if err := st.svc.dumpDatabase(ctx, name); err != nil {
		t.Fatal(err)
	}
	save := time.Since(started)
	path, _ := st.svc.rowsPath(name)
	info, _ := os.Stat(path)
	ddl, err := st.svc.databases.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: name})
	if err != nil {
		t.Fatal(err)
	}
	started = time.Now()
	if err := st.svc.loadRows(ctx, name, ddl.Statements, false); err != nil {
		t.Fatal(err)
	}
	load := time.Since(started)
	t.Logf("%d rows: save %s, load %s, file %d KB", rows, save.Round(time.Millisecond), load.Round(time.Millisecond), info.Size()/1024)
	var count int64
	if r := queryAll(t, c, "SELECT COUNT(*) FROM events"); len(r) != 1 || r[0].Columns(&count) != nil || count != rows {
		t.Errorf("rows after load: %d", count)
	}
}
