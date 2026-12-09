package bigtable

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigtable"

	"github.com/6cclab/stackyard/pkg/containers"
)

// TestRowsTiming measures saving and loading 10,000 rows (three cells
// each), and checks they are all there after. It reports the times; it
// asserts none. Docker only.
func TestRowsTiming(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute) // a backstop
	defer cancel()
	svc, err := Open(t.TempDir(), Options{Runtime: &containers.Docker{}})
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
	defer func() { svc.Close(); srv.Close() }()
	t.Setenv("BIGTABLE_EMULATOR_HOST", strings.TrimPrefix(srv.URL, "http://"))

	ia, err := bigtable.NewInstanceAdminClient(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	defer ia.Close()
	if err := ia.CreateInstanceWithClusters(ctx, &bigtable.InstanceWithClustersConfig{InstanceID: "big-db1", DisplayName: "Big",
		Clusters: []bigtable.ClusterConfig{{ClusterID: "big-c1", Zone: "europe-west1-b", NumNodes: 1}}}); err != nil {
		t.Fatal(err)
	}
	ta, err := bigtable.NewAdminClient(ctx, project, "big-db1")
	if err != nil {
		t.Fatal(err)
	}
	defer ta.Close()
	if err := ta.CreateTableFromConf(ctx, &bigtable.TableConf{TableID: "events", Families: map[string]bigtable.GCPolicy{"cf1": bigtable.MaxVersionsPolicy(1)}}); err != nil {
		t.Fatal(err)
	}
	client, err := bigtable.NewClient(ctx, project, "big-db1")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	tbl := client.Open("events")
	const rows = 10000
	for from := 0; from < rows; from += 1000 {
		var keys []string
		var muts []*bigtable.Mutation
		for i := from; i < from+1000; i++ {
			m := bigtable.NewMutation()
			ts := bigtable.Time(time.Unix(1_700_000_000+int64(i), 0))
			m.Set("cf1", "kind", ts, []byte("signup"))
			m.Set("cf1", "payload", ts, []byte(strings.Repeat("x", 100)))
			m.Set("cf1", "amount", ts, []byte(fmt.Sprint(float64(i)/3)))
			keys, muts = append(keys, fmt.Sprintf("user#%06d", i)), append(muts, m)
		}
		if _, err := tbl.ApplyBulk(ctx, keys, muts); err != nil {
			t.Fatal(err)
		}
	}

	const inst = "projects/" + project + "/instances/big-db1"
	started := time.Now()
	if err := svc.dumpInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	save := time.Since(started)
	path, _ := svc.rowsPath(inst)
	info, _ := os.Stat(path)
	started = time.Now()
	if err := svc.loadInstanceRows(ctx, inst, path); err != nil {
		t.Fatal(err)
	}
	load := time.Since(started)
	t.Logf("%d rows: save %s, load %s, file %d KB", rows, save.Round(time.Millisecond), load.Round(time.Millisecond), info.Size()/1024)
	n := 0
	if err := tbl.ReadRows(ctx, bigtable.InfiniteRange(""), func(bigtable.Row) bool { n++; return true }); err != nil || n != rows {
		t.Errorf("rows after the load: %d %v", n, err)
	}
}
