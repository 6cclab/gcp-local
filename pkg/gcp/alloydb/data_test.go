package alloydb

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	alloydb "cloud.google.com/go/alloydb/apiv1"
	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/containers"
)

func TestUsers(t *testing.T) {
	e := newEnv(t)
	e.cluster("orders", nil)
	user := func(id string, u *alloydbpb.User) (*alloydbpb.User, error) {
		return e.client.CreateUser(e.ctx, &alloydbpb.CreateUserRequest{Parent: clusterPath, UserId: id, User: u})
	}
	_, err := user("early", &alloydbpb.User{Password: "x"})
	wantCode(t, err, codes.FailedPrecondition, "no running primary instance")

	e.primary("orders")
	got, err := user("app", &alloydbpb.User{Password: "pw", UserType: alloydbpb.User_ALLOYDB_BUILT_IN, DatabaseRoles: []string{"alloydbsuperuser"}})
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != clusterPath+"/users/app" || got.UserType != alloydbpb.User_ALLOYDB_BUILT_IN || fmt.Sprint(got.DatabaseRoles) != "[alloydbsuperuser]" || got.Password != "" {
		t.Errorf("user: %v", got)
	}
	read, err := e.client.GetUser(e.ctx, &alloydbpb.GetUserRequest{Name: clusterPath + "/users/app"})
	if err != nil || fmt.Sprint(read.DatabaseRoles) != "[alloydbsuperuser]" {
		t.Errorf("get: %v %v", read, err)
	}
	var names []string
	for it := e.client.ListUsers(e.ctx, &alloydbpb.ListUsersRequest{Parent: clusterPath}); ; {
		u, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, u.Name[strings.LastIndex(u.Name, "/")+1:])
	}
	if fmt.Sprint(names) != "[app postgres]" {
		t.Errorf("users: %v (the initial user is listed)", names)
	}

	_, err = user("app", &alloydbpb.User{Password: "pw"})
	wantCode(t, err, codes.AlreadyExists, "User app already exists")
	_, err = user("ghost", &alloydbpb.User{Password: "pw", DatabaseRoles: []string{"nope"}})
	wantCode(t, err, codes.InvalidArgument, "Role nope doesn't exist")
	_, err = e.client.GetUser(e.ctx, &alloydbpb.GetUserRequest{Name: clusterPath + "/users/ghost"})
	wantCode(t, err, codes.NotFound, "User ghost doesn't exist") // a user whose roles failed isn't left behind
	_, err = user("iam", &alloydbpb.User{UserType: alloydbpb.User_ALLOYDB_IAM_USER})
	wantCode(t, err, codes.InvalidArgument, "Invalid user ID")
	for _, id := range []string{"gcp_local_admin", "pg_monitor", "9lives"} {
		_, err = user(id, &alloydbpb.User{Password: "pw"})
		wantCode(t, err, codes.InvalidArgument, "Invalid user ID")
	}

	// Update: roles are replaced unless the extras are kept, and the
	// password changes only when it's in the mask.
	if _, err := user("reader", &alloydbpb.User{Password: "pw"}); err != nil {
		t.Fatal(err)
	}
	upd := func(paths []string, u *alloydbpb.User) (*alloydbpb.User, error) {
		u.Name = clusterPath + "/users/app"
		return e.client.UpdateUser(e.ctx, &alloydbpb.UpdateUserRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: paths}, User: u})
	}
	got, err = upd([]string{"database_roles"}, &alloydbpb.User{DatabaseRoles: []string{"reader"}, KeepExtraRoles: true})
	if err != nil || fmt.Sprint(got.DatabaseRoles) != "[alloydbsuperuser reader]" {
		t.Errorf("keep extra roles: %v %v", got, err)
	}
	got, err = upd([]string{"database_roles"}, &alloydbpb.User{DatabaseRoles: []string{"reader"}})
	if err != nil || fmt.Sprint(got.DatabaseRoles) != "[reader]" {
		t.Errorf("replace roles: %v %v", got, err)
	}
	if _, err = upd([]string{"password"}, &alloydbpb.User{Password: "new"}); err != nil {
		t.Errorf("password: %v", err)
	}
	e.svc.mu.Lock()
	held := e.svc.runs[clusterPath].pg.(*fakeConn)
	e.svc.mu.Unlock()
	if held.password != "new" {
		t.Errorf("the server was told the password %q", held.password)
	}
	_, err = upd([]string{"user_type"}, &alloydbpb.User{})
	wantCode(t, err, codes.InvalidArgument, "user_type can't be updated")
	_, err = e.client.UpdateUser(e.ctx, &alloydbpb.UpdateUserRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"password"}}, User: &alloydbpb.User{Name: clusterPath + "/users/none", Password: "x"}})
	wantCode(t, err, codes.NotFound, "User none doesn't exist")

	if err := e.client.DeleteUser(e.ctx, &alloydbpb.DeleteUserRequest{Name: clusterPath + "/users/app"}); err != nil {
		t.Fatal(err)
	}
	wantCode(t, e.client.DeleteUser(e.ctx, &alloydbpb.DeleteUserRequest{Name: clusterPath + "/users/app"}), codes.NotFound, "User app doesn't exist")
}

func TestBackupAndRestoreCopyTheData(t *testing.T) {
	e := newEnv(t)
	e.cluster("orders", &alloydbpb.Cluster{DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_15, InitialUser: &alloydbpb.UserPassword{User: "app", Password: "pw"}})

	// A backup needs a server to copy.
	_, err := e.client.CreateBackup(e.ctx, &alloydbpb.CreateBackupRequest{Parent: loc, BackupId: "early", Backup: &alloydbpb.Backup{ClusterName: clusterPath}})
	wantCode(t, err, codes.FailedPrecondition, "no running primary instance")
	e.primary("orders")

	// The dump is taken by a container of the cluster's image against its
	// server; the fake writes what pg_dumpall would.
	const dumpText = "CREATE TABLE orders ();\n"
	var dumped containers.Container
	e.rt.Mu.Lock()
	e.rt.RunFunc = func(_ context.Context, c containers.Container, _ io.Writer) (int, error) {
		dumped = c
		for host, in := range c.Mounts {
			if in == "/backup" {
				os.WriteFile(filepath.Join(host, "dump.sql"), []byte(dumpText), 0o644)
			}
		}
		return 0, nil
	}
	e.rt.Mu.Unlock()
	ctx, cancel := e.backstop()
	defer cancel()
	op, err := e.client.CreateBackup(ctx, &alloydbpb.CreateBackupRequest{Parent: loc, BackupId: "nightly", Backup: &alloydbpb.Backup{
		ClusterName: clusterPath, Labels: map[string]string{"kind": "nightly"}, Description: "before the migration",
	}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := op.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if b.Name != loc+"/backups/nightly" || b.State != alloydbpb.Backup_READY || b.Type != alloydbpb.Backup_ON_DEMAND || b.ClusterName != clusterPath {
		t.Errorf("backup: %v", b)
	}
	if b.ClusterUid == "" || b.DatabaseVersion != alloydbpb.DatabaseVersion_POSTGRES_15 || b.SizeBytes != int64(len(dumpText)) || b.Labels["kind"] != "nightly" || b.Description != "before the migration" {
		t.Errorf("backup details: %v", b)
	}
	if b.Annotations[dataNote] != "copied" || b.CreateCompletionTime == nil {
		t.Errorf("backup annotations: %v", b.Annotations)
	}
	_, port, _ := net.SplitHostPort(e.dials[0])
	if dumped.Image != "postgres:15" || dumped.Env["PGHOST"] != containers.HostName || dumped.Env["PGUSER"] != "gcp_local_admin" || dumped.Env["PGPASSWORD"] == "" {
		t.Errorf("dump container: %+v", dumped)
	}
	if dumped.Env["PGPORT"] != port || !strings.Contains(dumped.Command[2], "pg_dumpall") {
		t.Errorf("dump container reaches port %s, want %s: %v", dumped.Env["PGPORT"], port, dumped.Command)
	}

	got, err := e.client.GetBackup(e.ctx, &alloydbpb.GetBackupRequest{Name: b.Name})
	if err != nil || got.Etag != b.Etag {
		t.Errorf("get: %v %v", got, err)
	}
	listed, err := e.client.ListBackups(e.ctx, &alloydbpb.ListBackupsRequest{Parent: loc}).Next()
	if err != nil || listed.Name != b.Name {
		t.Errorf("list: %v %v", listed, err)
	}
	_, err = e.client.CreateBackup(e.ctx, &alloydbpb.CreateBackupRequest{Parent: loc, BackupId: "nightly", Backup: &alloydbpb.Backup{ClusterName: clusterPath}})
	wantCode(t, err, codes.AlreadyExists, "already exists")

	// Restoring makes a new cluster that loads the dump when its server is
	// first created.
	from := func(id string, c *alloydbpb.Cluster, name string) (*longrunningpb.Operation, error) {
		return e.svc.RestoreCluster(ctx, &alloydbpb.RestoreClusterRequest{
			Parent: loc, ClusterId: id, Cluster: c,
			Source: &alloydbpb.RestoreClusterRequest_BackupSource{BackupSource: &alloydbpb.BackupSource{BackupName: name}},
		})
	}
	rop, err := e.client.RestoreCluster(ctx, &alloydbpb.RestoreClusterRequest{
		Parent: loc, ClusterId: "copy",
		Source: &alloydbpb.RestoreClusterRequest_BackupSource{BackupSource: &alloydbpb.BackupSource{BackupName: b.Name}},
	})
	if err != nil {
		t.Fatal(err)
	}
	restored, err := rop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Name != loc+"/clusters/copy" || restored.DatabaseVersion != alloydbpb.DatabaseVersion_POSTGRES_15 || restored.GetBackupSource().GetBackupName() != b.Name {
		t.Errorf("restored cluster: %v", restored)
	}
	e.instance("copy", "primary", &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY})
	started := e.started()
	files := e.files[started[len(started)-1].Name]
	if files["restore.dump"] != dumpText || !strings.Contains(files["10-restore.sh"], "restore.dump") {
		t.Errorf("a restored server isn't given the dump: %v", files)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "projects", "my-project", "alloydb", "europe-west1", "copy", "restore.dump")); !os.IsNotExist(err) {
		t.Errorf("the dump is kept after it was loaded: %v", err)
	}
	if _, ok := e.files[started[0].Name]["restore.dump"]; ok {
		t.Error("the source cluster was given its own dump")
	}

	// Another version, a missing backup, a taken name, and a point in time
	// are refused.
	_, err = from("old", &alloydbpb.Cluster{DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_14}, b.Name)
	wantCode(t, err, codes.InvalidArgument, "same database_version")
	_, err = from("x", nil, loc+"/backups/none")
	wantCode(t, err, codes.NotFound, "Backup none doesn't exist")
	_, err = from("copy", nil, b.Name)
	wantCode(t, err, codes.AlreadyExists, "Cluster copy already exists")
	_, err = e.client.RestoreCluster(ctx, &alloydbpb.RestoreClusterRequest{
		Parent: loc, ClusterId: "pitr", Source: &alloydbpb.RestoreClusterRequest_ContinuousBackupSource{ContinuousBackupSource: &alloydbpb.ContinuousBackupSource{Cluster: clusterPath}},
	})
	wantCode(t, err, codes.InvalidArgument, "point in time")

	// Update and delete.
	uop, err := e.client.UpdateBackup(ctx, &alloydbpb.UpdateBackupRequest{
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}},
		Backup:     &alloydbpb.Backup{Name: b.Name, Labels: map[string]string{"kind": "kept"}, Description: "ignored"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if u, err := uop.Wait(ctx); err != nil || u.Labels["kind"] != "kept" || u.Description != "before the migration" {
		t.Errorf("update: %v %v", u, err)
	}
	dir := filepath.Join(e.dir, "projects", "my-project", "alloydb-backups", "europe-west1", "nightly")
	if _, err := os.Stat(filepath.Join(dir, "dump.sql")); err != nil {
		t.Errorf("the dump isn't kept in the state directory: %v", err)
	}
	dop, err := e.client.DeleteBackup(ctx, &alloydbpb.DeleteBackupRequest{Name: b.Name})
	if err != nil || dop.Wait(ctx) != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the dump outlived its backup: %v", err)
	}
	_, err = e.client.GetBackup(ctx, &alloydbpb.GetBackupRequest{Name: b.Name})
	wantCode(t, err, codes.NotFound, "Backup nightly doesn't exist")
}

func TestBackupWhoseDumpFailedSaysSo(t *testing.T) {
	e := newEnv(t)
	e.cluster("orders", nil)
	e.primary("orders")
	e.rt.Mu.Lock()
	e.rt.RunFunc = func(_ context.Context, _ containers.Container, log io.Writer) (int, error) {
		io.WriteString(log, "connection refused\n")
		return 1, nil
	}
	e.rt.Mu.Unlock()
	ctx, cancel := e.backstop()
	defer cancel()
	op, err := e.client.CreateBackup(ctx, &alloydbpb.CreateBackupRequest{Parent: loc, BackupId: "b", Backup: &alloydbpb.Backup{ClusterName: clusterPath}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := op.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if b.State != alloydbpb.Backup_READY || !strings.HasPrefix(b.Annotations[dataNote], "not copied: pg_dumpall exited with 1: connection refused") {
		t.Errorf("backup: %v", b)
	}
	// Restoring it gives an empty cluster, with no dump to load.
	rop, err := e.client.RestoreCluster(ctx, &alloydbpb.RestoreClusterRequest{
		Parent: loc, ClusterId: "empty", Source: &alloydbpb.RestoreClusterRequest_BackupSource{BackupSource: &alloydbpb.BackupSource{BackupName: b.Name}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	e.instance("empty", "primary", &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY})
	started := e.started()
	if _, ok := e.files[started[len(started)-1].Name]["restore.dump"]; ok {
		t.Error("a dump that doesn't exist was loaded")
	}
}

func TestBackupOfAServerThatFailedToStartSaysSo(t *testing.T) {
	e := newEnv(t)
	e.cluster("orders", nil)
	e.primary("orders")
	e.rt.Mu.Lock()
	e.rt.Missing = map[string]bool{"postgres:16": true}
	e.rt.Mu.Unlock()
	e.reopen()
	ctx, cancel := e.backstop()
	defer cancel()
	if _, err := e.svc.server(ctx, clusterName{"my-project", "europe-west1", "orders"}); err == nil {
		t.Fatal("the server started without its image")
	}
	inst, err := e.client.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: primaryPath})
	if err != nil || inst.State != alloydbpb.Instance_FAILED {
		t.Errorf("instance whose server failed: %v %v", inst, err)
	}
	op, err := e.client.CreateBackup(ctx, &alloydbpb.CreateBackupRequest{Parent: loc, BackupId: "b", Backup: &alloydbpb.Backup{ClusterName: clusterPath}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := op.Wait(ctx)
	if err != nil || !strings.HasPrefix(b.Annotations[dataNote], "not copied: the image postgres:16 couldn't be pulled") {
		t.Errorf("backup: %v %v", b, err)
	}
}

func TestDataSurvivesARestart(t *testing.T) {
	e := newEnv(t)
	e.cluster("orders", nil)
	first := e.primary("orders")
	if _, err := e.client.CreateUser(e.ctx, &alloydbpb.CreateUserRequest{Parent: clusterPath, UserId: "app", User: &alloydbpb.User{Password: "pw"}}); err != nil {
		t.Fatal(err)
	}
	firstStart := e.started()[0]
	e.reopen()

	// The server starts again on its data, asking for the port it had. Until
	// it's up, the instance says it's in maintenance.
	ctx, cancel := e.backstop()
	defer cancel()
	if _, err := e.svc.server(ctx, clusterName{"my-project", "europe-west1", "orders"}); err != nil {
		t.Fatal(err)
	}
	inst, err := e.client.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: primaryPath})
	if err != nil || inst.State != alloydbpb.Instance_READY || inst.IpAddress != "127.0.0.1:"+lastPort(e.dials) {
		t.Errorf("instance after the restart: %v %v (the server is at %s)", inst, err, e.dials[len(e.dials)-1])
	}
	started := e.started()
	if len(started) != 2 {
		t.Fatalf("started %d containers", len(started))
	}
	_, port, _ := net.SplitHostPort(first.IpAddress)
	if started[1].HostPort != port || started[1].Name != firstStart.Name {
		t.Errorf("restart: host port %s, want %s; name %s", started[1].HostPort, port, started[1].Name)
	}
	if _, ok := e.files[started[1].Name]["00-gcp-local.sql"]; ok {
		t.Error("a server with data was set up again")
	}
	if _, err := e.client.GetUser(ctx, &alloydbpb.GetUserRequest{Name: clusterPath + "/users/app"}); err != nil {
		t.Errorf("the user is gone after a restart: %v", err)
	}
	// Closing the service stops the server.
	e.close()
	if len(e.rt.Running()) != 0 {
		t.Errorf("servers still run after close: %v", e.rt.Running())
	}
}

// lastPort is the port of the last server dialed.
func lastPort(dials []string) string {
	_, port, _ := net.SplitHostPort(dials[len(dials)-1])
	return port
}

func TestInstanceIsInMaintenanceUntilItsServerIsUp(t *testing.T) {
	e := newEnv(t)
	e.cluster("orders", nil)
	e.primary("orders")
	hold := make(chan struct{})
	e.rt.Mu.Lock()
	e.rt.Hold = map[string]chan struct{}{"postgres:16": hold}
	e.rt.Mu.Unlock()
	e.reopen()

	inst, err := e.client.GetInstance(e.ctx, &alloydbpb.GetInstanceRequest{Name: primaryPath})
	if err != nil || inst.State != alloydbpb.Instance_MAINTENANCE || inst.IpAddress != "" {
		t.Errorf("instance while its server starts: %v %v", inst, err)
	}
	_, err = e.client.GetConnectionInfo(e.ctx, &alloydbpb.GetConnectionInfoRequest{Parent: primaryPath})
	wantCode(t, err, codes.FailedPrecondition, "MAINTENANCE")
	close(hold)
	ctx, cancel := e.backstop()
	defer cancel()
	if _, err := e.svc.server(ctx, clusterName{"my-project", "europe-west1", "orders"}); err != nil {
		t.Fatal(err)
	}
	if inst, err = e.client.GetInstance(e.ctx, &alloydbpb.GetInstanceRequest{Name: primaryPath}); err != nil || inst.State != alloydbpb.Instance_READY {
		t.Errorf("instance once it's up: %v %v", inst, err)
	}
}

func TestAnOperationGCPLocalStoppedInTheMiddleOfFails(t *testing.T) {
	e := newEnv(t)
	e.cluster("orders", nil)
	hold := make(chan struct{})
	e.rt.Mu.Lock()
	e.rt.Hold = map[string]chan struct{}{"postgres:16": hold}
	e.rt.Mu.Unlock()
	op, err := e.client.CreateInstance(e.ctx, &alloydbpb.CreateInstanceRequest{Parent: clusterPath, InstanceId: "primary", Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY}})
	if err != nil {
		t.Fatal(err)
	}
	if op.Done() {
		t.Fatal("the operation finished before the server started")
	}
	got, err := e.client.GetInstance(e.ctx, &alloydbpb.GetInstanceRequest{Name: primaryPath})
	if err != nil || got.State != alloydbpb.Instance_CREATING || got.IpAddress != "" {
		t.Errorf("instance while it's created: %v %v", got, err)
	}
	e.reopen()

	res, err := e.svc.GetOperation(e.ctx, &longrunningpb.GetOperationRequest{Name: op.Name()})
	if err != nil || !res.Done || status.FromProto(res.GetError()).Code() != codes.Aborted {
		t.Errorf("operation: %v %v", res, err)
	}
	_, err = e.client.GetInstance(e.ctx, &alloydbpb.GetInstanceRequest{Name: primaryPath})
	wantCode(t, err, codes.NotFound, "primary doesn't exist")
	if len(e.started()) != 0 {
		t.Errorf("a server started for an instance that wasn't made: %v", e.started())
	}
}

func TestGRPC(t *testing.T) {
	e := newEnv(t)
	conn, err := grpc.NewClient(strings.TrimPrefix(e.srv.URL, "http://"), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client, err := alloydb.NewAlloyDBAdminClient(e.ctx, option.WithGRPCConn(conn))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := e.backstop()
	defer cancel()
	op, err := client.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "orders", Cluster: &alloydbpb.Cluster{InitialUser: &alloydbpb.UserPassword{User: "app", Password: "pw"}}})
	if err != nil {
		t.Fatal(err)
	}
	if c, err := op.Wait(ctx); err != nil || c.Name != clusterPath {
		t.Fatalf("create: %v %v", c, err)
	}
	iop, err := client.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: clusterPath, InstanceId: "primary", Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY}})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := iop.Wait(ctx)
	if err != nil || inst.State != alloydbpb.Instance_READY {
		t.Fatalf("instance: %v %v", inst, err)
	}
	info, err := client.GetConnectionInfo(ctx, &alloydbpb.GetConnectionInfoRequest{Parent: primaryPath})
	if err != nil || info.IpAddress != inst.IpAddress {
		t.Errorf("connection info: %v %v", info, err)
	}
	_, err = client.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: loc + "/clusters/none"})
	if status.Code(err) != codes.NotFound {
		t.Errorf("missing cluster: %v", err)
	}
	if _, err := client.CreateUser(ctx, &alloydbpb.CreateUserRequest{Parent: clusterPath, UserId: "reader", User: &alloydbpb.User{Password: "pw"}}); err != nil {
		t.Errorf("user: %v", err)
	}
}

// TestTerraformsRequests sends the calls Terraform's google provider makes, as
// REST, and checks the JSON it reads back.
func TestTerraformsRequests(t *testing.T) {
	e := newEnv(t)
	do := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}
	code, op := do("POST", "/v1/"+loc+"/clusters?clusterId=orders", `{"networkConfig":{"network":"projects/my-project/global/networks/default"},"initialUser":{"user":"app","password":"pw"},"databaseVersion":"POSTGRES_15"}`)
	if code != 200 || op["done"] != true {
		t.Fatalf("create cluster: %d %v", code, op)
	}
	if code, got := do("GET", "/v1/"+op["name"].(string), ""); code != 200 || got["done"] != true || got["response"].(map[string]any)["@type"] != "type.googleapis.com/google.cloud.alloydb.v1.Cluster" {
		t.Errorf("operation: %d %v", code, got)
	}
	code, c := do("GET", "/v1/"+clusterPath, "")
	if code != 200 || c["state"] != "READY" || c["databaseVersion"] != "POSTGRES_15" || c["initialUser"].(map[string]any)["password"] != nil {
		t.Errorf("cluster: %d %v", code, c)
	}
	code, op = do("POST", "/v1/"+clusterPath+"/instances?instanceId=primary", `{"instanceType":"PRIMARY","machineConfig":{"cpuCount":4}}`)
	if code != 200 {
		t.Fatalf("create instance: %d %v", code, op)
	}
	ctx, cancel := e.backstop()
	defer cancel()
	if finished, err := e.svc.WaitOperation(ctx, &longrunningpb.WaitOperationRequest{Name: op["name"].(string)}); err != nil || finished.GetError() != nil {
		t.Fatalf("create instance: %v %v", finished, err)
	}
	code, inst := do("GET", "/v1/"+primaryPath, "")
	if code != 200 || inst["state"] != "READY" || !strings.HasPrefix(inst["ipAddress"].(string), "127.0.0.1:") || inst["machineConfig"].(map[string]any)["cpuCount"] != float64(4) {
		t.Errorf("instance: %d %v", code, inst)
	}
	if code, info := do("GET", "/v1/"+primaryPath+"/connectionInfo", ""); code != 200 || info["ipAddress"] != inst["ipAddress"] || info["publicIpAddress"] != inst["ipAddress"] {
		t.Errorf("connection info: %d %v", code, info)
	}
	code, u := do("POST", "/v1/"+clusterPath+"/users?userId=app2", `{"password":"pw","databaseRoles":["alloydbsuperuser"],"userType":"ALLOYDB_BUILT_IN"}`)
	if code != 200 || u["name"] != clusterPath+"/users/app2" || u["userType"] != "ALLOYDB_BUILT_IN" || u["password"] != nil {
		t.Errorf("user: %d %v", code, u)
	}
	if code, u = do("PATCH", "/v1/"+clusterPath+"/users/app2?updateMask=password", `{"password":"changed"}`); code != 200 {
		t.Errorf("patch user: %d %v", code, u)
	}
	if code, got := do("DELETE", "/v1/"+clusterPath+"/users/app2", ""); code != 200 {
		t.Errorf("delete user: %d %v", code, got)
	}
	code, op = do("DELETE", "/v1/"+clusterPath+"?force=true", "")
	if code != 200 || op["done"] != true {
		t.Errorf("delete cluster: %d %v", code, op)
	}
	if code, _ := do("GET", "/v1/"+clusterPath, ""); code != 404 {
		t.Errorf("cluster after delete: %d", code)
	}
}
