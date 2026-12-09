package bigtable

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/bigtable"
	admin "cloud.google.com/go/bigtable/admin/apiv2/adminpb"
	pb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/containers"
)

func TestDockerBackupAuthorizedViewAndChangeStream(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	var clock atomic.Int64
	clock.Store(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	svc, err := Open(t.TempDir(), Options{Runtime: &containers.Docker{}, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	h, err := svc.Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	defer srv.Close()
	t.Setenv("BIGTABLE_EMULATOR_HOST", strings.TrimPrefix(srv.URL, "http://"))
	const (
		instanceID   = "orders-db"
		clusterID    = "orders-c1"
		instanceName = "projects/" + project + "/instances/" + instanceID
		tableName    = instanceName + "/tables/events"
	)
	ia, err := bigtable.NewInstanceAdminClient(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	defer ia.Close()
	if err := ia.CreateInstanceWithClusters(ctx, &bigtable.InstanceWithClustersConfig{
		InstanceID: instanceID, DisplayName: "Orders",
		Clusters: []bigtable.ClusterConfig{{ClusterID: clusterID, Zone: "europe-west1-b", NumNodes: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	ta, err := bigtable.NewAdminClient(ctx, project, instanceID)
	if err != nil {
		t.Fatal(err)
	}
	defer ta.Close()
	conn, err := grpc.NewClient(srv.Listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	tables := admin.NewBigtableTableAdminClient(conn)
	if _, err := tables.CreateTable(ctx, &admin.CreateTableRequest{
		Parent: instanceName, TableId: "events", Table: &admin.Table{
			ColumnFamilies:     map[string]*admin.ColumnFamily{"data": {}},
			ChangeStreamConfig: &admin.ChangeStreamConfig{RetentionPeriod: durationpb.New(24 * time.Hour)},
			AutomatedBackupConfig: &admin.Table_AutomatedBackupPolicy_{AutomatedBackupPolicy: &admin.Table_AutomatedBackupPolicy{
				Frequency: durationpb.New(24 * time.Hour), RetentionPeriod: durationpb.New(48 * time.Hour),
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	client, err := bigtable.NewClient(ctx, project, instanceID)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	mut := bigtable.NewMutation()
	mut.Set("data", "status", bigtable.Time(now()), []byte("paid"))
	mut.Set("data", "private", bigtable.Time(now()), []byte("hidden"))
	if err := client.Open("events").Apply(ctx, "shop#1", mut); err != nil {
		t.Fatal(err)
	}

	t.Run("backup restores rows", func(t *testing.T) {
		if err := ta.CreateBackup(ctx, "events", clusterID, "manual", now().Add(8*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := ta.RestoreTable(ctx, "restored", clusterID, "manual"); err != nil {
			t.Fatal(err)
		}
		row, err := client.Open("restored").ReadRow(ctx, "shop#1")
		if err != nil || len(row["data"]) != 2 || string(row["data"][1].Value) != "paid" {
			t.Fatalf("restored row: %v, %v", row, err)
		}
	})
	t.Run("a snapshot restores independently of the source", func(t *testing.T) {
		const cluster = instanceName + "/clusters/" + clusterID
		snapshot, err := tables.SnapshotTable(ctx, &admin.SnapshotTableRequest{
			Name: tableName, Cluster: cluster, SnapshotId: "point-in-time", Ttl: durationpb.New(8 * time.Hour),
		})
		if err != nil || !snapshot.GetDone() {
			t.Fatalf("snapshot: %v, %v", snapshot, err)
		}
		restore, err := tables.CreateTableFromSnapshot(ctx, &admin.CreateTableFromSnapshotRequest{
			Parent: instanceName, TableId: "from-snapshot", SourceSnapshot: cluster + "/snapshots/point-in-time",
		})
		if err != nil || !restore.GetDone() {
			t.Fatalf("restore snapshot: %v, %v", restore, err)
		}
		row, err := client.Open("from-snapshot").ReadRow(ctx, "shop#1")
		if err != nil || len(row["data"]) != 2 {
			t.Fatalf("snapshot rows: %v, %v", row, err)
		}
	})
	t.Run("authorized view denies rows outside prefix", func(t *testing.T) {
		view := &bigtable.SubsetViewConf{}
		view.AddRowPrefix([]byte("shop#"))
		view.AddFamilySubsetQualifierPrefix("data", []byte("stat"))
		if err := ta.CreateAuthorizedView(ctx, &bigtable.AuthorizedViewConf{
			TableID: "events", AuthorizedViewID: "only-shop", AuthorizedView: view,
		}); err != nil {
			t.Fatal(err)
		}
		tbl := client.OpenAuthorizedView("events", "only-shop")
		if _, err := tbl.ReadRow(ctx, "other#1"); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("outside view: %v", err)
		}
		if err := tbl.Apply(ctx, "shop#1", mut); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("write outside allowed qualifiers: %v", err)
		}
		row, err := tbl.ReadRow(ctx, "shop#1")
		if err != nil || len(row["data"]) != 1 || string(row["data"][0].Value) != "paid" {
			t.Fatalf("row through view: %v, %v", row, err)
		}
		var count int
		err = tbl.ReadRows(ctx, bigtable.InfiniteRange(""), func(row bigtable.Row) bool {
			count++
			return true
		})
		if err != nil || count != 1 {
			t.Fatalf("scan through view returned %d rows, %v", count, err)
		}
	})
	t.Run("change stream reads a write", func(t *testing.T) {
		data := pb.NewBigtableClient(conn)
		partitions, err := data.GenerateInitialChangeStreamPartitions(ctx, &pb.GenerateInitialChangeStreamPartitionsRequest{TableName: tableName})
		if err != nil {
			t.Fatal(err)
		}
		partition, err := partitions.Recv()
		if err != nil {
			t.Fatal(err)
		}
		readCtx, stopRead := context.WithCancel(ctx)
		defer stopRead()
		stream, err := data.ReadChangeStream(readCtx, &pb.ReadChangeStreamRequest{
			TableName: tableName, Partition: partition.Partition,
			StartFrom: &pb.ReadChangeStreamRequest_StartTime{StartTime: timestamppb.New(now())},
		})
		if err != nil {
			t.Fatal(err)
		}
		record, err := stream.Recv()
		change := record.GetDataChange()
		if err != nil || string(change.GetRowKey()) != "shop#1" || !change.GetDone() ||
			len(change.GetChunks()) != 2 || string(change.Chunks[0].GetMutation().GetSetCell().GetValue()) != "paid" {
			t.Fatalf("change record: %v, %v", record, err)
		}
	})
	clock.Add(int64(24 * time.Hour))
	if err := svc.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	backups, err := tables.ListBackups(ctx, &admin.ListBackupsRequest{Parent: instanceName + "/clusters/" + clusterID})
	if err != nil || len(backups.GetBackups()) != 1 || !strings.Contains(backups.Backups[0].Name, "/backups/auto-events-") {
		t.Fatalf("backups after clock tick: %v, %v", backups, err)
	}
}
