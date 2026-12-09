package alloydb

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/containers"
)

func TestClusterRejects(t *testing.T) {
	e := newEnv(t)
	for _, tt := range []struct {
		name string
		req  *alloydbpb.CreateClusterRequest
		code codes.Code
		msg  string
	}{
		{"bad id", &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "Orders"}, codes.InvalidArgument, "Invalid cluster ID"},
		{"bad parent", &alloydbpb.CreateClusterRequest{Parent: "projects/my-project/locations/Europe_West", ClusterId: "a"}, codes.InvalidArgument, "Invalid parent"},
		{"every region", &alloydbpb.CreateClusterRequest{Parent: "projects/my-project/locations/-", ClusterId: "a"}, codes.InvalidArgument, "name a region"},
		{"unsupported postgres", &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "a", Cluster: &alloydbpb.Cluster{DatabaseVersion: alloydbpb.DatabaseVersion(99)}}, codes.InvalidArgument, "POSTGRES_13, POSTGRES_14, POSTGRES_15, POSTGRES_16, POSTGRES_17 and POSTGRES_18"},
		{"secondary", &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "a", Cluster: &alloydbpb.Cluster{ClusterType: alloydbpb.Cluster_SECONDARY}}, codes.InvalidArgument, "secondary clusters"},
		{"backup source", &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "a", Cluster: &alloydbpb.Cluster{Source: &alloydbpb.Cluster_BackupSource{BackupSource: &alloydbpb.BackupSource{BackupName: "x"}}}}, codes.InvalidArgument, "RestoreCluster"},
		{"initial user is the admin", &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "a", Cluster: &alloydbpb.Cluster{InitialUser: &alloydbpb.UserPassword{User: "gcp_local_admin"}}}, codes.InvalidArgument, "Invalid initial_user"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := e.client.CreateCluster(e.ctx, tt.req)
			wantCode(t, err, tt.code, tt.msg)
		})
	}
	_, err := e.client.GetCluster(e.ctx, &alloydbpb.GetClusterRequest{Name: loc + "/clusters/none"})
	wantCode(t, err, codes.NotFound, "none doesn't exist")
	// A validate-only create answers without making anything.
	ctx, cancel := e.backstop()
	defer cancel()
	op, err := e.client.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "dry", ValidateOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	_, err = e.client.GetCluster(e.ctx, &alloydbpb.GetClusterRequest{Name: loc + "/clusters/dry"})
	wantCode(t, err, codes.NotFound, "dry doesn't exist")
}

func TestDatabaseVersionPicksTheImage(t *testing.T) {
	e := newEnv(t)
	for _, tt := range []struct {
		id      string
		version alloydbpb.DatabaseVersion
		image   string
	}{
		{"v14", alloydbpb.DatabaseVersion_POSTGRES_14, "postgres:14"},
		{"v15", alloydbpb.DatabaseVersion_POSTGRES_15, "postgres:15"},
		{"v16", alloydbpb.DatabaseVersion_POSTGRES_16, "postgres:16"},
		{"vdefault", alloydbpb.DatabaseVersion_DATABASE_VERSION_UNSPECIFIED, "postgres:16"},
	} {
		e.cluster(tt.id, &alloydbpb.Cluster{DatabaseVersion: tt.version})
		e.primary(tt.id)
		started := e.started()
		if got := started[len(started)-1].Image; got != tt.image {
			t.Errorf("%v runs %s, want %s", tt.version, got, tt.image)
		}
	}
}

func TestPrimaryInstanceRunsAServer(t *testing.T) {
	e := newEnv(t)
	e.cluster("orders", &alloydbpb.Cluster{DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_15, InitialUser: &alloydbpb.UserPassword{User: "app", Password: "pa'ss"}})
	inst := e.instance("orders", "primary", &alloydbpb.Instance{
		InstanceType: alloydbpb.Instance_PRIMARY, DisplayName: "Primary", Labels: map[string]string{"tier": "gold"},
		DatabaseFlags: map[string]string{"max_connections": "200"},
	})

	started := e.started()
	if len(started) != 1 {
		t.Fatalf("started %d containers", len(started))
	}
	c := started[0]
	if c.Image != "postgres:15" || c.Port != "5432" || c.HostPort != "5432" {
		t.Errorf("container: %+v", c)
	}
	wantDir := filepath.Join(e.dir, "projects", "my-project", "alloydb", "europe-west1", "orders")
	if c.Mounts[filepath.Join(wantDir, "data")] != "/var/lib/postgresql/data" {
		t.Errorf("data isn't kept in the state directory: %v", c.Mounts)
	}
	if c.Labels[containers.LabelKind] != "alloydb" || c.Labels[containers.LabelState] == "" {
		t.Errorf("labels: %v", c.Labels)
	}
	if c.Env["POSTGRES_USER"] != "gcp_local_admin" || len(c.Env["POSTGRES_PASSWORD"]) < 8 {
		t.Errorf("admin: %v", c.Env)
	}

	// The setup script makes the role users belong to and the initial user.
	want := "CREATE ROLE alloydbsuperuser NOLOGIN CREATEDB CREATEROLE;\nALTER DATABASE postgres OWNER TO alloydbsuperuser;\nCREATE ROLE \"app\" LOGIN CREATEDB CREATEROLE IN ROLE alloydbsuperuser PASSWORD 'pa''ss';\n"
	if setup := e.files[c.Name]["00-gcp-local.sql"]; setup != want {
		t.Errorf("setup script:\n%s\nwant:\n%s", setup, want)
	}
	if _, err := os.Stat(filepath.Join(wantDir, "init")); !os.IsNotExist(err) {
		t.Errorf("the setup script, which holds a password, is still on disk: %v", err)
	}

	// Once the server has the initial password, gcp-local forgets it, and
	// remembers the port the server got.
	e.svc.mu.Lock()
	row, err := e.svc.loadClusterLocked(clusterName{"my-project", "europe-west1", "orders"})
	e.svc.mu.Unlock()
	if err != nil || row.initialPassword != "" || row.port == 0 {
		t.Errorf("stored cluster: password %q, port %d, %v", row.initialPassword, row.port, err)
	}

	// The instance says where clients connect.
	_, port, _ := net.SplitHostPort(e.dials[0])
	if inst.State != alloydbpb.Instance_READY || inst.InstanceType != alloydbpb.Instance_PRIMARY || inst.Name != primaryPath {
		t.Errorf("instance: %v", inst)
	}
	if inst.IpAddress != "127.0.0.1:"+port || inst.PublicIpAddress != inst.IpAddress {
		t.Errorf("addresses %q, %q; the server is at %s", inst.IpAddress, inst.PublicIpAddress, e.dials[0])
	}
	if inst.MachineConfig.GetCpuCount() != 2 || inst.AvailabilityType != alloydbpb.Instance_REGIONAL || inst.ActivationPolicy != alloydbpb.Instance_ALWAYS {
		t.Errorf("defaults: %v", inst)
	}
	if inst.Labels["tier"] != "gold" || inst.DatabaseFlags["max_connections"] != "200" || inst.Uid == "" || inst.Etag == "" {
		t.Errorf("settings: %v", inst)
	}
	info, err := e.client.GetConnectionInfo(e.ctx, &alloydbpb.GetConnectionInfoRequest{Parent: primaryPath})
	if err != nil {
		t.Fatal(err)
	}
	if info.IpAddress != "127.0.0.1:"+port || info.PublicIpAddress != info.IpAddress || info.InstanceUid != inst.Uid || info.Name != primaryPath+"/connectionInfo" {
		t.Errorf("connection info: %v", info)
	}
	got, err := e.client.GetInstance(e.ctx, &alloydbpb.GetInstanceRequest{Name: primaryPath})
	if err != nil || got.IpAddress != inst.IpAddress {
		t.Errorf("get: %v %v", got, err)
	}
	listed, err := e.client.ListInstances(e.ctx, &alloydbpb.ListInstancesRequest{Parent: clusterPath}).Next()
	if err != nil || listed.Name != primaryPath {
		t.Errorf("list: %v %v", listed, err)
	}

	// A second primary is refused.
	_, err = e.client.CreateInstance(e.ctx, &alloydbpb.CreateInstanceRequest{Parent: clusterPath, InstanceId: "other", Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY}})
	wantCode(t, err, codes.FailedPrecondition, "already has a primary instance, primary")
	_, err = e.client.CreateInstance(e.ctx, &alloydbpb.CreateInstanceRequest{Parent: clusterPath, InstanceId: "primary", Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY}})
	wantCode(t, err, codes.AlreadyExists, "already exists")
}

func TestReadPoolServesThePrimarysData(t *testing.T) {
	e := newEnv(t)
	e.cluster("orders", nil)
	pool := &alloydbpb.Instance{InstanceType: alloydbpb.Instance_READ_POOL, ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 2}}
	_, err := e.client.CreateInstance(e.ctx, &alloydbpb.CreateInstanceRequest{Parent: clusterPath, InstanceId: "pool", Instance: pool})
	wantCode(t, err, codes.FailedPrecondition, "no READY primary")

	primary := e.primary("orders")
	rp := e.instance("orders", "pool", pool)
	if rp.State != alloydbpb.Instance_READY || rp.IpAddress == primary.IpAddress || rp.ReadPoolConfig.NodeCount != 2 {
		t.Errorf("read pool: %v", rp)
	}
	if n := len(e.started()); n != 3 {
		t.Errorf("expected primary and two read-pool containers, got %d", n)
	}
	info, err := e.client.GetConnectionInfo(e.ctx, &alloydbpb.GetConnectionInfoRequest{Parent: clusterPath + "/instances/pool"})
	if err != nil || info.IpAddress != rp.IpAddress {
		t.Errorf("read pool connection info: %v %v", info, err)
	}

	// Without nodes, without a type, or secondary, it's refused.
	_, err = e.client.CreateInstance(e.ctx, &alloydbpb.CreateInstanceRequest{Parent: clusterPath, InstanceId: "empty", Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_READ_POOL}})
	wantCode(t, err, codes.InvalidArgument, "node_count")
	_, err = e.client.CreateInstance(e.ctx, &alloydbpb.CreateInstanceRequest{Parent: clusterPath, InstanceId: "typo", Instance: &alloydbpb.Instance{}})
	wantCode(t, err, codes.InvalidArgument, "instance_type is required")
	_, err = e.client.CreateInstance(e.ctx, &alloydbpb.CreateInstanceRequest{Parent: clusterPath, InstanceId: "sec", Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_SECONDARY}})
	wantCode(t, err, codes.InvalidArgument, "secondary instances")

	// The primary can't go while a pool depends on it.
	ctx, cancel := e.backstop()
	defer cancel()
	_, err = e.client.DeleteInstance(ctx, &alloydbpb.DeleteInstanceRequest{Name: primaryPath})
	wantCode(t, err, codes.FailedPrecondition, "read pool instances")

	// Scaling the pool is an update.
	op, err := e.client.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"read_pool_config.node_count"}},
		Instance:   &alloydbpb.Instance{Name: clusterPath + "/instances/pool", ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 5}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rp, err = op.Wait(ctx); err != nil || rp.ReadPoolConfig.NodeCount != 5 {
		t.Errorf("scaled pool: %v %v", rp, err)
	}
	del, err := e.client.DeleteInstance(ctx, &alloydbpb.DeleteInstanceRequest{Name: clusterPath + "/instances/pool"})
	if err != nil || del.Wait(ctx) != nil {
		t.Fatalf("delete pool: %v", err)
	}
	if len(e.rt.Running()) != 1 {
		t.Errorf("deleting the pool stopped the primary's server: %v", e.rt.Running())
	}
}

func TestInstanceUpdateRules(t *testing.T) {
	e := newEnv(t)
	e.cluster("orders", nil)
	e.primary("orders")
	ctx, cancel := e.backstop()
	defer cancel()
	op, err := e.client.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels", "machine_config.cpu_count", "database_flags"}},
		Instance: &alloydbpb.Instance{
			Name: primaryPath, Labels: map[string]string{"a": "b"}, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 8},
			DatabaseFlags: map[string]string{"work_mem": "8MB"}, InstanceType: alloydbpb.Instance_READ_POOL,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := op.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if inst.Labels["a"] != "b" || inst.MachineConfig.CpuCount != 8 || inst.DatabaseFlags["work_mem"] != "8MB" || inst.InstanceType != alloydbpb.Instance_PRIMARY {
		t.Errorf("update: %v", inst)
	}
	for path, msg := range map[string]string{"instance_type": "instance_type can't be updated", "read_pool_config": "READ_POOL"} {
		_, err = e.client.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{path}},
			Instance:   &alloydbpb.Instance{Name: primaryPath, ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 2}},
		})
		wantCode(t, err, codes.InvalidArgument, msg)
	}
}

func TestDeletingThePrimaryKeepsTheClustersData(t *testing.T) {
	e := newEnv(t)
	e.cluster("orders", nil)
	e.primary("orders")
	first := e.started()[0]
	dir := filepath.Join(e.dir, "projects", "my-project", "alloydb", "europe-west1", "orders")
	if _, ok := e.files[first.Name]["00-gcp-local.sql"]; !ok {
		t.Error("a new server wasn't given its setup script")
	}

	ctx, cancel := e.backstop()
	defer cancel()
	del, err := e.client.DeleteInstance(ctx, &alloydbpb.DeleteInstanceRequest{Name: primaryPath})
	if err != nil {
		t.Fatal(err)
	}
	if err := del.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if len(e.rt.Running()) != 0 {
		t.Errorf("the server still runs: %v", e.rt.Running())
	}
	if _, err := os.Stat(filepath.Join(dir, "data", "PG_VERSION")); err != nil {
		t.Errorf("the cluster's data went with its primary: %v", err)
	}
	_, err = e.client.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: primaryPath})
	wantCode(t, err, codes.NotFound, "primary doesn't exist")

	// A new primary finds the data, so no setup runs again.
	e.primary("orders")
	started := e.started()
	if len(started) != 2 {
		t.Fatalf("started %d containers", len(started))
	}
	if _, ok := e.files[started[1].Name]["00-gcp-local.sql"]; ok {
		t.Error("a server with data was set up again")
	}

	// Deleting the cluster takes its instances, its server and its data.
	_, err = e.client.DeleteCluster(ctx, &alloydbpb.DeleteClusterRequest{Name: clusterPath})
	wantCode(t, err, codes.FailedPrecondition, "still has 1 instance")
	del2, err := e.client.DeleteCluster(ctx, &alloydbpb.DeleteClusterRequest{Name: clusterPath, Force: true})
	if err != nil || del2.Wait(ctx) != nil {
		t.Fatalf("force delete: %v", err)
	}
	if len(e.rt.Running()) != 0 {
		t.Errorf("the server still runs: %v", e.rt.Running())
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the cluster's directory is still there: %v", err)
	}
	_, err = e.client.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: primaryPath})
	wantCode(t, err, codes.NotFound, "Cluster orders doesn't exist")
	var left int
	e.svc.mu.Lock()
	db, _ := e.svc.db("my-project")
	db.QueryRow(`SELECT count(*) FROM alloydb_instances`).Scan(&left)
	e.svc.mu.Unlock()
	if left != 0 {
		t.Errorf("%d instance records outlived their cluster", left)
	}
}

func TestInstanceCreateFailureRemovesIt(t *testing.T) {
	e := newEnv(t)
	e.cluster("orders", nil)
	e.rt.Mu.Lock()
	e.rt.Missing = map[string]bool{"postgres:16": true}
	e.rt.Mu.Unlock()
	ctx, cancel := e.backstop()
	defer cancel()
	op, err := e.client.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: clusterPath, InstanceId: "primary", Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = op.Wait(ctx)
	wantCode(t, err, codes.FailedPrecondition, "image postgres:16 couldn't be pulled")
	_, err = e.client.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: primaryPath})
	wantCode(t, err, codes.NotFound, "primary doesn't exist")
}

func TestFailoverAndRestartDoNothing(t *testing.T) {
	e := newEnv(t)
	e.cluster("orders", nil)
	before := e.primary("orders")
	e.instance("orders", "pool", &alloydbpb.Instance{InstanceType: alloydbpb.Instance_READ_POOL, ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 1}})
	ctx, cancel := e.backstop()
	defer cancel()

	fo, err := e.client.FailoverInstance(ctx, &alloydbpb.FailoverInstanceRequest{Name: primaryPath})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := fo.Wait(ctx); err != nil || got.Name != primaryPath || got.IpAddress != before.IpAddress {
		t.Errorf("failover: %v %v", got, err)
	}
	rs, err := e.client.RestartInstance(ctx, &alloydbpb.RestartInstanceRequest{Name: primaryPath})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := rs.Wait(ctx); err != nil || got.State != alloydbpb.Instance_READY {
		t.Errorf("restart: %v %v", got, err)
	}
	if n := len(e.started()); n != 2 {
		t.Errorf("the server was started %d times: restart and failover keep it", n)
	}
	_, err = e.client.FailoverInstance(ctx, &alloydbpb.FailoverInstanceRequest{Name: clusterPath + "/instances/pool"})
	wantCode(t, err, codes.FailedPrecondition, "applies to the primary")
	_, err = e.client.RestartInstance(ctx, &alloydbpb.RestartInstanceRequest{Name: clusterPath + "/instances/nope"})
	wantCode(t, err, codes.NotFound, "nope doesn't exist")
	if n := len(e.rt.Running()); n != 2 {
		t.Errorf("running containers: %d", n)
	}
}
