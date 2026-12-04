package bigtable

// Against the real emulator in Docker: runs only with
// LOCAL_STACK_DOCKER_TESTS=1.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"cloud.google.com/go/bigtable"
	"google.golang.org/grpc/codes"

	"local-stack/pkg/containers"
)

func TestRealEmulator(t *testing.T) {
	if os.Getenv("LOCAL_STACK_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set LOCAL_STACK_DOCKER_TESTS=1")
	}
	ctx := context.Background()
	dir := t.TempDir()

	open := func() (*Service, *httptest.Server) {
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
		t.Setenv("BIGTABLE_EMULATOR_HOST", strings.TrimPrefix(srv.URL, "http://"))
		return svc, srv
	}
	svc, srv := open()
	defer func() { svc.Close(); srv.Close() }()

	ia, err := bigtable.NewInstanceAdminClient(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	defer ia.Close()
	if err := ia.CreateInstanceWithClusters(ctx, &bigtable.InstanceWithClustersConfig{InstanceID: "orders-db", DisplayName: "Orders",
		Clusters: []bigtable.ClusterConfig{{ClusterID: "orders-c1", Zone: "europe-west1-b", NumNodes: 1}}}); err != nil {
		t.Fatal(err)
	}
	ta, err := bigtable.NewAdminClient(ctx, project, "orders-db")
	if err != nil {
		t.Fatal(err)
	}
	defer ta.Close()
	if err := ta.CreateTableFromConf(ctx, &bigtable.TableConf{TableID: "events", Families: map[string]bigtable.GCPolicy{"cf1": bigtable.MaxVersionsPolicy(1)}}); err != nil {
		t.Fatal(err)
	}
	// The emulator's own errors pass through.
	if err := ta.CreateTable(ctx, "events"); code(err) != codes.AlreadyExists {
		t.Errorf("duplicate table: %v", err)
	}
	if _, err := ta.TableInfo(ctx, "nope"); code(err) != codes.NotFound {
		t.Errorf("missing table: %v", err)
	}
	if err := ta.UpdateTableWithDeletionProtection(ctx, "events", bigtable.Protected); err != nil {
		t.Fatal(err)
	}

	client, err := bigtable.NewClient(ctx, project, "orders-db")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	tbl := client.Open("events")
	mut := bigtable.NewMutation()
	mut.Set("cf1", "name", bigtable.Now(), []byte("signup"))
	if err := tbl.Apply(ctx, "user#1", mut); err != nil {
		t.Fatal(err)
	}
	rows := 0
	if err := tbl.ReadRows(ctx, bigtable.PrefixRange("user#"), func(r bigtable.Row) bool { rows++; return true }); err != nil || rows != 1 {
		t.Fatalf("read rows: %d %v", rows, err)
	}
	if sum, _ := svc.Summary(ctx, project); len(sum.Instances) != 1 || strings.Join(sum.Instances[0].Tables, ",") != "events" {
		t.Errorf("summary: %+v", sum)
	}

	// A restart brings the table back with its settings, and no rows.
	client.Close()
	ta.Close()
	ia.Close()
	svc.Close()
	srv.Close()
	svc, srv = open()
	ta2, err := bigtable.NewAdminClient(ctx, project, "orders-db")
	if err != nil {
		t.Fatal(err)
	}
	defer ta2.Close()
	info, err := ta2.TableInfo(ctx, "events")
	if err != nil || info.DeletionProtection != bigtable.Protected || len(info.FamilyInfos) != 1 || info.FamilyInfos[0].GCPolicy != "versions() > 1" {
		t.Fatalf("table after restart: %+v %v", info, err)
	}
	client2, _ := bigtable.NewClient(ctx, project, "orders-db")
	defer client2.Close()
	rows = 0
	if err := client2.Open("events").ReadRows(ctx, bigtable.PrefixRange("user#"), func(r bigtable.Row) bool { rows++; return true }); err != nil || rows != 0 {
		t.Errorf("rows after a restart: %d %v", rows, err)
	}
}
