package alloydb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	alloydb "cloud.google.com/go/alloydb/apiv1"
	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
	"github.com/6cclab/stackyard/pkg/gcp/cloudsql"
)

const (
	loc         = "projects/my-project/locations/europe-west1"
	clusterPath = loc + "/clusters/orders"
	primaryPath = clusterPath + "/instances/primary"
)

var testNow = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// fakePG stands in for a cluster's PostgreSQL server: the users and roles it
// holds. It is keyed by the cluster's admin password, so a reopened service
// finds the data a stopped one left, as it finds the data directory.
type fakePG struct {
	mu       sync.Mutex
	accounts map[string][]string // login role -> roles it belongs to
}

func newFakePG() *fakePG {
	// What the setup script makes.
	return &fakePG{accounts: map[string][]string{"postgres": {superRole}}}
}

type fakeConn struct {
	pg       *fakePG
	password string
}

func (c *fakeConn) Close() error { return nil }

func (c *fakeConn) Accounts(context.Context) ([]Account, error) {
	c.pg.mu.Lock()
	defer c.pg.mu.Unlock()
	var out []Account
	for name, roles := range c.pg.accounts {
		out = append(out, Account{Name: name, Roles: append([]string{}, roles...)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (c *fakeConn) CreateUser(_ context.Context, name, password string) error {
	c.pg.mu.Lock()
	defer c.pg.mu.Unlock()
	if _, ok := c.pg.accounts[name]; ok {
		return cloudsql.ErrExists
	}
	c.pg.accounts[name] = nil
	return nil
}

func (c *fakeConn) SetPassword(_ context.Context, name, password string) error {
	c.pg.mu.Lock()
	defer c.pg.mu.Unlock()
	if _, ok := c.pg.accounts[name]; !ok {
		return cloudsql.ErrNotFound
	}
	c.password = password
	return nil
}

func (c *fakeConn) roleExists(role string) bool {
	_, ok := c.pg.accounts[role]
	return ok || role == superRole
}

func (c *fakeConn) Grant(_ context.Context, role, user string) error {
	c.pg.mu.Lock()
	defer c.pg.mu.Unlock()
	if _, ok := c.pg.accounts[user]; !ok || !c.roleExists(role) {
		return cloudsql.ErrNotFound
	}
	c.pg.accounts[user] = append(c.pg.accounts[user], role)
	return nil
}

func (c *fakeConn) Revoke(_ context.Context, role, user string) error {
	c.pg.mu.Lock()
	defer c.pg.mu.Unlock()
	roles, ok := c.pg.accounts[user]
	if !ok {
		return cloudsql.ErrNotFound
	}
	var keep []string
	for _, r := range roles {
		if r != role {
			keep = append(keep, r)
		}
	}
	c.pg.accounts[user] = keep
	return nil
}

func (c *fakeConn) DeleteUser(_ context.Context, name string) error {
	c.pg.mu.Lock()
	defer c.pg.mu.Unlock()
	if _, ok := c.pg.accounts[name]; !ok {
		return cloudsql.ErrNotFound
	}
	delete(c.pg.accounts, name)
	return nil
}

type env struct {
	t      *testing.T
	ctx    context.Context
	dir    string
	rt     *containerstest.Runtime
	svc    *Service
	srv    *httptest.Server
	client *alloydb.AlloyDBAdminClient // REST, as Terraform's calls arrive

	mu    sync.Mutex
	pgs   map[string]*fakePG
	dials []string // the addresses dialed
	// files holds the setup files a server found in its init directory as
	// it started, by container name then file name.
	files map[string]map[string]string
}

func newEnv(t *testing.T) *env {
	e := &env{t: t, ctx: context.Background(), dir: t.TempDir(), rt: containerstest.New(), pgs: map[string]*fakePG{}, files: map[string]map[string]string{}}
	// A real server writes its data on first start; the fake does too, so a
	// second start finds data, as Postgres does.
	e.rt.StartErr = func(c containers.Container) error {
		seen := map[string]string{}
		for host, in := range c.Mounts {
			switch in {
			case "/docker-entrypoint-initdb.d":
				entries, _ := os.ReadDir(host)
				for _, f := range entries {
					b, _ := os.ReadFile(filepath.Join(host, f.Name()))
					seen[f.Name()] = string(b)
				}
			case "/var/lib/postgresql/data":
				if entries, _ := os.ReadDir(host); len(entries) == 0 {
					os.WriteFile(filepath.Join(host, "PG_VERSION"), []byte("x"), 0o644)
				}
			}
		}
		e.mu.Lock()
		e.files[c.Name] = seen
		e.mu.Unlock()
		return nil
	}
	e.open()
	return e
}

func (e *env) dial(_ context.Context, addr, admin string) (Postgres, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.dials = append(e.dials, addr)
	pg := e.pgs[admin]
	if pg == nil {
		pg = newFakePG()
		e.pgs[admin] = pg
	}
	return &fakeConn{pg: pg}, nil
}

func (e *env) open() {
	var err error
	if e.svc, err = Open(e.dir, Options{Runtime: e.rt, Dial: e.dial, Now: func() time.Time { return testNow }}); err != nil {
		e.t.Fatal(err)
	}
	h, err := e.svc.Handler()
	if err != nil {
		e.t.Fatal(err)
	}
	e.srv = httptest.NewUnstartedServer(h)
	e.srv.Config.Protocols = new(http.Protocols)
	e.srv.Config.Protocols.SetHTTP1(true)
	e.srv.Config.Protocols.SetUnencryptedHTTP2(true)
	e.srv.Start()
	if e.client, err = alloydb.NewAlloyDBAdminRESTClient(e.ctx, option.WithEndpoint(e.srv.URL), option.WithoutAuthentication()); err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(e.close)
}

// close stops the service; it's safe to call twice.
func (e *env) close() {
	if e.svc == nil {
		return
	}
	e.client.Close()
	e.srv.Close()
	e.svc.Close()
	e.svc = nil
}

func (e *env) reopen() {
	e.close()
	e.open()
}

// backstop is the longest a test waits for background work.
func (e *env) backstop() (context.Context, context.CancelFunc) {
	return context.WithTimeout(e.ctx, 30*time.Second)
}

func (e *env) cluster(id string, c *alloydbpb.Cluster) *alloydbpb.Cluster {
	e.t.Helper()
	ctx, cancel := e.backstop()
	defer cancel()
	op, err := e.client.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: c})
	if err != nil {
		e.t.Fatal(err)
	}
	res, err := op.Wait(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

func (e *env) instance(cluster, id string, in *alloydbpb.Instance) *alloydbpb.Instance {
	e.t.Helper()
	ctx, cancel := e.backstop()
	defer cancel()
	op, err := e.client.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: loc + "/clusters/" + cluster, InstanceId: id, Instance: in})
	if err != nil {
		e.t.Fatal(err)
	}
	res, err := op.Wait(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

func (e *env) primary(cluster string) *alloydbpb.Instance {
	e.t.Helper()
	return e.instance(cluster, "primary", &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY})
}

// codeOf is an error's gRPC code, also for the REST client's errors, which
// carry the status name (FAILED_PRECONDITION) in the body.
func codeOf(err error) codes.Code {
	var ge *googleapi.Error
	if errors.As(err, &ge) {
		var body struct{ Error struct{ Status string } }
		var c codes.Code
		if json.Unmarshal([]byte(ge.Body), &body) == nil && c.UnmarshalJSON([]byte(`"`+body.Error.Status+`"`)) == nil {
			return c
		}
	}
	return status.Code(err)
}

func wantCode(t *testing.T, err error, code codes.Code, contains string) {
	t.Helper()
	if err == nil || codeOf(err) != code || !strings.Contains(err.Error(), contains) {
		t.Errorf("got %v, want %v mentioning %q", err, code, contains)
	}
}

func (e *env) started() []containers.Container {
	e.rt.Mu.Lock()
	defer e.rt.Mu.Unlock()
	return append([]containers.Container{}, e.rt.Started...)
}

func TestClusterLifecycle(t *testing.T) {
	e := newEnv(t)
	enabled := true
	c := e.cluster("orders", &alloydbpb.Cluster{
		Labels:        map[string]string{"team": "orders"},
		DisplayName:   "Orders",
		NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: "projects/my-project/global/networks/default"},
		InitialUser:   &alloydbpb.UserPassword{User: "app", Password: "s3cret"},
		AutomatedBackupPolicy: &alloydbpb.AutomatedBackupPolicy{
			Enabled:  &enabled,
			Location: "europe-west1",
			Retention: &alloydbpb.AutomatedBackupPolicy_QuantityBasedRetention_{
				QuantityBasedRetention: &alloydbpb.AutomatedBackupPolicy_QuantityBasedRetention{Count: 7},
			},
		},
	})
	if c.Name != clusterPath || c.State != alloydbpb.Cluster_READY || c.Uid == "" || c.CreateTime == nil || c.Etag != "" {
		t.Errorf("cluster: %v", c)
	}
	if c.DatabaseVersion != alloydbpb.DatabaseVersion_POSTGRES_16 || c.ClusterType != alloydbpb.Cluster_PRIMARY {
		t.Errorf("defaults: version %v, type %v", c.DatabaseVersion, c.ClusterType)
	}
	if c.InitialUser.GetUser() != "app" || c.InitialUser.GetPassword() != "" {
		t.Errorf("initial user %v: the password must not come back", c.InitialUser)
	}
	if cb := c.ContinuousBackupConfig; !cb.GetEnabled() || cb.RecoveryWindowDays != 14 {
		t.Errorf("continuous backup default: %v", cb)
	}
	if got := c.AutomatedBackupPolicy.GetQuantityBasedRetention().GetCount(); got != 7 || c.AutomatedBackupPolicy.GetLocation() != "europe-west1" {
		t.Errorf("automated backup policy not kept: %v", c.AutomatedBackupPolicy)
	}
	if c.NetworkConfig.GetNetwork() != "projects/my-project/global/networks/default" || c.Labels["team"] != "orders" {
		t.Errorf("network and labels: %v", c)
	}

	got, err := e.client.GetCluster(e.ctx, &alloydbpb.GetClusterRequest{Name: clusterPath})
	if err != nil || got.Uid != c.Uid {
		t.Errorf("get: %v %v", got, err)
	}
	it := e.client.ListClusters(e.ctx, &alloydbpb.ListClustersRequest{Parent: loc})
	first, err := it.Next()
	if err != nil || first.Name != clusterPath {
		t.Errorf("list: %v %v", first, err)
	}
	if _, err := it.Next(); err != iterator.Done {
		t.Errorf("list has more than one cluster: %v", err)
	}
	// "-" lists every region.
	all, err := e.client.ListClusters(e.ctx, &alloydbpb.ListClustersRequest{Parent: "projects/my-project/locations/-"}).Next()
	if err != nil || all.Name != clusterPath {
		t.Errorf("list across regions: %v %v", all, err)
	}

	_, err = e.client.CreateCluster(e.ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "orders", Cluster: &alloydbpb.Cluster{}})
	wantCode(t, err, codes.AlreadyExists, "already exists")

	// Update: only what the mask names changes.
	ctx, cancel := e.backstop()
	defer cancel()
	op, err := e.client.UpdateCluster(ctx, &alloydbpb.UpdateClusterRequest{
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels", "display_name", "continuous_backup_config.recovery_window_days"}},
		Cluster: &alloydbpb.Cluster{
			Name: clusterPath, Labels: map[string]string{"team": "payments"}, DisplayName: "Payments",
			ContinuousBackupConfig: &alloydbpb.ContinuousBackupConfig{RecoveryWindowDays: 3},
			DatabaseVersion:        alloydbpb.DatabaseVersion_POSTGRES_14, // not in the mask
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	upd, err := op.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if upd.Labels["team"] != "payments" || upd.DisplayName != "Payments" || upd.ContinuousBackupConfig.RecoveryWindowDays != 3 || !upd.ContinuousBackupConfig.GetEnabled() {
		t.Errorf("update: %v", upd)
	}
	if upd.DatabaseVersion != alloydbpb.DatabaseVersion_POSTGRES_16 || upd.Uid != c.Uid {
		t.Errorf("update changed what it shouldn't: %v", upd)
	}
	_, err = e.client.UpdateCluster(e.ctx, &alloydbpb.UpdateClusterRequest{
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"database_version"}},
		Cluster:    &alloydbpb.Cluster{Name: clusterPath, DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_15},
	})
	wantCode(t, err, codes.InvalidArgument, "database_version can't be updated")

	// A mask that names the initial user is accepted and changes nothing: a
	// cluster Terraform imported sends it with its first update.
	op, err = e.client.UpdateCluster(ctx, &alloydbpb.UpdateClusterRequest{
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"initial_user", "display_name"}},
		Cluster:    &alloydbpb.Cluster{Name: clusterPath, DisplayName: "Orders again", InitialUser: &alloydbpb.UserPassword{User: "other", Password: "x"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if upd, err = op.Wait(ctx); err != nil || upd.DisplayName != "Orders again" || upd.InitialUser.GetUser() != "app" {
		t.Errorf("update naming the initial user: %v %v", upd, err)
	}

	// Delete removes the cluster.
	del, err := e.client.DeleteCluster(ctx, &alloydbpb.DeleteClusterRequest{Name: clusterPath})
	if err != nil {
		t.Fatal(err)
	}
	if err := del.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	_, err = e.client.GetCluster(e.ctx, &alloydbpb.GetClusterRequest{Name: clusterPath})
	wantCode(t, err, codes.NotFound, "orders doesn't exist")
}

func TestSummaries(t *testing.T) {
	e := newEnv(t)
	e.cluster("orders", nil)
	e.primary("orders")
	e.cluster("audit", nil)
	sums, err := e.svc.Summaries("my-project")
	if err != nil {
		t.Fatal(err)
	}
	got := fmt.Sprintf("%+v", sums)
	if len(sums) != 2 || sums[0].ID != "audit" || sums[1].ID != "orders" || sums[1].Location != "europe-west1" ||
		sums[1].Version != "POSTGRES_16" || sums[1].Instances != 1 || sums[0].Instances != 0 || !strings.HasPrefix(sums[1].Address, "127.0.0.1:") {
		t.Errorf("summaries: %s", got)
	}
}
