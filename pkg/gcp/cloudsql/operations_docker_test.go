package cloudsql

import (
	"context"
	"database/sql"
	"net"
	"strings"
	"sync/atomic"

	"cloud.google.com/go/cloudsqlconn"
	"fmt"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"golang.org/x/oauth2"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/storage"

	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1beta4"
)

func TestDockerOperations(t *testing.T) {
	dockerTest(t)
	dir := t.TempDir()
	store, err := storage.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err = store.EnsureBucket(project, "sql-dumps", "US"); err != nil {
		t.Fatal(err)
	}
	var clock atomic.Int64
	clock.Store(time.Now().Unix())
	svc, err := Open(dir, Options{Runtime: &containers.Docker{}, Storage: store, Now: func() time.Time { return time.Unix(clock.Load(), 0) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	tunnel, err := svc.ListenConnectors("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h, err := svc.Handler()
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(h)
	t.Cleanup(httpServer.Close)
	api, err := sqladmin.NewService(t.Context(), option.WithEndpoint(httpServer.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}

	pg := func(t *testing.T, name string) *sql.DB {
		t.Helper()
		inst, err := svc.getInstance(project, name, "")
		if err != nil {
			t.Fatal(err)
		}
		db := open(t, "pgx", fmt.Sprintf("host=127.0.0.1 port=%d user=postgres password=local-password dbname=orders sslmode=disable", inst["gcpLocalPort"]))
		return db
	}
	exec := func(t *testing.T, db *sql.DB, query string) {
		t.Helper()
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(t *testing.T, db *sql.DB, query, want string) {
		t.Helper()
		var got string
		if err := db.QueryRow(query).Scan(&got); err != nil || got != want {
			t.Fatalf("%s: got %q, want %q, error %v", query, got, want, err)
		}
	}
	create := func(t *testing.T, name, master string) {
		t.Helper()
		settings := &sqladmin.Settings{Tier: "db-f1-micro"}
		instance := &sqladmin.DatabaseInstance{Name: name, MasterInstanceName: master, DatabaseVersion: "POSTGRES_16", RootPassword: "local-password", Settings: settings}
		if master == "" {
			settings.AvailabilityType = "REGIONAL"
			settings.DatabaseFlags = []*sqladmin.DatabaseFlags{{Name: "work_mem", Value: "8192"}}
		} else {
			instance.InstanceType = "READ_REPLICA_INSTANCE"
		}
		doneFn(t, api)(api.Instances.Insert(project, instance).Do())
		if master == "" {
			doneFn(t, api)(api.Databases.Insert(project, name, &sqladmin.Database{Name: "orders"}).Do())
		}
	}
	create(t, "main", "")
	main := pg(t, "main")
	expect(t, main, "SHOW work_mem", "8MB")
	exec(t, main, "CREATE TABLE orders (id int primary key)")
	exec(t, main, "INSERT INTO orders VALUES (1)")

	t.Run("replica", func(t *testing.T) {
		create(t, "reader", "main")
		reader := pg(t, "reader")
		expect(t, reader, "SELECT count(*) FROM orders", "1")
		exec(t, main, "INSERT INTO orders VALUES (2)")
		ctx := t.Context()
		deadline := time.Now().Add(20 * time.Second)
		for {
			var n int
			if err := reader.QueryRowContext(ctx, "SELECT count(*) FROM orders").Scan(&n); err != nil {
				t.Fatal(err)
			} else if n == 2 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("replica did not receive the new row")
			}
		}
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		dialer, err := cloudsqlconn.NewDialer(ctx, cloudsqlconn.WithAdminAPIEndpoint(httpServer.URL+"/"), cloudsqlconn.WithLazyRefresh(),
			cloudsqlconn.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: iamcheck.AdminToken})),
			cloudsqlconn.WithDialFunc(func(ctx context.Context, network, address string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, tunnel.String())
			}))
		if err != nil {
			t.Fatal(err)
		}
		defer dialer.Close()
		connector, err := pgx.ParseConfig("user=postgres password=local-password dbname=orders sslmode=disable")
		if err != nil {
			t.Fatal(err)
		}
		connector.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.Dial(ctx, connectionName(project, "us-central1", "reader"))
		}
		tunneled := stdlib.OpenDB(*connector)
		defer tunneled.Close()
		expect(t, tunneled, "SELECT count(*) FROM orders", "2")

		if _, err := reader.Exec("INSERT INTO orders VALUES (3)"); err == nil {
			t.Fatal("replica accepted a write")
		}
		inst, err := api.Instances.Get(project, "main").Do()
		if err != nil || len(inst.ReplicaNames) != 1 || inst.ReplicaNames[0] != "reader" {
			t.Fatalf("replicaNames: %+v, %v", inst, err)
		}
		doneFn(t, api)(api.Instances.PromoteReplica(project, "reader").Do())
		exec(t, reader, "INSERT INTO orders VALUES (3)")
		expect(t, main, "SELECT count(*) FROM orders", "2")
	})
	t.Run("restore", func(t *testing.T) {
		doneFn(t, api)(api.BackupRuns.Insert(project, "main", &sqladmin.BackupRun{Description: "before delete"}).Do())
		list, err := api.BackupRuns.List(project, "main").Do()
		if err != nil || len(list.Items) != 1 {
			t.Fatalf("backups: %+v, %v", list, err)
		}
		id := list.Items[0].Id
		backup, err := api.BackupRuns.Get(project, "main", id).Do()
		if err != nil || backup.Status != "SUCCESSFUL" {
			t.Fatalf("backup: %+v, %v", backup, err)
		}
		main.Close()
		main = pg(t, "main")
		exec(t, main, "DELETE FROM orders")
		doneFn(t, api)(api.Instances.RestoreBackup(project, "main", &sqladmin.InstancesRestoreBackupRequest{RestoreBackupContext: &sqladmin.RestoreBackupContext{BackupRunId: id}}).Do())
		main.Close()
		main = pg(t, "main")
		expect(t, main, "SELECT count(*) FROM orders", "2")
		doneFn(t, api)(api.BackupRuns.Delete(project, "main", id).Do())
	})
	t.Run("transfer", func(t *testing.T) {
		create(t, "imported", "")
		const uri = "gs://sql-dumps/orders.sql.gz"
		doneFn(t, api)(api.Instances.Export(project, "main", &sqladmin.InstancesExportRequest{ExportContext: &sqladmin.ExportContext{Uri: uri, FileType: "SQL", Databases: []string{"orders"}}}).Do())
		doneFn(t, api)(api.Instances.Import(project, "imported", &sqladmin.InstancesImportRequest{ImportContext: &sqladmin.ImportContext{Uri: uri, FileType: "SQL", Database: "orders"}}).Do())
		expect(t, pg(t, "imported"), "SELECT count(*) FROM orders", "2")
		const csvURI = "gs://sql-dumps/orders.csv"
		doneFn(t, api)(api.Instances.Export(project, "main", &sqladmin.InstancesExportRequest{ExportContext: &sqladmin.ExportContext{Uri: csvURI, FileType: "CSV", Databases: []string{"orders"}, CsvExportOptions: &sqladmin.ExportContextCsvExportOptions{SelectQuery: "SELECT id+10 FROM orders"}}}).Do())
		doneFn(t, api)(api.Instances.Import(project, "imported", &sqladmin.InstancesImportRequest{ImportContext: &sqladmin.ImportContext{Uri: csvURI, FileType: "CSV", Database: "orders", CsvImportOptions: &sqladmin.ImportContextCsvImportOptions{Table: "orders", Columns: []string{"id"}}}}).Do())
		expect(t, pg(t, "imported"), "SELECT count(*) FROM orders WHERE id > 10", "2")

	})
	t.Run("clone", func(t *testing.T) {
		doneFn(t, api)(api.Instances.Clone(project, "main", &sqladmin.InstancesCloneRequest{CloneContext: &sqladmin.CloneContext{DestinationInstanceName: "cloned"}}).Do())
		expect(t, pg(t, "cloned"), "SELECT count(*) FROM orders", "2")
	})
	t.Run("failover", func(t *testing.T) {
		before, err := api.Instances.Get(project, "main").Do()
		if err != nil {
			t.Fatal(err)
		}
		doneFn(t, api)(api.Instances.Failover(project, "main", &sqladmin.InstancesFailoverRequest{}).Do())
		after, err := api.Instances.Get(project, "main").Do()
		if err != nil {
			t.Fatal(err)
		}
		if before.GceZone == before.SecondaryGceZone || before.GceZone != after.SecondaryGceZone || before.SecondaryGceZone != after.GceZone {
			t.Fatalf("zones did not swap: %s/%s -> %s/%s", before.GceZone, before.SecondaryGceZone, after.GceZone, after.SecondaryGceZone)
		}
		main.Close()
		main = pg(t, "main")
		expect(t, main, "SELECT count(*) FROM orders", "2")
	})
	t.Run("upgrade", func(t *testing.T) {
		doneFn(t, api)(api.Instances.Patch(project, "main", &sqladmin.DatabaseInstance{DatabaseVersion: "POSTGRES_17",
			Settings: &sqladmin.Settings{DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "work_mem", Value: "4096"}}}}).Do())
		main.Close()
		main = pg(t, "main")
		expect(t, main, "SELECT current_setting('server_version_num')::int / 10000", "17")
		expect(t, main, "SELECT count(*) FROM orders", "2")
		expect(t, main, "SHOW work_mem", "4MB")
	})
	t.Run("automated-backup", func(t *testing.T) {
		first := time.Unix(clock.Load(), 0).UTC().Truncate(time.Minute).Add(time.Minute)
		cfg := &sqladmin.BackupConfiguration{Enabled: true, StartTime: first.Format("15:04"), BackupRetentionSettings: &sqladmin.BackupRetentionSettings{RetainedBackups: 1, RetentionUnit: "COUNT"}}
		doneFn(t, api)(api.Instances.Patch(project, "main", &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{BackupConfiguration: cfg}}).Do())

		clock.Store(first.Unix() - 1)
		if err := svc.Tick(); err != nil {
			t.Fatal(err)
		}
		items, err := api.BackupRuns.List(project, "main").Do()
		if err != nil || len(items.Items) != 0 {
			t.Fatalf("before startTime: %+v, %v", items, err)
		}
		for day := 0; day < 2; day++ {
			clock.Store(first.AddDate(0, 0, day).Unix())
			if err := svc.Tick(); err != nil {
				t.Fatal(err)
			}
			ops, err := api.Operations.List(project).Instance("main").Do()
			if err != nil {
				t.Fatal(err)
			}
			if len(ops.Items) == 0 || ops.Items[0].OperationType != "BACKUP_VOLUME" {
				t.Fatalf("operations: %+v", ops.Items)
			}
			waitDone(t, api, ops.Items[0], nil)
			if err = svc.Tick(); err != nil {
				t.Fatal(err)
			}
		}
		items, err = api.BackupRuns.List(project, "main").Do()
		if err != nil || len(items.Items) != 1 || items.Items[0].Type != "AUTOMATED" || items.Items[0].Status != "SUCCESSFUL" {
			t.Fatalf("retained backups: %+v, %v", items, err)
		}
	})

}

func TestDockerMySQLReplica(t *testing.T) {
	dockerTest(t)
	svc, api := realEnv(t, t.TempDir())
	done := doneFn(t, api)
	create := func(name, master string) {
		instance := &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "MYSQL_8_0",
			RootPassword: "local-password", Settings: &sqladmin.Settings{Tier: "db-f1-micro"}}
		if master != "" {
			instance.MasterInstanceName = master
			instance.InstanceType = "READ_REPLICA_INSTANCE"
		}
		done(api.Instances.Insert(project, instance).Do())
	}
	dbFor := func(name string) *sql.DB {
		inst, err := svc.getInstance(project, name, "")
		if err != nil {
			t.Fatal(err)
		}
		return open(t, "mysql", fmt.Sprintf("app:app-password@tcp(127.0.0.1:%d)/orders", inst["gcpLocalPort"]))
	}
	exec := func(db *sql.DB, q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	create("main", "")
	done(api.Databases.Insert(project, "main", &sqladmin.Database{Name: "orders"}).Do())
	done(api.Users.Insert(project, "main", &sqladmin.User{Name: "app", Password: "app-password"}).Do())
	main := dbFor("main")
	exec(main, "CREATE TABLE orders (id int PRIMARY KEY)")
	exec(main, "INSERT INTO orders VALUES (1)")
	create("reader", "main")
	reader := dbFor("reader")
	exec(main, "INSERT INTO orders VALUES (2)")
	deadline := time.Now().Add(20 * time.Second)
	for {
		var n int
		if err := reader.QueryRow("SELECT count(*) FROM orders").Scan(&n); err != nil {
			t.Fatal(err)
		} else if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("replica did not receive the new row")
		}
	}
	if _, err := reader.Exec("INSERT INTO orders VALUES (3)"); err == nil {
		t.Fatal("replica accepted a write")
	}
	done(api.Instances.PromoteReplica(project, "reader").Do())
	exec(reader, "INSERT INTO orders VALUES (3)")
}

func TestDockerMySQLUpgrade(t *testing.T) {
	dockerTest(t)
	for _, tc := range []struct{ from, to, version string }{
		{"MYSQL_5_7", "MYSQL_8_0", "8.0."},
		{"MYSQL_8_0", "MYSQL_8_4", "8.4."},
	} {
		t.Run(tc.from+"-to-"+tc.to, func(t *testing.T) {
			testDockerMySQLUpgrade(t, tc.from, tc.to, tc.version)
		})
	}
}

func testDockerMySQLUpgrade(t *testing.T, from, to, prefix string) {
	t.Helper()
	svc, api := realEnv(t, t.TempDir())
	done := doneFn(t, api)
	done(api.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: "upgrade", DatabaseVersion: from,
		Settings: &sqladmin.Settings{Tier: "db-f1-micro"}}).Do())
	done(api.Databases.Insert(project, "upgrade", &sqladmin.Database{Name: "orders"}).Do())
	done(api.Users.Insert(project, "upgrade", &sqladmin.User{Name: "app", Password: "app-password"}).Do())
	app := func() *sql.DB {
		t.Helper()
		inst, err := svc.getInstance(project, "upgrade", "")
		if err != nil {
			t.Fatal(err)
		}
		return open(t, "mysql", fmt.Sprintf("app:app-password@tcp(127.0.0.1:%d)/orders", inst["gcpLocalPort"]))
	}
	db := app()
	if _, err := db.Exec("CREATE TABLE orders (id int PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO orders VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	done(api.Instances.Patch(project, "upgrade", &sqladmin.DatabaseInstance{DatabaseVersion: to}).Do())
	db = app()
	var id int
	if err := db.QueryRow("SELECT id FROM orders").Scan(&id); err != nil || id != 1 {
		t.Fatalf("after upgrade: %d, %v", id, err)
	}
	var version string
	if err := db.QueryRow("SELECT VERSION()").Scan(&version); err != nil || !strings.HasPrefix(version, prefix) {
		t.Fatalf("version: %q, %v", version, err)
	}
}
