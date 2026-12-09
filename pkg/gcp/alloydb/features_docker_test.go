package alloydb

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	admin "cloud.google.com/go/alloydb/apiv1"
	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/alloydbconn"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"github.com/jackc/pgx/v5"
	"golang.org/x/oauth2"
	"google.golang.org/api/option"
	"google.golang.org/genproto/googleapis/type/timeofday"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/storage"
)

func TestDockerAlloyDBFeatures(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dir := t.TempDir()
	store, err := storage.Open(dir, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	req := httptest.NewRequest("POST", "/storage/v1/b?project=my-project", strings.NewReader(`{"name":"alloydb-test-dumps"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	store.Handler().ServeHTTP(rec, req)
	if rec.Code >= 300 {
		t.Fatalf("create bucket: %d %s", rec.Code, rec.Body)
	}
	var stepped atomic.Int64
	now := func() time.Time {
		if v := stepped.Load(); v != 0 {
			return time.Unix(0, v)
		}
		return time.Now()
	}
	s, err := Open(dir, Options{Runtime: &containers.Docker{}, Storage: store, StartTimeout: 45 * time.Second, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	connectorAddr, err := s.ListenConnectors("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	handler, err := s.Handler()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	client, err := admin.NewAlloyDBAdminRESTClient(ctx, option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	waitFor := func(t *testing.T) func(*longrunningpb.Operation, error) {
		return func(op *longrunningpb.Operation, err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			op, err = s.WaitOperation(ctx, &longrunningpb.WaitOperationRequest{Name: op.GetName()})
			if err != nil || !op.GetDone() || op.GetError() != nil {
				t.Fatalf("operation: %v, %v, %v", op, err, status.FromProto(op.GetError()))
			}
		}
	}
	wait := waitFor(t)
	instance := func(name string) *alloydbpb.Instance {
		t.Helper()
		i, err := client.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		return i
	}
	connect := func(name, user, password string) *sql.DB {
		t.Helper()
		dsn := url.URL{Scheme: "postgres", Host: instance(name).GetIpAddress(), Path: "/postgres", User: url.UserPassword(user, password), RawQuery: "sslmode=disable"}
		db, err := sql.Open("pgx", dsn.String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	createCluster := func(id string) {
		t.Helper()
		wait(s.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: &alloydbpb.Cluster{
			DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_15,
			InitialUser:     &alloydbpb.UserPassword{User: "postgres", Password: "local-pw"},
		}}))
		wait(s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: loc + "/clusters/" + id, InstanceId: "primary",
			Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, DatabaseFlags: map[string]string{"work_mem": "8MB"}}}))
	}
	createCluster("orders")
	db := connect(primaryPath, "postgres", "local-pw")
	if _, err := db.ExecContext(ctx, "CREATE TABLE orders (id integer PRIMARY KEY); INSERT INTO orders VALUES (1)"); err != nil {
		t.Fatal(err)
	}

	connector := func(t *testing.T, user, password string, automatic bool) *pgx.Conn {
		t.Helper()

		token := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "gcp-local:user:tester@example.com", Expiry: time.Now().Add(time.Hour)})
		dialer, err := alloydbconn.NewDialer(ctx,
			alloydbconn.WithAdminAPIEndpoint(server.URL), alloydbconn.WithTokenSource(token),
			alloydbconn.WithIAMAuthNTokenSource(token), alloydbconn.WithHTTPClient(server.Client()),
			alloydbconn.WithOptOutOfBuiltInTelemetry(), alloydbconn.WithLazyRefresh(),
			alloydbconn.WithDialFunc(func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, connectorAddr.String())
			}))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { dialer.Close() })
		cfg, err := pgx.ParseConfig("host=localhost dbname=postgres sslmode=disable")
		if err != nil {
			t.Fatal(err)
		}
		cfg.User, cfg.Password = user, password
		cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.Dial(ctx, primaryPath, alloydbconn.WithDialIAMAuthN(automatic))
		}
		conn, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close(context.Background()) })
		return conn
	}
	t.Run("GoConnector", func(t *testing.T) {
		conn := connector(t, "postgres", "local-pw", false)
		var workMem string
		if err := conn.QueryRow(ctx, "SHOW work_mem").Scan(&workMem); err != nil || workMem != "8MB" {
			t.Fatalf("work_mem = %q: %v", workMem, err)
		}
	})

	t.Run("IAMToken", func(t *testing.T) {
		u, err := client.CreateUser(ctx, &alloydbpb.CreateUserRequest{
			Parent: clusterPath, UserId: "tester@example.com",
			User: &alloydbpb.User{UserType: alloydbpb.User_ALLOYDB_IAM_USER, DatabaseRoles: []string{superRole}},
		})
		if err != nil || u.GetUserType() != alloydbpb.User_ALLOYDB_IAM_USER {
			t.Fatalf("create IAM user: %v %v", u, err)
		}
		var user string
		login := connect(primaryPath, "tester@example.com", "gcp-local:user:tester@example.com")
		if err := login.QueryRowContext(ctx, "SELECT current_user").Scan(&user); err != nil || user != "tester@example.com" {
			t.Fatalf("IAM login: %q %v", user, err)
		}
		auto := connector(t, "tester@example.com", "", true)
		if err := auto.QueryRow(ctx, "SELECT current_user").Scan(&user); err != nil || user != "tester@example.com" {
			t.Fatalf("automatic IAM authentication: %q %v", user, err)
		}
		operator := iamcheck.WithPrincipal(ctx, iamcheck.Principal{Member: "user:tester@example.com"})
		result, err := s.ExecuteSql(operator, &alloydbpb.ExecuteSqlRequest{
			Instance: primaryPath, Database: "postgres", User: "tester@example.com", SqlStatement: "SELECT current_user",
		})
		if err != nil || result.GetSqlResults()[0].GetRows()[0].GetValues()[0].GetValue() != "tester@example.com" {
			t.Fatalf("executeSql IAM authentication: %v %v", result, err)
		}

		wrong := connect(primaryPath, "tester@example.com", "gcp-local:user:another@example.com")
		if err := wrong.PingContext(ctx); err == nil {
			t.Fatal("a different principal logged in as the IAM user")
		}
	})

	t.Run("ReloadFlags", func(t *testing.T) {
		wait := waitFor(t)
		wait(s.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"database_flags"}},
			Instance:   &alloydbpb.Instance{Name: primaryPath, DatabaseFlags: map[string]string{"work_mem": "16MB"}},
		}))
		waitForSQL(t, ctx, func(timeout context.Context) bool {
			var mem string
			return db.QueryRowContext(timeout, "SHOW work_mem").Scan(&mem) == nil && mem == "16MB"
		})
	})

	t.Run("ReadPool", func(t *testing.T) {
		wait := waitFor(t)
		name := clusterPath + "/instances/readers"
		wait(s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: clusterPath, InstanceId: "readers",
			Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_READ_POOL, ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 2}}}))
		defer func() { wait(s.DeleteInstance(ctx, &alloydbpb.DeleteInstanceRequest{Name: name})) }()
		if _, err := db.ExecContext(ctx, "INSERT INTO orders VALUES (2)"); err != nil {
			t.Fatal(err)
		}
		pool := connect(name, "postgres", "local-pw")
		pool.SetMaxIdleConns(0)
		expectRows(t, ctx, pool, 2, true)
		expectRows(t, ctx, pool, 2, true)
	})

	t.Run("PointInTimeRestore", func(t *testing.T) {
		wait := waitFor(t)
		if _, err := db.ExecContext(ctx, "INSERT INTO orders VALUES (2) ON CONFLICT DO NOTHING"); err != nil {
			t.Fatal(err)
		}
		var target time.Time
		if err := db.QueryRowContext(ctx, "SELECT clock_timestamp()").Scan(&target); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "DELETE FROM orders"); err != nil {
			t.Fatal(err)
		}
		wait(s.RestoreCluster(ctx, &alloydbpb.RestoreClusterRequest{Parent: loc, ClusterId: "before-delete",
			Source: &alloydbpb.RestoreClusterRequest_ContinuousBackupSource{ContinuousBackupSource: &alloydbpb.ContinuousBackupSource{
				Cluster: clusterPath, PointInTime: timestamppb.New(target),
			}}}))
		copyCluster := loc + "/clusters/before-delete"
		wait(s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: copyCluster, InstanceId: "primary",
			Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY}}))
		expectRows(t, ctx, connect(copyCluster+"/instances/primary", "postgres", "local-pw"), 2, false)
		wait(s.DeleteCluster(ctx, &alloydbpb.DeleteClusterRequest{Name: copyCluster, Force: true}))
	})
	if _, err := db.ExecContext(ctx, "INSERT INTO orders VALUES (10) ON CONFLICT DO NOTHING"); err != nil {
		t.Fatal(err)
	}

	t.Run("ExportImportAndExecuteSQL", func(t *testing.T) {
		wait := waitFor(t)
		uri := "gs://alloydb-test-dumps/orders.sql.gz"
		wait(s.ExportCluster(ctx, &alloydbpb.ExportClusterRequest{Name: clusterPath, Database: "postgres",
			Destination: &alloydbpb.ExportClusterRequest_GcsDestination{GcsDestination: &alloydbpb.GcsDestination{Uri: uri}}}))
		if _, err := db.ExecContext(ctx, "DROP TABLE orders"); err != nil {
			t.Fatal(err)
		}
		wait(s.ImportCluster(ctx, &alloydbpb.ImportClusterRequest{Name: clusterPath, Database: "postgres", GcsUri: uri}))
		result, err := client.ExecuteSql(ctx, &alloydbpb.ExecuteSqlRequest{Instance: primaryPath, Database: "postgres",
			User: "postgres", UserCredential: &alloydbpb.ExecuteSqlRequest_Password{Password: "local-pw"}, SqlStatement: "SELECT id, NULL::text FROM orders WHERE id=10"})
		if err != nil {
			t.Fatal(err)
		}
		values := result.GetSqlResults()[0].GetRows()[0].GetValues()
		if values[0].GetValue() != "10" || !values[1].GetNullValue() {
			t.Fatalf("executeSql values: %v", values)
		}
		uri = "gs://alloydb-test-dumps/orders.csv"
		wait(s.ExportCluster(ctx, &alloydbpb.ExportClusterRequest{Name: clusterPath, Database: "postgres",
			Destination: &alloydbpb.ExportClusterRequest_GcsDestination{GcsDestination: &alloydbpb.GcsDestination{Uri: uri}},
			ExportOptions: &alloydbpb.ExportClusterRequest_CsvExportOptions_{CsvExportOptions: &alloydbpb.ExportClusterRequest_CsvExportOptions{
				SelectQuery: "SELECT id FROM orders", FieldDelimiter: "7C",
			}},
		}))
		if _, err := db.ExecContext(ctx, "TRUNCATE orders"); err != nil {
			t.Fatal(err)
		}
		wait(s.ImportCluster(ctx, &alloydbpb.ImportClusterRequest{Name: clusterPath, Database: "postgres", GcsUri: uri,
			ImportOptions: &alloydbpb.ImportClusterRequest_CsvImportOptions_{CsvImportOptions: &alloydbpb.ImportClusterRequest_CsvImportOptions{
				Table: "orders", Columns: []string{"id"}, FieldDelimiter: "7C",
			}},
		}))
		expectRows(t, ctx, db, 1, false)

	})

	t.Run("Switchover", func(t *testing.T) {
		wait := waitFor(t)
		otherLoc := "projects/my-project/locations/us-east1"
		otherCluster := otherLoc + "/clusters/standby"
		wait(s.CreateSecondaryCluster(ctx, &alloydbpb.CreateSecondaryClusterRequest{Parent: otherLoc, ClusterId: "standby",
			Cluster: &alloydbpb.Cluster{SecondaryConfig: &alloydbpb.Cluster_SecondaryConfig{PrimaryClusterName: clusterPath}}}))
		wait(s.CreateSecondaryInstance(ctx, &alloydbpb.CreateSecondaryInstanceRequest{Parent: otherCluster, InstanceId: "secondary"}))
		standbyName := otherCluster + "/instances/secondary"
		expectRows(t, ctx, connect(standbyName, "postgres", "local-pw"), 1, true)
		wait(s.SwitchoverCluster(ctx, &alloydbpb.SwitchoverClusterRequest{Name: otherCluster}))
		newPrimary := connect(standbyName, "postgres", "local-pw")
		expectRows(t, ctx, newPrimary, 1, false)
		if _, err := newPrimary.ExecContext(ctx, "INSERT INTO orders VALUES (11)"); err != nil {
			t.Fatal(err)
		}
		expectRows(t, ctx, connect(primaryPath, "postgres", "local-pw"), 2, true)
		wait(s.PromoteCluster(ctx, &alloydbpb.PromoteClusterRequest{Name: clusterPath}))
		expectRows(t, ctx, connect(primaryPath, "postgres", "local-pw"), 2, false)
	})

	t.Run("Upgrade", func(t *testing.T) {
		wait := waitFor(t)
		wait(s.UpgradeCluster(ctx, &alloydbpb.UpgradeClusterRequest{Name: clusterPath, Version: alloydbpb.DatabaseVersion_POSTGRES_16}))
		upgraded := connect(primaryPath, "postgres", "local-pw")
		expectRows(t, ctx, upgraded, 2, false)
		var version string
		if err := upgraded.QueryRowContext(ctx, "SHOW server_version").Scan(&version); err != nil || !strings.HasPrefix(version, "16.") {
			t.Fatalf("upgraded version: %q %v", version, err)
		}
	})
	t.Run("ScheduledBackup", func(t *testing.T) {
		wait := waitFor(t)
		start := now().UTC().Truncate(time.Hour).Add(time.Hour)
		wait(s.UpdateCluster(ctx, &alloydbpb.UpdateClusterRequest{
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"automated_backup_policy"}},
			Cluster: &alloydbpb.Cluster{Name: clusterPath, AutomatedBackupPolicy: &alloydbpb.AutomatedBackupPolicy{
				Schedule: &alloydbpb.AutomatedBackupPolicy_WeeklySchedule_{WeeklySchedule: &alloydbpb.AutomatedBackupPolicy_WeeklySchedule{
					StartTimes: []*timeofday.TimeOfDay{{Hours: int32(start.Hour())}},
				}},
				Retention: &alloydbpb.AutomatedBackupPolicy_QuantityBasedRetention_{QuantityBasedRetention: &alloydbpb.AutomatedBackupPolicy_QuantityBasedRetention{Count: 1}},
			}},
		}))
		for day := range 2 {
			at := start.AddDate(0, 0, day)
			stepped.Store(at.UnixNano())
			if err := s.Tick(); err != nil {
				t.Fatal(err)
			}
			waitForSQL(t, ctx, func(timeout context.Context) bool {
				backups, err := s.ListBackups(timeout, &alloydbpb.ListBackupsRequest{Parent: loc})
				if err != nil {
					return false
				}
				for _, backup := range backups.GetBackups() {
					if backup.Type == alloydbpb.Backup_AUTOMATED && backup.CreateTime.AsTime().Equal(at) && backup.Annotations[dataNote] == "copied" {
						return true
					}
				}
				return false
			})
		}
		if err := s.Tick(); err != nil {
			t.Fatal(err)
		}
		backups, err := s.ListBackups(ctx, &alloydbpb.ListBackupsRequest{Parent: loc})
		if err != nil || len(backups.GetBackups()) != 1 || !backups.GetBackups()[0].CreateTime.AsTime().Equal(start.AddDate(0, 0, 1)) {
			t.Fatalf("retained backups: %v %v", backups, err)
		}
	})

}

func expectRows(t *testing.T, ctx context.Context, db *sql.DB, count int, recovering bool) {
	t.Helper()
	timeout, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		var got int
		var standby bool
		err := db.QueryRowContext(timeout, "SELECT (SELECT count(*) FROM orders), pg_is_in_recovery()").Scan(&got, &standby)
		if err == nil && got == count && standby == recovering {
			return
		}
		select {
		case <-timeout.Done():
			t.Fatalf("rows = %d (want %d), recovery = %v (want %v): %v", got, count, standby, recovering, errors.Join(timeout.Err(), err))
		case <-tick.C:
		}
	}
}

func waitForSQL(t *testing.T, ctx context.Context, ready func(context.Context) bool) {
	t.Helper()
	timeout, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for !ready(timeout) {
		select {
		case <-timeout.Done():
			t.Fatal(timeout.Err())
		case <-tick.C:
		}
	}
}

func TestDockerPostgres18(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	dir := t.TempDir()
	opts := Options{Runtime: &containers.Docker{}}
	s, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	if _, err := s.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "orders", Cluster: &alloydbpb.Cluster{
		DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_18,
		InitialUser:     &alloydbpb.UserPassword{User: "postgres", Password: "local-pw"},
	}}); err != nil {
		t.Fatal(err)
	}
	op, err := s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: clusterPath, InstanceId: "primary",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY}})
	if err != nil {
		t.Fatal(err)
	}
	op, err = s.WaitOperation(ctx, &longrunningpb.WaitOperationRequest{Name: op.GetName()})
	if err != nil || !op.GetDone() || op.GetError() != nil {
		t.Fatalf("startup: %v %v", op, err)
	}
	run := func(statement string) *alloydbpb.ExecuteSqlResponse {
		t.Helper()
		res, err := s.ExecuteSql(ctx, &alloydbpb.ExecuteSqlRequest{Instance: primaryPath, Database: "postgres", User: "postgres",
			UserCredential: &alloydbpb.ExecuteSqlRequest_Password{Password: "local-pw"}, SqlStatement: statement})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	run("CREATE TABLE persisted (id int); INSERT INTO persisted VALUES (18)")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	s = reopened
	n, _ := parseCluster(clusterPath)
	if _, err := s.server(ctx, n); err != nil {
		t.Fatal(err)
	}
	result := run("SELECT id, current_setting('server_version') FROM persisted")
	values := result.GetSqlResults()[0].GetRows()[0].GetValues()
	if values[0].GetValue() != "18" || !strings.HasPrefix(values[1].GetValue(), "18.") {
		t.Fatalf("PostgreSQL 18 data after restart: %v", values)
	}
}
