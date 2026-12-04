package main

// Snapshots of Spanner and Bigtable keep their rows. The emulators hold rows
// in memory, so a snapshot depends on the stack saving them when it stops
// (`snapshot save` and `snapshot restore` stop and restart the stack). Runs
// only with GCP_LOCAL_DOCKER_TESTS=1.

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	instance "cloud.google.com/go/spanner/admin/instance/apiv1"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func TestSnapshotKeepsSpannerAndBigtableRows(t *testing.T) {
	if os.Getenv("GCP_LOCAL_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set GCP_LOCAL_DOCKER_TESTS=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute) // a backstop
	defer cancel()
	s := newStack(t, 1)
	s.run("config", "my-project")
	t.Cleanup(func() { s.runErr("reset", "--yes") })
	s.start()
	defer s.stop()

	spannerAddr := fmt.Sprintf("localhost:%d", spannerPort(s.base))
	bigtableAddr := fmt.Sprintf("localhost:%d", s.base+portIndex("bigtable"))
	spannerOpts := []option.ClientOption{option.WithEndpoint(spannerAddr), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))}
	// A client per use: the stack restarts under a snapshot, and its ports may move.
	bigtableOpt := func() (option.ClientOption, func()) {
		conn, err := grpc.NewClient(bigtableAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			t.Fatal(err)
		}
		return option.WithGRPCConn(conn), func() { conn.Close() }
	}

	// Spanner: an instance, a database, two orders.
	const db = "projects/my-project/instances/main/databases/shop"
	ia, err := instance.NewInstanceAdminClient(ctx, spannerOpts...)
	if err != nil {
		t.Fatal(err)
	}
	defer ia.Close()
	da, err := database.NewDatabaseAdminClient(ctx, spannerOpts...)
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
	dbOp, err := da.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{Parent: "projects/my-project/instances/main", CreateStatement: "CREATE DATABASE `shop`",
		ExtraStatements: []string{"CREATE TABLE orders (id INT64 NOT NULL, status STRING(20)) PRIMARY KEY (id)"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dbOp.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	sp, err := spanner.NewClient(ctx, db, spannerOpts...)
	if err != nil {
		t.Fatal(err)
	}
	apply := func(c *spanner.Client, ids ...int) {
		t.Helper()
		var ms []*spanner.Mutation
		for _, id := range ids {
			ms = append(ms, spanner.InsertMap("orders", map[string]any{"id": id, "status": "new"}))
		}
		if _, err := c.Apply(ctx, ms); err != nil {
			t.Fatal(err)
		}
	}
	apply(sp, 1, 2)
	sp.Close()

	// Bigtable: an instance, a table, one row.
	opt, closeConn := bigtableOpt()
	bia, err := bigtable.NewInstanceAdminClient(ctx, "my-project", opt)
	if err != nil {
		t.Fatal(err)
	}
	if err := bia.CreateInstanceWithClusters(ctx, &bigtable.InstanceWithClustersConfig{InstanceID: "orders-bt", DisplayName: "Orders",
		Clusters: []bigtable.ClusterConfig{{ClusterID: "orders-bt-a", Zone: "europe-west1-b", NumNodes: 1}}}); err != nil {
		t.Fatal(err)
	}
	bta, err := bigtable.NewAdminClient(ctx, "my-project", "orders-bt", opt)
	if err != nil {
		t.Fatal(err)
	}
	if err := bta.CreateTableFromConf(ctx, &bigtable.TableConf{TableID: "events", Families: map[string]bigtable.GCPolicy{"cf1": bigtable.MaxVersionsPolicy(1)}}); err != nil {
		t.Fatal(err)
	}
	setRow := func(key string) {
		t.Helper()
		opt, closeConn := bigtableOpt()
		defer closeConn()
		c, err := bigtable.NewClientWithConfig(ctx, "my-project", "orders-bt", bigtable.ClientConfig{MetricsProvider: bigtable.NoopMetricsProvider{}}, opt)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		m := bigtable.NewMutation()
		m.Set("cf1", "kind", bigtable.Now(), []byte("signup"))
		if err := c.Open("events").Apply(ctx, key, m); err != nil {
			t.Fatal(err)
		}
	}
	setRow("user#1")
	closeConn()

	// Save, write more, restore: only what was there at the snapshot is left.
	s.run("snapshot", "save", "rows-base")
	// The stack restarted under the save: new clients.
	sp, err = spanner.NewClient(ctx, db, spannerOpts...)
	if err != nil {
		t.Fatal(err)
	}
	apply(sp, 3)
	sp.Close()
	setRow("user#2")

	s.run("snapshot", "restore", "rows-base")

	sp, err = spanner.NewClient(ctx, db, spannerOpts...)
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	var ids []string
	it := sp.Single().Query(ctx, spanner.Statement{SQL: "SELECT id FROM orders ORDER BY id"})
	defer it.Stop()
	for {
		row, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		var id int64
		if err := row.Columns(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, fmt.Sprint(id))
	}
	if strings.Join(ids, ",") != "1,2" {
		t.Errorf("Spanner orders after the restore: %v, want 1,2", ids)
	}

	opt, closeConn = bigtableOpt()
	defer closeConn()
	bc, err := bigtable.NewClientWithConfig(ctx, "my-project", "orders-bt", bigtable.ClientConfig{MetricsProvider: bigtable.NoopMetricsProvider{}}, opt)
	if err != nil {
		t.Fatal(err)
	}
	defer bc.Close()
	var keys []string
	if err := bc.Open("events").ReadRows(ctx, bigtable.InfiniteRange(""), func(r bigtable.Row) bool { keys = append(keys, r.Key()); return true }); err != nil {
		t.Fatal(err)
	}
	if strings.Join(keys, ",") != "user#1" {
		t.Errorf("Bigtable rows after the restore: %v, want user#1", keys)
	}
}
