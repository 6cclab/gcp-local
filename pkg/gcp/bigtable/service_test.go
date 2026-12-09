package bigtable

// These tests run the service with a fake emulator: the fake container
// runtime serves the emulator's own code (bttest), so Google's client
// libraries pass through the proxy to a real Bigtable implementation. The
// real emulator in Docker is tested by docker_test.go with
// STACKYARD_DOCKER_TESTS=1.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/bigtable/admin/apiv2/adminpb"
	"cloud.google.com/go/bigtable/bttest"
	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/api/bigtableadmin/v2"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

const project = "my-project"

// env is a running service on a test server, with the fake emulator.
type env struct {
	t    *testing.T
	svc  *Service
	srv  *httptest.Server
	rt   *containerstest.Runtime
	emus []*bttest.Server
	// clock is the service's time, in Unix nanoseconds: it moves when a test
	// calls step.
	clock atomic.Int64
}

// step moves the service's clock.
func (e *env) step(d time.Duration) { e.clock.Add(int64(d)) }

func start(t *testing.T, dir string) *env {
	t.Helper()
	e := &env{t: t, rt: containerstest.New()}
	e.rt.Handler = func(containers.Container) http.Handler {
		emu, err := bttest.NewServer("127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		e.emus = append(e.emus, emu)
		// bttest serves on a listener of its own: forward to it.
		conn, err := grpc.NewClient("passthrough:///"+emu.Addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			t.Fatal(err)
		}
		g := grpc.NewServer(grpc.ForceServerCodecV2(rawCodec{}), grpc.UnknownServiceHandler(func(_ any, ss grpc.ServerStream) error {
			method, _ := grpc.MethodFromServerStream(ss)
			return relay(ss, conn, method, nil, nil)
		}))
		return http.HandlerFunc(g.ServeHTTP)
	}
	e.clock.Store(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).UnixNano())
	svc, err := Open(dir, Options{Runtime: e.rt, SaveDelay: 5 * time.Second, Now: func() time.Time { return time.Unix(0, e.clock.Load()).UTC() }})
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
	e.svc, e.srv = svc, srv
	t.Setenv("BIGTABLE_EMULATOR_HOST", strings.TrimPrefix(srv.URL, "http://"))
	t.Cleanup(e.stop)
	return e
}

func (e *env) stop() {
	if e.srv != nil {
		e.srv.Close()
		e.svc.Close()
		for _, emu := range e.emus {
			emu.Close()
		}
		e.srv = nil
	}
}

func (e *env) instanceAdmin() *bigtable.InstanceAdminClient {
	c, err := bigtable.NewInstanceAdminClient(context.Background(), project)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { c.Close() })
	return c
}

func (e *env) tableAdmin(instance string) *bigtable.AdminClient {
	c, err := bigtable.NewAdminClient(context.Background(), project, instance)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { c.Close() })
	return c
}

// rest is the REST client of the Admin API, as Terraform's app profile
// resource uses it.
func (e *env) rest() *bigtableadmin.Service {
	s, err := bigtableadmin.NewService(context.Background(), option.WithEndpoint(e.srv.URL+"/"), option.WithoutAuthentication())
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *env) createInstance(id string, nodes int32) {
	e.t.Helper()
	err := e.instanceAdmin().CreateInstanceWithClusters(context.Background(), &bigtable.InstanceWithClustersConfig{
		InstanceID: id, DisplayName: id, Labels: map[string]string{"env": "test"},
		Clusters: []bigtable.ClusterConfig{{ClusterID: id + "-c1", Zone: "us-central1-b", NumNodes: nodes, StorageType: bigtable.SSD}},
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

func code(err error) codes.Code { return status.Code(err) }

func TestInstanceLifecycle(t *testing.T) {
	e := start(t, t.TempDir())
	ctx := context.Background()
	ia := e.instanceAdmin()

	if err := ia.CreateInstanceWithClusters(ctx, &bigtable.InstanceWithClustersConfig{
		InstanceID: "orders-db", DisplayName: "Orders", InstanceType: bigtable.PRODUCTION, Labels: map[string]string{"team": "shop"},
		Clusters: []bigtable.ClusterConfig{
			{ClusterID: "orders-a", Zone: "europe-west1-b", NumNodes: 3, StorageType: bigtable.SSD},
			{ClusterID: "orders-b", Zone: "europe-west1-c", StorageType: bigtable.HDD},
		},
	}); err != nil {
		t.Fatal(err)
	}
	info, err := ia.InstanceInfo(ctx, "orders-db")
	if err != nil {
		t.Fatal(err)
	}
	if info.DisplayName != "Orders" || info.InstanceType != bigtable.PRODUCTION || info.InstanceState != bigtable.Ready || info.Labels["team"] != "shop" {
		t.Errorf("instance: %+v", info)
	}
	clusters, err := ia.Clusters(ctx, "orders-db")
	if err != nil || len(clusters) != 2 {
		t.Fatalf("clusters: %v %v", clusters, err)
	}
	byName := map[string]*bigtable.ClusterInfo{}
	for _, c := range clusters {
		byName[c.Name] = c
	}
	a, b := byName["orders-a"], byName["orders-b"]
	if a.Zone != "europe-west1-b" || a.ServeNodes != 3 || a.StorageType != bigtable.SSD || a.State != "READY" {
		t.Errorf("cluster a: %+v", a)
	}
	if b.ServeNodes != 1 || b.StorageType != bigtable.HDD { // no node count: one node
		t.Errorf("cluster b: %+v", b)
	}

	// Same ID twice, and a bad ID.
	err = ia.CreateInstanceWithClusters(ctx, &bigtable.InstanceWithClustersConfig{InstanceID: "orders-db", DisplayName: "x",
		Clusters: []bigtable.ClusterConfig{{ClusterID: "orders-c", Zone: "europe-west1-b", NumNodes: 1}}})
	if code(err) != codes.AlreadyExists {
		t.Errorf("duplicate instance: %v", err)
	}
	err = ia.CreateInstanceWithClusters(ctx, &bigtable.InstanceWithClustersConfig{InstanceID: "Bad_ID", DisplayName: "x",
		Clusters: []bigtable.ClusterConfig{{ClusterID: "orders-c", Zone: "europe-west1-b", NumNodes: 1}}})
	if code(err) != codes.InvalidArgument {
		t.Errorf("bad instance ID: %v", err)
	}

	// Update: display name and labels, then the node count of a cluster.
	if err := ia.UpdateInstanceWithClusters(ctx, &bigtable.InstanceWithClustersConfig{InstanceID: "orders-db", DisplayName: "Orders DB", Labels: map[string]string{"team": "platform"}}); err != nil {
		t.Fatal(err)
	}
	info, _ = ia.InstanceInfo(ctx, "orders-db")
	if info.DisplayName != "Orders DB" || info.Labels["team"] != "platform" {
		t.Errorf("after update: %+v", info)
	}
	if err := ia.UpdateCluster(ctx, "orders-db", "orders-a", 5); err != nil {
		t.Fatal(err)
	}
	if c, _ := ia.GetCluster(ctx, "orders-db", "orders-a"); c.ServeNodes != 5 {
		t.Errorf("serve nodes after update: %+v", c)
	}
	// Autoscaling replaces the node count.
	if err := ia.SetAutoscaling(ctx, "orders-db", "orders-a", bigtable.AutoscalingConfig{MinNodes: 2, MaxNodes: 6, CPUTargetPercent: 60}); err != nil {
		t.Fatal(err)
	}
	c, _ := ia.GetCluster(ctx, "orders-db", "orders-a")
	if c.AutoscalingConfig == nil || c.AutoscalingConfig.MaxNodes != 6 || c.ServeNodes != 2 {
		t.Errorf("autoscaled cluster: %+v", c)
	}
	// A node count on its own is refused while autoscaling is on; the
	// client's UpdateCluster turns autoscaling off in the same call.
	_, err = e.svc.PartialUpdateCluster(ctx, &adminpb.PartialUpdateClusterRequest{
		Cluster:    &adminpb.Cluster{Name: "projects/" + project + "/instances/orders-db/clusters/orders-a", ServeNodes: 9},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"serve_nodes"}},
	})
	if code(err) != codes.InvalidArgument {
		t.Errorf("serve_nodes on an autoscaled cluster: %v", err)
	}
	if err := ia.UpdateCluster(ctx, "orders-db", "orders-a", 9); err != nil {
		t.Fatal(err)
	}
	if c, _ := ia.GetCluster(ctx, "orders-db", "orders-a"); c.AutoscalingConfig != nil || c.ServeNodes != 9 {
		t.Errorf("cluster after UpdateCluster: %+v", c)
	}

	// Instances list; the last cluster can't go, the others can.
	all, err := ia.Instances(ctx)
	if err != nil || len(all) != 1 || all[0].Name != "orders-db" {
		t.Errorf("instances: %v %v", all, err)
	}
	if err := ia.DeleteCluster(ctx, "orders-db", "orders-b"); err != nil {
		t.Fatal(err)
	}
	if err := ia.DeleteCluster(ctx, "orders-db", "orders-a"); code(err) != codes.FailedPrecondition {
		t.Errorf("deleting the last cluster: %v", err)
	}
	if err := ia.DeleteInstance(ctx, "orders-db"); err != nil {
		t.Fatal(err)
	}
	if _, err := ia.InstanceInfo(ctx, "orders-db"); code(err) != codes.NotFound {
		t.Errorf("deleted instance: %v", err)
	}
	if err := ia.DeleteInstance(ctx, "orders-db"); code(err) != codes.NotFound {
		t.Errorf("deleting twice: %v", err)
	}
}

func TestClusterRules(t *testing.T) {
	e := start(t, t.TempDir())
	ctx := context.Background()
	ia := e.instanceAdmin()
	bad := func(name string, cfg bigtable.ClusterConfig) {
		t.Helper()
		err := ia.CreateInstanceWithClusters(ctx, &bigtable.InstanceWithClustersConfig{InstanceID: "rules-db", DisplayName: "x", Clusters: []bigtable.ClusterConfig{cfg}})
		if code(err) != codes.InvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}
	bad("bad autoscaling range", bigtable.ClusterConfig{ClusterID: "rules-c1", Zone: "us-central1-b",
		AutoscalingConfig: &bigtable.AutoscalingConfig{MinNodes: 4, MaxNodes: 2, CPUTargetPercent: 50}})
	bad("cpu target out of range", bigtable.ClusterConfig{ClusterID: "rules-c1", Zone: "us-central1-b",
		AutoscalingConfig: &bigtable.AutoscalingConfig{MinNodes: 1, MaxNodes: 2, CPUTargetPercent: 95}})
	bad("short cluster ID", bigtable.ClusterConfig{ClusterID: "c1", Zone: "us-central1-b", NumNodes: 1})
	// A DEVELOPMENT instance has one cluster.
	err := ia.CreateInstanceWithClusters(ctx, &bigtable.InstanceWithClustersConfig{InstanceID: "dev-db1", DisplayName: "x", InstanceType: bigtable.DEVELOPMENT,
		Clusters: []bigtable.ClusterConfig{{ClusterID: "dev-c1", Zone: "us-central1-b"}, {ClusterID: "dev-c2", Zone: "us-central1-c"}}})
	if code(err) != codes.InvalidArgument {
		t.Errorf("two clusters in a development instance: %v", err)
	}
}

func TestIAMPolicy(t *testing.T) {
	e := start(t, t.TempDir())
	ctx := context.Background()
	e.createInstance("iam-db1", 1)
	ia := e.instanceAdmin()
	h := ia.InstanceIAM("iam-db1")
	p, err := h.Policy(ctx)
	if err != nil || len(p.Members("roles/bigtable.reader")) != 0 {
		t.Fatalf("empty policy: %v %v", p, err)
	}
	p.Add("user:ann@example.com", "roles/bigtable.reader")
	if err := h.SetPolicy(ctx, p); err != nil {
		t.Fatal(err)
	}
	p, _ = h.Policy(ctx)
	if m := p.Members("roles/bigtable.reader"); len(m) != 1 || m[0] != "user:ann@example.com" {
		t.Errorf("policy after set: %v", m)
	}
	perms, err := h.TestPermissions(ctx, []string{"bigtable.tables.list"})
	if err != nil || len(perms) != 1 {
		t.Errorf("permissions: %v %v", perms, err)
	}
	// A stale etag is refused.
	stale := &iampb.SetIamPolicyRequest{Resource: "projects/" + project + "/instances/iam-db1", Policy: &iampb.Policy{Etag: []byte("old")}}
	if _, err := e.svc.SetIamPolicy(ctx, stale); code(err) != codes.Aborted {
		t.Errorf("stale etag: %v", err)
	}
	// A policy on an instance that isn't there.
	if _, err := ia.InstanceIAM("missing-db").Policy(ctx); code(err) != codes.NotFound {
		t.Errorf("policy of a missing instance: %v", err)
	}
	// Deleting the instance drops its policy: a new one of the same name starts empty.
	ia.DeleteInstance(ctx, "iam-db1")
	e.createInstance("iam-db1", 1)
	if p, _ := ia.InstanceIAM("iam-db1").Policy(ctx); len(p.Members("roles/bigtable.reader")) != 0 {
		t.Errorf("policy survived instance deletion: %v", p)
	}
}

func TestAppProfiles(t *testing.T) {
	e := start(t, t.TempDir())
	ctx := context.Background()
	err := e.instanceAdmin().CreateInstanceWithClusters(ctx, &bigtable.InstanceWithClustersConfig{InstanceID: "prof-db1", DisplayName: "x",
		Clusters: []bigtable.ClusterConfig{{ClusterID: "prof-c1", Zone: "us-central1-b", NumNodes: 1}, {ClusterID: "prof-c2", Zone: "us-central1-c", NumNodes: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	ia := e.instanceAdmin()
	svc := e.rest().Projects.Instances.AppProfiles
	parent := "projects/" + project + "/instances/prof-db1"

	// Through REST, as Terraform does.
	created, err := svc.Create(parent, &bigtableadmin.AppProfile{
		Description:               "batch jobs",
		MultiClusterRoutingUseAny: &bigtableadmin.MultiClusterRoutingUseAny{ClusterIds: []string{"prof-c1"}},
	}).AppProfileId("batch").IgnoreWarnings(true).Do()
	if err != nil {
		t.Fatal(err)
	}
	if created.Name != parent+"/appProfiles/batch" || created.Etag == "" || created.StandardIsolation == nil || created.StandardIsolation.Priority != "PRIORITY_HIGH" {
		t.Errorf("created: %+v", created)
	}
	// The Go client sees it too.
	got, err := ia.GetAppProfile(ctx, "prof-db1", "batch")
	if err != nil || got.Description != "batch jobs" {
		t.Fatalf("client get: %+v %v", got, err)
	}
	if _, err := svc.Create(parent, &bigtableadmin.AppProfile{SingleClusterRouting: &bigtableadmin.SingleClusterRouting{ClusterId: "prof-c1"}}).AppProfileId("batch").Do(); err == nil || !strings.Contains(err.Error(), "409") {
		t.Errorf("duplicate profile: %v", err)
	}
	if _, err := svc.Create(parent, &bigtableadmin.AppProfile{SingleClusterRouting: &bigtableadmin.SingleClusterRouting{ClusterId: "nope-c1"}}).AppProfileId("other").Do(); err == nil || !strings.Contains(err.Error(), "400") {
		t.Errorf("routing to a missing cluster: %v", err)
	}
	if _, err := svc.Create(parent, &bigtableadmin.AppProfile{}).AppProfileId("norouting").Do(); err == nil || !strings.Contains(err.Error(), "400") {
		t.Errorf("no routing policy: %v", err)
	}

	// Switch to single-cluster routing with camelCase mask paths, and wait
	// for the operation the way Terraform does.
	op, err := svc.Patch(parent+"/appProfiles/batch", &bigtableadmin.AppProfile{
		Description:          "nightly",
		SingleClusterRouting: &bigtableadmin.SingleClusterRouting{ClusterId: "prof-c2", AllowTransactionalWrites: true},
	}).UpdateMask("description,multiClusterRoutingUseAny,singleClusterRouting").Do()
	if err != nil {
		t.Fatal(err)
	}
	done, err := e.rest().Operations.Get(op.Name).Do()
	if err != nil || !done.Done {
		t.Fatalf("operation %s: %+v %v", op.Name, done, err)
	}
	got2, err := svc.Get(parent + "/appProfiles/batch").Do()
	if err != nil || got2.MultiClusterRoutingUseAny != nil || got2.SingleClusterRouting == nil ||
		got2.SingleClusterRouting.ClusterId != "prof-c2" || !got2.SingleClusterRouting.AllowTransactionalWrites || got2.Description != "nightly" || got2.Etag == created.Etag {
		t.Errorf("after update: %+v %v", got2, err)
	}
	if _, err := svc.Patch(parent+"/appProfiles/batch", &bigtableadmin.AppProfile{Etag: "stale"}).UpdateMask("description").Do(); err == nil || !strings.Contains(err.Error(), "409") {
		t.Errorf("stale etag: %v", err)
	}

	list, err := svc.List(parent).Do()
	if err != nil || len(list.AppProfiles) != 1 {
		t.Errorf("list: %+v %v", list, err)
	}
	if _, err := svc.Delete(parent + "/appProfiles/batch").IgnoreWarnings(true).Do(); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Get(parent + "/appProfiles/batch").Do(); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("deleted profile: %v", err)
	}
}

func TestTablesAndData(t *testing.T) {
	dir := t.TempDir()
	e := start(t, dir)
	ctx := context.Background()
	e.createInstance("data-db1", 1)
	ta := e.tableAdmin("data-db1")

	// A table in an instance that doesn't exist fails, as in Bigtable.
	if err := e.tableAdmin("missing-db").CreateTable(ctx, "t"); code(err) != codes.NotFound {
		t.Errorf("table in a missing instance: %v", err)
	}
	if err := ta.CreateTableFromConf(ctx, &bigtable.TableConf{
		TableID:  "events",
		Families: map[string]bigtable.GCPolicy{"cf1": bigtable.MaxVersionsPolicy(2), "cf2": bigtable.MaxAgePolicy(24 * time.Hour)},
	}); err != nil {
		t.Fatal(err)
	}
	if err := ta.CreateTable(ctx, "scratch"); err != nil {
		t.Fatal(err)
	}
	if err := ta.CreateColumnFamily(ctx, "scratch", "later"); err != nil {
		t.Fatal(err)
	}
	if err := ta.UpdateTableWithDeletionProtection(ctx, "events", bigtable.Protected); err != nil {
		t.Fatal(err)
	}
	if err := ta.DeleteTable(ctx, "scratch"); err != nil {
		t.Fatal(err)
	}
	// The last change to "events" is a column family: recorded on its own.
	if err := ta.CreateColumnFamily(ctx, "events", "cf3"); err != nil {
		t.Fatal(err)
	}

	// Rows are the emulator's: write and read through the proxy.
	client, err := bigtable.NewClient(ctx, project, "data-db1")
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
	row, err := tbl.ReadRow(ctx, "user#1")
	if err != nil || string(row["cf1"][0].Value) != "signup" {
		t.Fatalf("read row: %v %v", row, err)
	}

	// The summary lists what's recorded.
	sum, err := e.svc.Summary(ctx, project)
	if err != nil || sum.State != StateRunning || len(sum.Instances) != 1 ||
		strings.Join(sum.Instances[0].Tables, ",") != "events" || strings.Join(sum.Instances[0].Clusters, ",") != "data-db1-c1" {
		t.Errorf("summary: %+v %v", sum, err)
	}

	// A restart starts a fresh emulator: the tables come back with their
	// families, GC rules and protection, and the rows with them.
	client.Close()
	e.stop()
	e = start(t, dir)
	ta = e.tableAdmin("data-db1")
	info, err := ta.TableInfo(ctx, "events")
	if err != nil {
		t.Fatal(err)
	}
	if info.DeletionProtection != bigtable.Protected || len(info.FamilyInfos) != 3 {
		t.Fatalf("table after restart: %+v", info)
	}
	for _, f := range info.FamilyInfos {
		if f.Name == "cf1" && f.GCPolicy != "versions() > 2" || f.Name == "cf2" && f.GCPolicy != "age() > 1d" {
			t.Errorf("GC policy of %s: %q", f.Name, f.GCPolicy)
		}
	}
	if tables, _ := ta.Tables(ctx); len(tables) != 1 {
		t.Errorf("tables after restart: %v", tables)
	}
	client, _ = bigtable.NewClient(ctx, project, "data-db1")
	defer client.Close()
	if row, err := client.Open("events").ReadRow(ctx, "user#1"); err != nil || len(row["cf1"]) != 1 || string(row["cf1"][0].Value) != "signup" {
		t.Errorf("row after restart: %v %v", row, err)
	}

	// A protected table can't be deleted, but deleting its instance removes it.
	if err := ta.DeleteTable(ctx, "events"); code(err) != codes.FailedPrecondition {
		t.Errorf("deleting a protected table: %v", err)
	}
	if err := e.instanceAdmin().DeleteInstance(ctx, "data-db1"); err != nil {
		t.Fatal(err)
	}
	sum, _ = e.svc.Summary(ctx, project)
	if len(sum.Instances) != 0 {
		t.Errorf("summary after deleting the instance: %+v", sum)
	}
	// A new instance with the same name starts with no tables, here and in the emulator.
	e.createInstance("data-db1", 1)
	if tables, err := e.tableAdmin("data-db1").Tables(ctx); err != nil || len(tables) != 0 {
		t.Errorf("tables of a new instance: %v %v", tables, err)
	}
	// ...and no rows once it has a table of the old name, even after a restart.
	if err := e.tableAdmin("data-db1").CreateTable(ctx, "events"); err != nil {
		t.Fatal(err)
	}
	e.stop()
	e = start(t, dir)
	client, _ = bigtable.NewClient(ctx, project, "data-db1")
	defer client.Close()
	if row, err := client.Open("events").ReadRow(ctx, "user#1"); err != nil || len(row) != 0 {
		t.Errorf("row of a deleted instance came back: %v %v", row, err)
	}
}

func TestTablesSurviveWithoutTheEmulatorRunning(t *testing.T) {
	// Instance Admin calls don't start the emulator.
	e := start(t, t.TempDir())
	e.createInstance("lazy-db1", 1)
	if sum, _ := e.svc.Summary(context.Background(), project); sum.State != StateNotStarted {
		t.Errorf("state after instance calls: %q", sum.State)
	}
	e.rt.Mu.Lock()
	started := len(e.rt.Started)
	e.rt.Mu.Unlock()
	if started != 0 {
		t.Errorf("containers started: %d", started)
	}
}

func TestEmulatorStartFailure(t *testing.T) {
	e := start(t, t.TempDir())
	e.rt.Missing = map[string]bool{DefaultImage: true}
	e.createInstance("fail-db1", 1)
	err := e.tableAdmin("fail-db1").CreateTable(context.Background(), "t")
	if code(err) != codes.Unavailable || !strings.Contains(err.Error(), "couldn't be pulled") {
		t.Errorf("table with no emulator: %v", err)
	}
	if sum, _ := e.svc.Summary(context.Background(), project); sum.State != StateFailed || sum.Error == "" {
		t.Errorf("summary: %+v", sum)
	}
}

func TestSnake(t *testing.T) {
	got := snake([]string{"description", "multiClusterRoutingUseAny", "singleClusterRouting.clusterId", "cluster_config"})
	want := []string{"description", "multi_cluster_routing_use_any", "single_cluster_routing.cluster_id", "cluster_config"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("snake: %v", got)
	}
}
