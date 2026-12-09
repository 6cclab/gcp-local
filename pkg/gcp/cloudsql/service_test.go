package cloudsql

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1beta4"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

const project = "my-project"

// fakeState is a database server's contents, kept by its admin password so a
// server "restarted" by a new Service has the same data.
type fakeState struct {
	mu    sync.Mutex
	dbs   map[string]Database
	users map[User]string
}

// fakes stands in for the database servers: Dial gives each instance an
// in-memory server. A closed gate holds every Dial until the test opens it.
type fakes struct {
	mu     sync.Mutex
	states map[string]*fakeState
	gate   chan struct{}
}

func (f *fakes) setGate(g chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gate = g
}

func (f *fakes) dial(ctx context.Context, engine, addr, password string) (Server, error) {
	f.mu.Lock()
	gate := f.gate
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.states[password]
	if st == nil {
		st = &fakeState{dbs: map[string]Database{}, users: map[User]string{}}
		if engine == "postgres" {
			st.dbs["postgres"] = Database{Name: "postgres", Charset: "UTF8", Collation: "en_US.UTF8"}
			st.users[User{Name: "postgres"}] = ""
		} else {
			for _, n := range []string{"mysql", "sys", "information_schema", "performance_schema"} {
				st.dbs[n] = Database{Name: n, Charset: "utf8mb4", Collation: "utf8mb4_0900_ai_ci"}
			}
			st.users[User{Name: "root", Host: "%"}] = ""
		}
		f.states[password] = st
	}
	return &fakeServer{st}, nil
}

type fakeServer struct{ *fakeState }

func (f *fakeServer) Close() error { return nil }

func (f *fakeServer) Databases(context.Context) ([]Database, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Database
	for _, d := range f.dbs {
		out = append(out, d)
	}
	return out, nil
}

func (f *fakeServer) CreateDatabase(_ context.Context, d Database) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.dbs[d.Name]; ok {
		return ErrExists
	}
	f.dbs[d.Name] = Database{Name: d.Name, Charset: orDefault(d.Charset, "UTF8"), Collation: orDefault(d.Collation, "en_US.UTF8")}
	return nil
}

func (f *fakeServer) DeleteDatabase(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.dbs[name]; !ok {
		return ErrNotFound
	}
	delete(f.dbs, name)
	return nil
}

func (f *fakeServer) Users(context.Context) ([]User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []User
	for u := range f.users {
		out = append(out, u)
	}
	return out, nil
}

func (f *fakeServer) CreateUser(_ context.Context, u User, password string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.users[u]; ok {
		return ErrExists
	}
	f.users[u] = password
	return nil
}

func (f *fakeServer) SetPassword(_ context.Context, u User, password string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.users[u]; !ok {
		return ErrNotFound
	}
	f.users[u] = password
	return nil
}

func (f *fakeServer) DeleteUser(_ context.Context, u User) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.users[u]; !ok {
		return ErrNotFound
	}
	delete(f.users, u)
	return nil
}

type env struct {
	t     *testing.T
	dir   string
	svc   *Service
	rt    *containerstest.Runtime
	fakes *fakes
	srv   *httptest.Server
	api   *sqladmin.Service
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, dir: t.TempDir(), rt: containerstest.New(), fakes: &fakes{states: map[string]*fakeState{}}}
	e.open()
	return e
}

// open (re)opens the service on the env's state directory.
func (e *env) open() {
	e.t.Helper()
	svc, err := Open(e.dir, Options{Runtime: e.rt, Dial: e.fakes.dial, StartTimeout: 30 * time.Second})
	if err != nil {
		e.t.Fatal(err)
	}
	h, err := svc.Handler()
	if err != nil {
		e.t.Fatal(err)
	}
	e.svc, e.srv = svc, httptest.NewServer(h)
	e.api, err = sqladmin.NewService(context.Background(), option.WithEndpoint(e.srv.URL), option.WithoutAuthentication())
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(e.close)
}

func (e *env) close() {
	if e.srv != nil {
		e.srv.Close()
		e.svc.Close()
		e.srv = nil
	}
}

// reopen stops the service and opens it again, as a gcp-local restart.
func (e *env) reopen() {
	e.close()
	e.open()
}

// wait polls an operation until it's done.
func (e *env) wait(op *sqladmin.Operation) *sqladmin.Operation {
	e.t.Helper()
	deadline := time.Now().Add(30 * time.Second) // backstop
	for op.Status != "DONE" {
		if time.Now().After(deadline) {
			e.t.Fatalf("operation %s is still %s", op.Name, op.Status)
		}
		time.Sleep(2 * time.Millisecond)
		var err error
		if op, err = e.api.Operations.Get(project, op.Name).Do(); err != nil {
			e.t.Fatal(err)
		}
	}
	return op
}

// done waits for an operation and fails if it failed.
func (e *env) done(op *sqladmin.Operation, err error) *sqladmin.Operation {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
	op = e.wait(op)
	if op.Error != nil {
		e.t.Fatalf("operation %s %s failed: %+v", op.OperationType, op.Name, op.Error.Errors)
	}
	return op
}

func (e *env) create(name, version string) *sqladmin.DatabaseInstance {
	e.t.Helper()
	e.done(e.api.Instances.Insert(project, &sqladmin.DatabaseInstance{
		Name: name, Region: "europe-west1", DatabaseVersion: version, RootPassword: "root-pw",
		Settings: &sqladmin.Settings{Tier: "db-f1-micro"},
	}).Do())
	inst, err := e.api.Instances.Get(project, name).Do()
	if err != nil {
		e.t.Fatal(err)
	}
	return inst
}

// apiError returns the Cloud SQL error behind err: HTTP status and reason.
func apiError(t *testing.T, err error) (int, string) {
	t.Helper()
	var ge *googleapi.Error
	if !errors.As(err, &ge) {
		t.Fatalf("want an API error, got %v", err)
	}
	reason := ""
	if len(ge.Errors) > 0 {
		reason = ge.Errors[0].Reason
	}
	return ge.Code, reason
}

func TestInstanceLifecycle(t *testing.T) {
	e := newEnv(t)
	gate := make(chan struct{})
	e.fakes.setGate(gate)

	op, err := e.api.Instances.Insert(project, &sqladmin.DatabaseInstance{
		Name: "main", Region: "europe-west1", DatabaseVersion: "POSTGRES_16", RootPassword: "s3cret'pw",
		Settings: &sqladmin.Settings{Tier: "db-f1-micro"},
	}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if op.OperationType != "CREATE" || op.Status == "DONE" || op.TargetId != "main" || op.Kind != "sql#operation" {
		t.Errorf("insert operation: %+v", op)
	}
	// While the server starts, the instance is PENDING_CREATE and can't be
	// used.
	inst, err := e.api.Instances.Get(project, "main").Do()
	if err != nil || inst.State != "PENDING_CREATE" {
		t.Fatalf("pending instance: %+v %v", inst, err)
	}
	if _, err := e.api.Databases.Insert(project, "main", &sqladmin.Database{Name: "app"}).Do(); err == nil {
		t.Error("created a database in an instance that isn't running")
	} else if code, reason := apiError(t, err); code != 409 || reason != "operationInProgress" {
		t.Errorf("database in a pending instance: %d %s", code, reason)
	}
	if _, err := e.api.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: "main", Settings: &sqladmin.Settings{Tier: "x"}, DatabaseVersion: "POSTGRES_16"}).Do(); err == nil {
		t.Error("inserted an instance twice")
	} else if code, reason := apiError(t, err); code != 409 || reason != "instanceAlreadyExists" {
		t.Errorf("duplicate instance: %d %s", code, reason)
	}

	close(gate)
	if op = e.wait(op); op.Error != nil {
		t.Fatalf("insert failed: %+v", op.Error)
	}
	inst, err = e.api.Instances.Get(project, "main").Do()
	if err != nil {
		t.Fatal(err)
	}
	if inst.State != "RUNNABLE" || inst.ConnectionName != "my-project:europe-west1:main" || inst.DatabaseVersion != "POSTGRES_16" ||
		inst.Region != "europe-west1" || inst.Project != project || inst.Kind != "sql#instance" || inst.BackendType != "SECOND_GEN" ||
		inst.InstanceType != "CLOUD_SQL_INSTANCE" || inst.RootPassword != "" {
		t.Errorf("instance: %+v", inst)
	}
	if len(inst.IpAddresses) != 1 || inst.IpAddresses[0].Type != "PRIMARY" || inst.IpAddresses[0].IpAddress != "127.0.0.1" {
		t.Errorf("addresses: %+v", inst.IpAddresses)
	}
	if !strings.HasSuffix(inst.ServiceAccountEmailAddress, "@gcp-sa-cloud-sql.iam.gserviceaccount.com") ||
		!strings.HasPrefix(inst.SelfLink, e.srv.URL+"/sql/v1beta4/projects/my-project/instances/main") {
		t.Errorf("service account %q, self link %q", inst.ServiceAccountEmailAddress, inst.SelfLink)
	}
	s := inst.Settings
	if s.Tier != "db-f1-micro" || s.SettingsVersion != 1 || s.ActivationPolicy != "ALWAYS" || s.AvailabilityType != "ZONAL" ||
		s.PricingPlan != "PER_USE" || s.DataDiskType != "PD_SSD" || s.DataDiskSizeGb != 10 || s.StorageAutoResize == nil || !*s.StorageAutoResize ||
		s.Edition != "ENTERPRISE" || s.IpConfiguration == nil || !s.IpConfiguration.Ipv4Enabled {
		t.Errorf("settings: %+v", s)
	}

	// The server: image, port, admin account, data under the state dir.
	e.rt.Mu.Lock()
	started := e.rt.Started
	e.rt.Mu.Unlock()
	if len(started) != 1 {
		t.Fatalf("started %d containers", len(started))
	}
	c := started[0]
	if c.Image != versions["POSTGRES_16"].image || c.Port != "5432" || c.HostPort != "5432" || c.Env["POSTGRES_USER"] != adminUser ||
		c.Labels[containers.LabelKind] != KindSQL || !strings.HasPrefix(c.Name, "gcp-local-sql-") {
		t.Errorf("container: %+v", c)
	}
	var dataHost string
	for host, in := range c.Mounts {
		if in == "/var/lib/postgresql/data" {
			dataHost = host
		}
	}
	// Its socket goes in the volume Cloud Run containers mount.
	if c.Mounts[containers.CloudSQLVolume(e.svc.stateKey)] != "/cloudsql" || len(c.Command) != 3 ||
		c.Env["GCP_LOCAL_CLOUDSQL_SOCKET"] != "/cloudsql/"+project+":europe-west1:main" {
		t.Errorf("socket: %v %q %v", c.Mounts, c.Command, c.Env)
	}
	if dataHost != filepath.Join(e.svc.dataDir(project, "main"), "data") {
		t.Errorf("data mounted from %q", dataHost)
	}
	if _, err := os.Stat(filepath.Join(e.svc.dataDir(project, "main"), "init")); !os.IsNotExist(err) {
		t.Errorf("the setup script, which holds passwords, was left behind: %v", err)
	}

	list, err := e.api.Instances.List(project).Do()
	if err != nil || len(list.Items) != 1 || list.Items[0].Name != "main" || list.Kind != "sql#instancesList" {
		t.Errorf("list: %+v %v", list, err)
	}
	if _, err := e.api.Instances.Get(project, "other").Do(); err == nil {
		t.Error("got an instance that doesn't exist")
	} else if code, reason := apiError(t, err); code != 404 || reason != "instanceDoesNotExist" {
		t.Errorf("missing instance: %d %s", code, reason)
	}

	// Patch merges and raises the settings version; update (PUT) replaces
	// the settings.
	e.done(e.api.Instances.Patch(project, "main", &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{
		UserLabels: map[string]string{"team": "data"}, SettingsVersion: 1,
	}}).Do())
	inst, _ = e.api.Instances.Get(project, "main").Do()
	if inst.Settings.SettingsVersion != 2 || inst.Settings.Tier != "db-f1-micro" || inst.Settings.UserLabels["team"] != "data" {
		t.Errorf("after patch: %+v", inst.Settings)
	}
	e.done(e.api.Instances.Update(project, "main", &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{
		Tier: "db-g1-small", SettingsVersion: 2,
	}}).Do())
	inst, _ = e.api.Instances.Get(project, "main").Do()
	if inst.Settings.SettingsVersion != 3 || inst.Settings.Tier != "db-g1-small" || len(inst.Settings.UserLabels) != 0 {
		t.Errorf("after update: %+v", inst.Settings)
	}
	if _, err := e.api.Instances.Update(project, "main", &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{Tier: "db-f1-micro", SettingsVersion: 1}}).Do(); err == nil {
		t.Error("updated with a stale settings version")
	} else if code, _ := apiError(t, err); code != 412 {
		t.Errorf("stale settings version: %d", code)
	}
	if _, err := e.api.Instances.Patch(project, "main", &sqladmin.DatabaseInstance{DatabaseVersion: "POSTGRES_15"}).Do(); err == nil {
		t.Error("changed the database version")
	} else if code, _ := apiError(t, err); code != 501 {
		t.Errorf("version change: %d", code)
	}

	// Deletion protection blocks a delete until it's turned off.
	e.done(e.api.Instances.Patch(project, "main", &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{DeletionProtectionEnabled: true}}).Do())
	if _, err := e.api.Instances.Delete(project, "main").Do(); err == nil {
		t.Error("deleted a protected instance")
	} else if code, _ := apiError(t, err); code != 400 {
		t.Errorf("protected delete: %d", code)
	}
	e.done(e.api.Instances.Patch(project, "main", &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{
		DeletionProtectionEnabled: false, ForceSendFields: []string{"DeletionProtectionEnabled"},
	}}).Do())
	e.done(e.api.Instances.Delete(project, "main").Do())
	if _, err := e.api.Instances.Get(project, "main").Do(); err == nil {
		t.Error("the deleted instance is still there")
	}
	if running := e.rt.Running(); len(running) != 0 {
		t.Errorf("containers still running: %v", running)
	}
	if _, err := os.Stat(e.svc.dataDir(project, "main")); !os.IsNotExist(err) {
		t.Errorf("the deleted instance's data is still there: %v", err)
	}
}

func TestInsertValidation(t *testing.T) {
	e := newEnv(t)
	for name, tc := range map[string]struct {
		inst   *sqladmin.DatabaseInstance
		code   int
		reason string
	}{
		"bad name":      {&sqladmin.DatabaseInstance{Name: "Main_DB", DatabaseVersion: "POSTGRES_16", Settings: &sqladmin.Settings{Tier: "db-f1-micro"}}, 400, "invalid"},
		"no tier":       {&sqladmin.DatabaseInstance{Name: "main", DatabaseVersion: "POSTGRES_16", Settings: &sqladmin.Settings{}}, 400, "invalid"},
		"old version":   {&sqladmin.DatabaseInstance{Name: "main", DatabaseVersion: "POSTGRES_9_6", Settings: &sqladmin.Settings{Tier: "db-f1-micro"}}, 501, "unimplemented"},
		"sql server":    {&sqladmin.DatabaseInstance{Name: "main", DatabaseVersion: "SQLSERVER_2019_STANDARD", Settings: &sqladmin.Settings{Tier: "db-custom-2-7680"}}, 501, "unimplemented"},
		"replica":       {&sqladmin.DatabaseInstance{Name: "main", DatabaseVersion: "POSTGRES_16", MasterInstanceName: "other", Settings: &sqladmin.Settings{Tier: "db-f1-micro"}}, 404, "instanceDoesNotExist"},
		"other project": {&sqladmin.DatabaseInstance{Name: "main", Project: "elsewhere", DatabaseVersion: "POSTGRES_16", Settings: &sqladmin.Settings{Tier: "db-f1-micro"}}, 400, "invalid"},
	} {
		_, err := e.api.Instances.Insert(project, tc.inst).Do()
		if err == nil {
			t.Errorf("%s: inserted", name)
			continue
		}
		if code, reason := apiError(t, err); code != tc.code || reason != tc.reason {
			t.Errorf("%s: %d %s, want %d %s (%v)", name, code, reason, tc.code, tc.reason, err)
		}
	}
	if list, _ := e.api.Instances.List(project).Do(); len(list.Items) != 0 {
		t.Errorf("a rejected insert left an instance: %+v", list.Items)
	}
}

// MySQL is the default version, as in Cloud SQL, and is where users have
// hosts.
func TestDatabasesAndUsers(t *testing.T) {
	e := newEnv(t)
	for _, tc := range []struct {
		version, host string
		builtIn       string
	}{{"POSTGRES_15", "", "postgres"}, {"MYSQL_8_0", "%", "root"}} {
		t.Run(tc.version, func(t *testing.T) {
			name := strings.ToLower(strings.ReplaceAll(tc.version, "_", "-"))
			e.create(name, tc.version)

			e.done(e.api.Databases.Insert(project, name, &sqladmin.Database{Name: "app", Charset: "UTF8"}).Do())
			if _, err := e.api.Databases.Insert(project, name, &sqladmin.Database{Name: "app"}).Do(); err == nil {
				t.Error("created a database twice")
			} else if code, reason := apiError(t, err); code != 409 || reason != "conflict" {
				t.Errorf("duplicate database: %d %s", code, reason)
			}
			db, err := e.api.Databases.Get(project, name, "app").Do()
			if err != nil || db.Name != "app" || db.Charset != "UTF8" || db.Instance != name || db.Project != project || db.Collation == "" || db.Kind != "sql#database" {
				t.Errorf("database: %+v %v", db, err)
			}
			dbs, err := e.api.Databases.List(project, name).Do()
			if err != nil || !hasDatabase(dbs, "app") {
				t.Errorf("databases: %+v %v", dbs, err)
			}

			// The built-in user is there; a new one is listed, changed and
			// deleted by name and host.
			users, _ := e.api.Users.List(project, name).Do()
			if len(users.Items) != 1 || users.Items[0].Name != tc.builtIn || users.Items[0].Host != tc.host || users.Items[0].Type != "BUILT_IN" {
				t.Errorf("built-in users: %+v", users.Items)
			}
			e.done(e.api.Users.Insert(project, name, &sqladmin.User{Name: "app", Password: "pw1"}).Do())
			if _, err := e.api.Users.Insert(project, name, &sqladmin.User{Name: "app", Password: "pw1"}).Do(); err == nil {
				t.Error("created a user twice")
			} else if code, _ := apiError(t, err); code != 409 {
				t.Errorf("duplicate user: %d", code)
			}
			u, err := e.api.Users.Get(project, name, "app").Do()
			if err != nil || u.Name != "app" || u.Host != tc.host || u.Instance != name {
				t.Errorf("user: %+v %v", u, err)
			}
			e.done(e.api.Users.Update(project, name, &sqladmin.User{Name: "app", Password: "pw2"}).Host(tc.host).Name("app").Do())
			if got := e.password(name, User{Name: "app", Host: tc.host}); got != "pw2" {
				t.Errorf("password after update: %q", got)
			}
			e.done(e.api.Users.Update(project, name, &sqladmin.User{Password: "root-pw2"}).Host(tc.host).Name(tc.builtIn).Do())
			if _, err := e.api.Users.Update(project, name, &sqladmin.User{Password: "x"}).Host(tc.host).Name("nobody").Do(); err == nil {
				t.Error("updated a user that doesn't exist")
			} else if code, _ := apiError(t, err); code != 404 {
				t.Errorf("missing user update: %d", code)
			}
			e.done(e.api.Users.Insert(project, name, &sqladmin.User{Name: "iam@example.com", Type: iamUser}).Do())
			iam, err := e.api.Users.Get(project, name, "iam@example.com").Do()
			if err != nil || iam.Type != iamUser {
				t.Fatalf("IAM user: %+v, %v", iam, err)
			}
			e.done(e.api.Users.Delete(project, name).Host(tc.host).Name("iam@example.com").Do())

			e.done(e.api.Users.Delete(project, name).Host(tc.host).Name("app").Do())
			if _, err := e.api.Users.Get(project, name, "app").Do(); err == nil {
				t.Error("the deleted user is still there")
			} else if code, _ := apiError(t, err); code != 404 {
				t.Errorf("deleted user: %d", code)
			}
			if _, err := e.api.Users.Delete(project, name).Host(tc.host).Name("app").Do(); err == nil {
				t.Error("deleted a user twice")
			}

			e.done(e.api.Databases.Delete(project, name, "app").Do())
			if _, err := e.api.Databases.Get(project, name, "app").Do(); err == nil {
				t.Error("the deleted database is still there")
			} else if code, _ := apiError(t, err); code != 404 {
				t.Errorf("deleted database: %d", code)
			}
			if _, err := e.api.Databases.Delete(project, name, "app").Do(); err == nil {
				t.Error("deleted a database twice")
			}
		})
	}
}

func hasDatabase(l *sqladmin.DatabasesListResponse, name string) bool {
	for _, d := range l.Items {
		if d.Name == name {
			return true
		}
	}
	return false
}

// password reads a user's password from the fake server.
func (e *env) password(instance string, u User) string {
	e.t.Helper()
	srv, row, err := e.svc.server(context.Background(), project, instance)
	if err != nil {
		e.t.Fatal(err)
	}
	_ = row
	st := srv.(*fakeServer)
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.users[u]
}

// An instance's server starts again when gcp-local does, on the port it had,
// with its data.
func TestRestartKeepsInstancesAndData(t *testing.T) {
	e := newEnv(t)
	e.create("main", "POSTGRES_16")
	e.done(e.api.Databases.Insert(project, "main", &sqladmin.Database{Name: "app"}).Do())
	before, _ := e.api.Instances.Get(project, "main").Do()

	gate := make(chan struct{})
	e.fakes.setGate(gate)
	e.reopen()
	// Until the server is up the instance reports MAINTENANCE, and the
	// operations that need the server wait for it.
	inst, err := e.api.Instances.Get(project, "main").Do()
	if err != nil || inst.State != "MAINTENANCE" {
		t.Fatalf("restarting instance: %+v %v", inst, err)
	}
	close(gate)
	if _, err := e.api.Databases.List(project, "main").Do(); err != nil {
		t.Fatal(err)
	}
	after, _ := e.api.Instances.Get(project, "main").Do()
	if after.State != "RUNNABLE" || after.ConnectionName != before.ConnectionName || after.ServiceAccountEmailAddress != before.ServiceAccountEmailAddress ||
		after.CreateTime != before.CreateTime || after.Settings.SettingsVersion != before.Settings.SettingsVersion {
		t.Errorf("after restart: %+v, before %+v", after, before)
	}
	dbs, _ := e.api.Databases.List(project, "main").Do()
	if !hasDatabase(dbs, "app") {
		t.Errorf("databases after restart: %+v", dbs.Items)
	}
	if running := e.rt.Running(); len(running) != 1 {
		t.Errorf("running containers: %v", running)
	}
	ops, err := e.api.Operations.List(project).Instance("main").Do()
	if err != nil || len(ops.Items) < 2 {
		t.Errorf("operations kept: %+v %v", ops, err)
	}
}

// gcp-local stopping while a server is being created leaves a FAILED
// instance with a failed operation, not one that stays pending for ever. So
// does a crash, which leaves the instance PENDING_CREATE in the state.
func TestPendingInstanceFailsOnRestart(t *testing.T) {
	e := newEnv(t)
	e.fakes.setGate(make(chan struct{})) // never opens
	op, err := e.api.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: "main", DatabaseVersion: "POSTGRES_16", Settings: &sqladmin.Settings{Tier: "db-f1-micro"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	e.close()
	e.fakes.setGate(nil)
	e.open()
	inst, err := e.api.Instances.Get(project, "main").Do()
	if err != nil || inst.State != "FAILED" {
		t.Errorf("instance after shutdown: %+v %v", inst, err)
	}
	if op, err = e.api.Operations.Get(project, op.Name).Do(); err != nil {
		t.Fatal(err)
	}
	if op.Status != "DONE" || op.Error == nil {
		t.Errorf("operation: %+v", op)
	}

	e.done(e.api.Instances.Delete(project, "main").Do())
	e.create("crashed", "POSTGRES_16")
	e.svc.mu.Lock()
	r, _ := e.svc.getLocked(project, "crashed")
	r.spec["state"] = statePending
	db, _ := e.svc.db(project)
	e.svc.saveLocked(db, r)
	e.svc.mu.Unlock()
	e.reopen()
	if inst, _ := e.api.Instances.Get(project, "crashed").Do(); inst.State != "FAILED" {
		t.Errorf("instance after a crash: %s", inst.State)
	}
}

func TestStartFailureFailsTheOperation(t *testing.T) {
	e := newEnv(t)
	e.rt.Missing = map[string]bool{versions["POSTGRES_16"].image: true}
	op, err := e.api.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: "main", DatabaseVersion: "POSTGRES_16", Settings: &sqladmin.Settings{Tier: "db-f1-micro"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	op = e.wait(op)
	if op.Error == nil || len(op.Error.Errors) == 0 || !strings.Contains(op.Error.Errors[0].Message, versions["POSTGRES_16"].image+" couldn't be pulled") {
		t.Fatalf("operation: %+v", op)
	}
	if inst, _ := e.api.Instances.Get(project, "main").Do(); inst.State != "FAILED" {
		t.Errorf("state %q", inst.State)
	}
	// A failed instance can be deleted, and its name reused with the option enabled.
	e.svc.opts.AllowDeletedNameReuse = true
	e.done(e.api.Instances.Delete(project, "main").Do())
	e.rt.Mu.Lock()
	e.rt.Missing = nil
	e.rt.Mu.Unlock()
	e.create("main", "POSTGRES_16")
}

func TestRestartOperation(t *testing.T) {
	e := newEnv(t)
	e.create("main", "MYSQL_8_0")
	e.done(e.api.Databases.Insert(project, "main", &sqladmin.Database{Name: "app"}).Do())
	gate := make(chan struct{})
	e.fakes.setGate(gate)
	op, err := e.api.Instances.Restart(project, "main").Do()
	if err != nil {
		t.Fatal(err)
	}
	// While the server restarts the instance is in maintenance.
	if inst, _ := e.api.Instances.Get(project, "main").Do(); inst.State != "MAINTENANCE" {
		t.Errorf("state during restart: %s", inst.State)
	}
	close(gate)
	e.done(op, nil)
	inst, _ := e.api.Instances.Get(project, "main").Do()
	if inst.State != "RUNNABLE" {
		t.Errorf("state after restart: %s", inst.State)
	}
	e.rt.Mu.Lock()
	n := len(e.rt.Started)
	e.rt.Mu.Unlock()
	if n != 2 {
		t.Errorf("containers started: %d, want 2", n)
	}
	if dbs, _ := e.api.Databases.List(project, "main").Do(); !hasDatabase(dbs, "app") {
		t.Error("the database is gone after a restart")
	}
}

// A new server asks for its engine's usual port, falls back to any free one
// when it's taken, and keeps the port it got.
type portRuntime struct {
	*containerstest.Runtime
	taken map[string]bool
	asked []string
}

func (p *portRuntime) Start(ctx context.Context, c containers.Container) (string, error) {
	p.asked = append(p.asked, c.HostPort)
	if p.taken[c.HostPort] {
		return "", errors.New("port is already allocated")
	}
	return p.Runtime.Start(ctx, c)
}

func TestServerPorts(t *testing.T) {
	rt := &portRuntime{Runtime: containerstest.New(), taken: map[string]bool{"5432": true}}
	fk := &fakes{states: map[string]*fakeState{}}
	svc, err := Open(t.TempDir(), Options{Runtime: rt, Dial: fk.dial})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	op, err := svc.createInstance(project, spec{"name": "main", "databaseVersion": "POSTGRES_16", "settings": spec{"tier": "db-f1-micro"}})
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		got, _ := svc.getOp(project, str(op, "name"))
		if str(got, "status") == "DONE" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the instance never started")
		}
	}
	if len(rt.asked) != 2 || rt.asked[0] != "5432" || rt.asked[1] != "" {
		t.Errorf("host ports asked for: %q", rt.asked)
	}
	inst, err := svc.getInstance(project, "main", "")
	if err != nil {
		t.Fatal(err)
	}
	port, _ := inst["gcpLocalPort"].(int)
	if port == 0 || port == 5432 {
		t.Errorf("gcpLocalPort %v", inst["gcpLocalPort"])
	}
	sums := svc.Summaries(project)
	if len(sums) != 1 || !strings.HasSuffix(sums[0].Address, ":"+itoa(int64(port))) || sums[0].State != "RUNNABLE" || sums[0].Version != "POSTGRES_16" {
		t.Errorf("summaries: %+v", sums)
	}
}

func TestSummaries(t *testing.T) {
	e := newEnv(t)
	e.create("main", "POSTGRES_16")
	e.done(e.api.Databases.Insert(project, "main", &sqladmin.Database{Name: "shop"}).Do())
	e.done(e.api.Databases.Insert(project, "main", &sqladmin.Database{Name: "audit"}).Do())
	sums := e.svc.Summaries(project)
	if len(sums) != 1 {
		t.Fatalf("summaries: %+v", sums)
	}
	s := sums[0]
	if s.ID != "main" || s.Region != "europe-west1" || s.Version != "POSTGRES_16" || s.State != "RUNNABLE" ||
		!strings.HasPrefix(s.Address, "127.0.0.1:") || strings.Join(s.Databases, ",") != "audit,shop" {
		t.Errorf("summary: %+v", s)
	}
	if got := e.svc.Summaries("other-project"); len(got) != 0 {
		t.Errorf("another project's summaries: %+v", got)
	}
}

func TestTiersFlagsAndCloneValidation(t *testing.T) {
	e := newEnv(t)
	tiers, err := e.api.Tiers.List(project).Do()
	if err != nil || len(tiers.Items) == 0 || tiers.Items[0].Tier == "" {
		t.Errorf("tiers: %+v %v", tiers, err)
	}
	fl, err := e.api.Flags.List().DatabaseVersion("POSTGRES_15").Do()
	if err != nil || len(fl.Items) == 0 || fl.Items[0].AppliesTo[0] != "POSTGRES_15" {
		t.Errorf("flags: %+v %v", fl, err)
	}
	e.create("main", "POSTGRES_16")
	settings, err := e.api.Connect.Get(project, "main").Do()
	if err != nil || settings.ServerCaCert == nil || settings.DnsName == "" {
		t.Fatalf("connect settings: %+v, %v", settings, err)
	}
	if _, err := e.api.Instances.Clone(project, "main", &sqladmin.InstancesCloneRequest{}).Do(); err == nil {
		t.Fatal("clone unexpectedly succeeded")
	} else if code, reason := apiError(t, err); code != 400 || reason != "invalid" {
		t.Errorf("clone: %d %s", code, reason)
	}
}
