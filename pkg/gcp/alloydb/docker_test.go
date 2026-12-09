package alloydb

// Against real PostgreSQL servers in Docker: runs only with
// STACKYARD_DOCKER_TESTS=1.

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	alloydb "cloud.google.com/go/alloydb/apiv1"
	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	_ "github.com/jackc/pgx/v5/stdlib"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/local"
)

func TestDockerPostgres(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	ctx := context.Background()
	dir := t.TempDir()
	rt := &containers.Docker{}
	t.Cleanup(func() {
		rt.StopAll(ctx, map[string]string{containers.LabelKind: KindAlloyDB, containers.LabelState: local.StateKey(dir)})
	})

	start := func() (*Service, *alloydb.AlloyDBAdminClient, func()) {
		svc, err := Open(dir, Options{Runtime: rt})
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
		c, err := alloydb.NewAlloyDBAdminRESTClient(ctx, option.WithEndpoint(srv.URL), option.WithoutAuthentication())
		if err != nil {
			t.Fatal(err)
		}
		return svc, c, func() { c.Close(); srv.Close(); svc.Close() }
	}
	_, client, stop := start()
	defer func() { stop() }()

	// connect opens a connection as a user, to the address an instance
	// reports.
	connect := func(address, user, password string) *sql.DB {
		t.Helper()
		u := url.URL{Scheme: "postgres", User: url.UserPassword(user, password), Host: address, Path: "/postgres", RawQuery: "sslmode=disable&connect_timeout=5"}
		db, err := sql.Open("pgx", u.String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	cop, err := client.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "orders", Cluster: &alloydbpb.Cluster{
		DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_15, InitialUser: &alloydbpb.UserPassword{User: "app", Password: "pa'ss\\word"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	iop, err := client.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: clusterPath, InstanceId: "primary", Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY}})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := iop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	info, err := client.GetConnectionInfo(ctx, &alloydbpb.GetConnectionInfoRequest{Parent: primaryPath})
	if err != nil || info.IpAddress != inst.IpAddress {
		t.Fatalf("connection info: %v %v", info, err)
	}

	// The initial user logs in with its password, on the version asked for.
	app := connect(info.IpAddress, "app", "pa'ss\\word")
	var version string
	if err := app.QueryRowContext(ctx, `SHOW server_version`).Scan(&version); err != nil || !strings.HasPrefix(version, "15.") {
		t.Fatalf("server version %q: %v", version, err)
	}
	if _, err := connect(info.IpAddress, "app", "wrong").ExecContext(ctx, `SELECT 1`); err == nil {
		t.Error("a wrong password logged in")
	}

	// A new user, with the role it asked for, is a real PostgreSQL login.
	user, err := client.CreateUser(ctx, &alloydbpb.CreateUserRequest{Parent: clusterPath, UserId: "reader", User: &alloydbpb.User{
		Password: "reader-pw", DatabaseRoles: []string{"alloydbsuperuser"}, UserType: alloydbpb.User_ALLOYDB_BUILT_IN,
	}})
	if err != nil || fmt.Sprint(user.DatabaseRoles) != "[alloydbsuperuser]" {
		t.Fatalf("user: %v %v", user, err)
	}
	reader := connect(info.IpAddress, "reader", "reader-pw")
	var one int
	if err := reader.QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil || one != 1 {
		t.Fatalf("a created user couldn't query: %v", err)
	}
	if _, err := client.UpdateUser(ctx, &alloydbpb.UpdateUserRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"password"}}, User: &alloydbpb.User{Name: clusterPath + "/users/reader", Password: "changed"}}); err != nil {
		t.Fatal(err)
	}
	if err := connect(info.IpAddress, "reader", "changed").QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
		t.Errorf("the new password doesn't log in: %v", err)
	}
	if _, err := client.GetUser(ctx, &alloydbpb.GetUserRequest{Name: clusterPath + "/users/ghost"}); err == nil {
		t.Error("a user that doesn't exist was found")
	}
	if _, err := client.CreateUser(ctx, &alloydbpb.CreateUserRequest{Parent: clusterPath, UserId: "reader", User: &alloydbpb.User{Password: "x"}}); err == nil || codeOf(err).String() != "AlreadyExists" {
		t.Errorf("a duplicate user: %v", err)
	}

	// Data written now is in the backup, and in the cluster restored from it.
	for _, q := range []string{`CREATE TABLE orders (id int PRIMARY KEY, item text)`, `INSERT INTO orders VALUES (1, 'widget'), (2, 'gadget')`} {
		if _, err := app.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	bop, err := client.CreateBackup(ctx, &alloydbpb.CreateBackupRequest{Parent: loc, BackupId: "nightly", Backup: &alloydbpb.Backup{ClusterName: clusterPath}})
	if err != nil {
		t.Fatal(err)
	}
	backup, err := bop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if backup.Annotations[dataNote] != "copied" || backup.SizeBytes == 0 {
		t.Fatalf("the backup holds no data: %v", backup)
	}
	rop, err := client.RestoreCluster(ctx, &alloydbpb.RestoreClusterRequest{
		Parent: loc, ClusterId: "copy",
		Source: &alloydbpb.RestoreClusterRequest_BackupSource{BackupSource: &alloydbpb.BackupSource{BackupName: backup.Name}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	copyOp, err := client.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: loc + "/clusters/copy", InstanceId: "primary", Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY}})
	if err != nil {
		t.Fatal(err)
	}
	copyInst, err := copyOp.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if copyInst.IpAddress == inst.IpAddress {
		t.Fatalf("both clusters answer at %s", inst.IpAddress)
	}
	count := func(db *sql.DB) (n int, err error) {
		err = db.QueryRowContext(ctx, `SELECT count(*) FROM orders`).Scan(&n)
		return n, err
	}
	// The restored cluster has the table and the users of the original, with
	// their passwords.
	if n, err := count(connect(copyInst.IpAddress, "app", "pa'ss\\word")); err != nil || n != 2 {
		t.Errorf("restored data: %d rows, %v", n, err)
	}
	if err := connect(copyInst.IpAddress, "reader", "changed").QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
		t.Errorf("restored user: %v", err)
	}
	// And the two are separate servers: a write to the copy stays there.
	if _, err := connect(copyInst.IpAddress, "app", "pa'ss\\word").ExecContext(ctx, `INSERT INTO orders VALUES (3, 'only in the copy')`); err != nil {
		t.Fatal(err)
	}
	if n, _ := count(app); n != 2 {
		t.Errorf("the original has %d rows after a write to the copy", n)
	}

	// Data lasts across gcp-local stopping and starting.
	stop()
	_, client, stop = start()
	// Reading a user waits for the server to come up.
	if _, err := client.GetUser(ctx, &alloydbpb.GetUserRequest{Name: clusterPath + "/users/app"}); err != nil {
		t.Fatal(err)
	}
	inst, _ = client.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: primaryPath})
	if n, err := count(connect(inst.IpAddress, "app", "pa'ss\\word")); err != nil || n != 2 {
		t.Errorf("data after a restart: %d rows, %v", n, err)
	}
	if err := connect(inst.IpAddress, "reader", "changed").QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
		t.Errorf("user after a restart: %v", err)
	}

	// Deleting the cluster removes its server.
	dop, err := client.DeleteCluster(ctx, &alloydbpb.DeleteClusterRequest{Name: clusterPath, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := dop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if err := connect(inst.IpAddress, "app", "pa'ss\\word").PingContext(ctx); err == nil {
		t.Error("the server still answers after its cluster was deleted")
	}
}
