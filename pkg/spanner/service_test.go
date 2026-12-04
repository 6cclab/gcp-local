package spanner

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"local-stack/pkg/containers"
	"local-stack/pkg/containers/containerstest"
)

// fakeEmulator stands in for Google's emulator: the two admin APIs, in
// memory, over gRPC, and the few REST calls the tests make.
type fakeEmulator struct {
	instancepb.UnimplementedInstanceAdminServer
	databasepb.UnimplementedDatabaseAdminServer

	mu                 sync.Mutex
	instances          map[string]*instancepb.Instance
	dbs                map[string]*databasepb.Database
	ddl                map[string][]string
	calls              []string // the methods called, in order
	failCreateInstance bool
}

func newFake() *fakeEmulator {
	return &fakeEmulator{instances: map[string]*instancepb.Instance{}, dbs: map[string]*databasepb.Database{}, ddl: map[string][]string{}}
}

func (f *fakeEmulator) called(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == method {
			n++
		}
	}
	return n
}

// Both admin services have IAM calls, which the emulator doesn't have.
func (f *fakeEmulator) GetIamPolicy(context.Context, *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	return nil, status.Error(codes.Unimplemented, "Cloud Spanner Emulator does not support IAM policies.")
}

func (f *fakeEmulator) SetIamPolicy(context.Context, *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	return nil, status.Error(codes.Unimplemented, "Cloud Spanner Emulator does not support IAM policies.")
}

func (f *fakeEmulator) TestIamPermissions(context.Context, *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	return nil, status.Error(codes.Unimplemented, "Cloud Spanner Emulator does not support IAM policies.")
}

func (f *fakeEmulator) log(method string) { f.calls = append(f.calls, method) }

var done = &longrunningpb.Operation{Name: "op", Done: true}

func (f *fakeEmulator) CreateInstance(_ context.Context, r *instancepb.CreateInstanceRequest) (*longrunningpb.Operation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("CreateInstance")
	if f.failCreateInstance {
		return nil, status.Error(codes.InvalidArgument, "bad instance")
	}
	// As the emulator does: one of nodes and processing units in a request,
	// both in what it reports.
	if r.Instance.NodeCount != 0 && r.Instance.ProcessingUnits != 0 {
		return nil, status.Error(codes.InvalidArgument, "Only one of nodes or processing units should be specified.")
	}
	f.createInstance(r.Parent, r.InstanceId, r.Instance)
	if r.Instance.NodeCount != 0 {
		f.instances[r.Parent+"/instances/"+r.InstanceId].ProcessingUnits = r.Instance.NodeCount * 1000
	}
	return done, nil
}

func (f *fakeEmulator) createInstance(parent, id string, inst *instancepb.Instance) {
	c := proto.Clone(inst).(*instancepb.Instance)
	c.Name, c.State = parent+"/instances/"+id, instancepb.Instance_READY
	f.instances[c.Name] = c
}

func (f *fakeEmulator) GetInstance(_ context.Context, r *instancepb.GetInstanceRequest) (*instancepb.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("GetInstance")
	if inst, ok := f.instances[r.Name]; ok {
		return inst, nil
	}
	return nil, status.Errorf(codes.NotFound, "Instance not found: %s", r.Name)
}

func (f *fakeEmulator) ListInstances(_ context.Context, r *instancepb.ListInstancesRequest) (*instancepb.ListInstancesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("ListInstances")
	res := &instancepb.ListInstancesResponse{}
	for name, inst := range f.instances {
		if strings.HasPrefix(name, r.Parent+"/") {
			res.Instances = append(res.Instances, inst)
		}
	}
	return res, nil
}

func (f *fakeEmulator) DeleteInstance(_ context.Context, r *instancepb.DeleteInstanceRequest) (*emptypb.Empty, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("DeleteInstance")
	f.deleteInstance(r.Name)
	return &emptypb.Empty{}, nil
}

func (f *fakeEmulator) deleteInstance(name string) {
	delete(f.instances, name)
	for db := range f.dbs {
		if strings.HasPrefix(db, name+"/") {
			delete(f.dbs, db)
			delete(f.ddl, db)
		}
	}
}

func (f *fakeEmulator) CreateDatabase(_ context.Context, r *databasepb.CreateDatabaseRequest) (*longrunningpb.Operation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("CreateDatabase")
	id := strings.Trim(strings.TrimPrefix(r.CreateStatement, "CREATE DATABASE "), "`\"")
	name := r.Parent + "/databases/" + id
	f.dbs[name] = &databasepb.Database{Name: name, DatabaseDialect: r.DatabaseDialect, State: databasepb.Database_READY}
	f.ddl[name] = r.ExtraStatements
	return done, nil
}

func (f *fakeEmulator) ListDatabases(_ context.Context, r *databasepb.ListDatabasesRequest) (*databasepb.ListDatabasesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("ListDatabases")
	res := &databasepb.ListDatabasesResponse{}
	for name, d := range f.dbs {
		if strings.HasPrefix(name, r.Parent+"/") {
			res.Databases = append(res.Databases, d)
		}
	}
	return res, nil
}

func (f *fakeEmulator) GetDatabase(_ context.Context, r *databasepb.GetDatabaseRequest) (*databasepb.Database, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("GetDatabase")
	if d, ok := f.dbs[r.Name]; ok {
		return d, nil
	}
	return nil, status.Errorf(codes.NotFound, "Database not found: %s", r.Name)
}

func (f *fakeEmulator) GetDatabaseDdl(_ context.Context, r *databasepb.GetDatabaseDdlRequest) (*databasepb.GetDatabaseDdlResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("GetDatabaseDdl")
	return &databasepb.GetDatabaseDdlResponse{Statements: f.ddl[r.Database]}, nil
}

func (f *fakeEmulator) UpdateDatabaseDdl(_ context.Context, r *databasepb.UpdateDatabaseDdlRequest) (*longrunningpb.Operation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("UpdateDatabaseDdl")
	f.ddl[r.Database] = append(f.ddl[r.Database], r.Statements...)
	return done, nil
}

// handler serves gRPC, and REST as the emulator's gateway: instances can be
// created and deleted, and listing answers {}.
func (f *fakeEmulator) handler() http.Handler {
	g := grpc.NewServer()
	instancepb.RegisterInstanceAdminServer(g, f)
	databasepb.RegisterDatabaseAdminServer(g, f)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isGRPC(r) {
			g.ServeHTTP(w, r)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.log(r.Method + " " + r.URL.Path)
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
		switch {
		case r.Method == http.MethodPost && len(parts) == 3 && parts[2] == "instances":
			var body struct {
				InstanceID string
				Instance   struct {
					Config      string
					DisplayName string
					NodeCount   int32
				}
			}
			json.NewDecoder(r.Body).Decode(&body)
			f.createInstance("projects/"+parts[1], body.InstanceID, &instancepb.Instance{Config: body.Instance.Config, DisplayName: body.Instance.DisplayName, NodeCount: body.Instance.NodeCount})
		case r.Method == http.MethodDelete && len(parts) == 4:
			f.deleteInstance(strings.Join(parts, "/"))
		}
		io.WriteString(w, "{}")
	})
}

// harness is a Service over a fake emulator.
type harness struct {
	t    *testing.T
	fake *fakeEmulator
	rt   *containerstest.Runtime
	svc  *Service
	srv  *httptest.Server
	conn *grpc.ClientConn
}

// open starts a service on dir whose emulator is fake (a new one, empty, as
// after a restart, when nil).
func open(t *testing.T, dir string, fake *fakeEmulator) *harness {
	t.Helper()
	if fake == nil {
		fake = newFake()
	}
	rt := containerstest.New()
	rt.Handler = func(containers.Container) http.Handler { return fake.handler() }
	svc, err := Open(dir, Options{Runtime: rt, Now: func() time.Time { return testNow }})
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
	conn, err := grpc.NewClient(strings.TrimPrefix(srv.URL, "http://"), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	hs := &harness{t: t, fake: fake, rt: rt, svc: svc, srv: srv, conn: conn}
	t.Cleanup(hs.close)
	return hs
}

func (h *harness) close() {
	h.conn.Close()
	h.svc.Close()
	h.srv.Close()
}

// ctx is a client library's context for a call on name: it says which
// resource the call is for, as the generated clients do.
func ctxFor(name string) context.Context {
	return metadata.AppendToOutgoingContext(context.Background(), "x-goog-request-params", "parent="+url.QueryEscape(name))
}

// do makes a REST call and returns its status and body.
func (h *harness) do(method, path, body string) (int, string) {
	h.t.Helper()
	req, _ := http.NewRequest(method, h.srv.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// createInstanceAndDB creates an instance and a database with DDL through
// the gRPC admin API.
func (h *harness) createInstanceAndDB() {
	h.t.Helper()
	ia := instancepb.NewInstanceAdminClient(h.conn)
	if _, err := ia.CreateInstance(ctxFor("projects/my-project"), &instancepb.CreateInstanceRequest{
		Parent: "projects/my-project", InstanceId: "main",
		Instance: &instancepb.Instance{Config: "projects/my-project/instanceConfigs/regional-europe-west1", DisplayName: "Main", NodeCount: 2},
	}); err != nil {
		h.t.Fatal(err)
	}
	da := databasepb.NewDatabaseAdminClient(h.conn)
	if _, err := da.CreateDatabase(ctxFor("projects/my-project/instances/main"), &databasepb.CreateDatabaseRequest{
		Parent: "projects/my-project/instances/main", CreateStatement: "CREATE DATABASE `shop`",
		ExtraStatements: []string{"CREATE TABLE orders (id INT64) PRIMARY KEY (id)"},
	}); err != nil {
		h.t.Fatal(err)
	}
	if _, err := da.UpdateDatabaseDdl(ctxFor("projects/my-project/instances/main/databases/shop"), &databasepb.UpdateDatabaseDdlRequest{
		Database: "projects/my-project/instances/main/databases/shop", Statements: []string{"CREATE TABLE items (id INT64) PRIMARY KEY (id)"},
	}); err != nil {
		h.t.Fatal(err)
	}
}

func TestAdminWritesAreRecordedAndRestored(t *testing.T) {
	dir := t.TempDir()
	h := open(t, dir, nil)
	h.createInstanceAndDB()

	sums, err := h.svc.Summaries("my-project")
	want := []InstanceSummary{{ID: "main", Config: "regional-europe-west1", Capacity: "2 nodes",
		Databases: []DatabaseSummary{{ID: "shop", Dialect: "GoogleSQL", Tables: 2}}}}
	if err != nil || !equal(sums, want) {
		t.Fatalf("recorded: %+v %v\nwant %+v", sums, err, want)
	}

	// A restart: the emulator is new and empty, and gets them back, in the
	// order that works (instance, database, then its DDL).
	h.close()
	h2 := open(t, dir, nil)
	if code, body := h2.do("GET", "/v1/projects/my-project/instances", ""); code != 200 {
		t.Fatalf("first request: %d %s", code, body)
	}
	f := h2.fake
	f.mu.Lock()
	defer f.mu.Unlock()
	inst := f.instances["projects/my-project/instances/main"]
	if inst == nil || inst.DisplayName != "Main" || inst.NodeCount != 2 || inst.Config != "projects/my-project/instanceConfigs/regional-europe-west1" {
		t.Errorf("restored instance: %v", inst)
	}
	if got := f.ddl["projects/my-project/instances/main/databases/shop"]; len(got) != 2 {
		t.Errorf("restored DDL: %v", got)
	}
	var admin []string
	for _, c := range f.calls {
		if !strings.Contains(c, " ") { // not a REST call
			admin = append(admin, c)
		}
	}
	if got := strings.Join(admin, ","); !strings.HasPrefix(got, "CreateInstance,CreateDatabase,UpdateDatabaseDdl") {
		t.Errorf("restore calls: %s", got)
	}
}

func equal(a, b []InstanceSummary) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func TestRESTWritesAreRecorded(t *testing.T) {
	h := open(t, t.TempDir(), nil)
	if code, body := h.do("POST", "/v1/projects/my-project/instances", `{"instanceId":"rest","instance":{"config":"regional-europe-west1","displayName":"R","nodeCount":1}}`); code != 200 {
		t.Fatalf("create: %d %s", code, body)
	}
	if sums, _ := h.svc.Summaries("my-project"); len(sums) != 1 || sums[0].ID != "rest" {
		t.Errorf("recorded after a REST create: %+v", sums)
	}
	if code, body := h.do("DELETE", "/v1/projects/my-project/instances/rest", ""); code != 200 {
		t.Fatalf("delete: %d %s", code, body)
	}
	if sums, _ := h.svc.Summaries("my-project"); len(sums) != 0 {
		t.Errorf("recorded after a REST delete: %+v", sums)
	}
}

// Reads and data calls leave the record alone.
func TestReadsAreNotRecorded(t *testing.T) {
	h := open(t, t.TempDir(), nil)
	h.createInstanceAndDB()
	before := h.fake.called("ListInstances")
	h.do("GET", "/v1/projects/my-project/instances", "")
	h.do("POST", "/v1/projects/my-project/instances/main/databases/shop/sessions:batchCreate", "{}")
	if _, err := instancepb.NewInstanceAdminClient(h.conn).GetInstance(ctxFor("projects/my-project/instances/main"), &instancepb.GetInstanceRequest{Name: "projects/my-project/instances/main"}); err != nil {
		t.Fatal(err)
	}
	if got := h.fake.called("ListInstances"); got != before {
		t.Errorf("ListInstances calls: %d before, %d after reads", before, got)
	}
}

func TestIAMPolicies(t *testing.T) {
	dir := t.TempDir()
	h := open(t, dir, nil)
	h.createInstanceAndDB()
	const db = "/v1/projects/my-project/instances/main/databases/shop"
	const inst = "/v1/projects/my-project/instances/main"

	code, body := h.do("POST", db+":getIamPolicy", `{"options":{"requestedPolicyVersion":3}}`)
	var p struct {
		Etag     string
		Bindings []struct{ Role string }
	}
	json.Unmarshal([]byte(body), &p)
	if code != 200 || len(p.Bindings) != 0 || p.Etag == "" {
		t.Fatalf("new database's policy: %d %s", code, body)
	}

	set := `{"policy":{"etag":"` + p.Etag + `","bindings":[{"role":"roles/spanner.databaseUser","members":["user:a@example.com"]}]}}`
	if code, body := h.do("POST", db+":setIamPolicy", set); code != 200 || !strings.Contains(body, "roles/spanner.databaseUser") {
		t.Fatalf("set: %d %s", code, body)
	}
	// The same etag again is stale.
	if code, body := h.do("POST", db+":setIamPolicy", set); code != 409 {
		t.Errorf("stale etag: %d %s", code, body)
	}
	// The instance's policy is its own.
	if _, body := h.do("POST", inst+":getIamPolicy", "{}"); strings.Contains(body, "databaseUser") {
		t.Errorf("instance policy: %s", body)
	}
	if code, body := h.do("POST", inst+":testIamPermissions", `{"permissions":["spanner.databases.select"]}`); code != 200 || !strings.Contains(body, "spanner.databases.select") {
		t.Errorf("testIamPermissions: %d %s", code, body)
	}
	if code, body := h.do("POST", "/v1/projects/my-project/instances/none:getIamPolicy", "{}"); code != 404 {
		t.Errorf("missing instance: %d %s", code, body)
	}
	if code, body := h.do("POST", inst+"/databases/none:getIamPolicy", "{}"); code != 404 {
		t.Errorf("missing database: %d %s", code, body)
	}

	// The policy survives a restart, and goes when the database does.
	h.close()
	h = open(t, dir, nil)
	if _, body := h.do("POST", db+":getIamPolicy", "{}"); !strings.Contains(body, "databaseUser") {
		t.Errorf("policy after a restart: %s", body)
	}
	if code, body := h.do("DELETE", inst, ""); code != 200 {
		t.Fatalf("delete: %d %s", code, body)
	}
	h.createInstanceAndDB()
	if _, body := h.do("POST", db+":getIamPolicy", "{}"); strings.Contains(body, "databaseUser") {
		t.Errorf("policy of a new database with the old name: %s", body)
	}
}

// Without a container runtime, or when the image can't be pulled, each
// call says why.
func TestUnavailable(t *testing.T) {
	rt := containerstest.New()
	rt.Missing = map[string]bool{DefaultImage: true}
	svc, err := Open(t.TempDir(), Options{Runtime: rt})
	if err != nil {
		t.Fatal(err)
	}
	h, _ := svc.Handler()
	srv := httptest.NewUnstartedServer(h)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	defer srv.Close()
	defer svc.Close()

	res, err := http.Get(srv.URL + "/v1/projects/my-project/instances")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 503 || !strings.Contains(string(body), "couldn't be pulled") || !strings.Contains(string(body), "UNAVAILABLE") {
		t.Errorf("REST: %d %s", res.StatusCode, body)
	}
	conn, err := grpc.NewClient(strings.TrimPrefix(srv.URL, "http://"), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, err = instancepb.NewInstanceAdminClient(conn).GetInstance(context.Background(), &instancepb.GetInstanceRequest{Name: "projects/p/instances/i"})
	if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "couldn't be pulled") {
		t.Errorf("gRPC: %v", err)
	}
}

// When what was recorded can't be created again, Spanner says so instead of
// starting empty, which would record the loss.
func TestRestoreFailureBlocksStart(t *testing.T) {
	dir := t.TempDir()
	h := open(t, dir, nil)
	h.createInstanceAndDB()
	h.close()

	fake := newFake()
	fake.failCreateInstance = true
	h = open(t, dir, fake)
	code, body := h.do("GET", "/v1/projects/my-project/instances", "")
	if code != 503 || !strings.Contains(body, "restore the Spanner instances of my-project") || !strings.Contains(body, "bad instance") {
		t.Errorf("start with a failing restore: %d %s", code, body)
	}
	h.close()
	h = open(t, dir, nil)
	if sums, _ := h.svc.Summaries("my-project"); len(sums) != 1 {
		t.Errorf("the record after a failed start: %+v", sums)
	}
}

func TestRequestClassification(t *testing.T) {
	grpcReq := func(path string, params ...string) *http.Request {
		r := httptest.NewRequest("POST", path, nil)
		r.ProtoMajor = 2
		r.Header.Set("Content-Type", "application/grpc")
		r.Header.Set("x-goog-request-params", strings.Join(params, "&"))
		return r
	}
	restReq := func(method, path string) *http.Request { return httptest.NewRequest(method, path, nil) }

	for _, c := range []struct {
		name  string
		req   *http.Request
		write bool
		proj  string
	}{
		{"gRPC create instance", grpcReq("/google.spanner.admin.instance.v1.InstanceAdmin/CreateInstance", "parent=projects%2Fproj-one"), true, "proj-one"},
		{"gRPC update ddl", grpcReq("/google.spanner.admin.database.v1.DatabaseAdmin/UpdateDatabaseDdl", "database=projects%2Fproj-two%2Finstances%2Fi%2Fdatabases%2Fd"), true, "proj-two"},
		{"gRPC update instance", grpcReq("/google.spanner.admin.instance.v1.InstanceAdmin/UpdateInstance", "instance.name=projects%2Fproj-three%2Finstances%2Fi"), true, "proj-three"},
		{"gRPC get instance", grpcReq("/google.spanner.admin.instance.v1.InstanceAdmin/GetInstance", "name=projects%2Fproj-one%2Finstances%2Fi"), false, "proj-one"},
		{"gRPC list databases", grpcReq("/google.spanner.admin.database.v1.DatabaseAdmin/ListDatabases", "parent=projects%2Fproj-one"), false, "proj-one"},
		{"gRPC commit", grpcReq("/google.spanner.v1.Spanner/Commit", "session=projects%2Fproj-one%2Finstances%2Fi%2Fdatabases%2Fd%2Fsessions%2Fs"), false, "proj-one"},
		{"gRPC without parameters", grpcReq("/google.spanner.admin.instance.v1.InstanceAdmin/DeleteInstance"), true, ""},
		{"REST create instance", restReq("POST", "/v1/projects/proj-one/instances"), true, "proj-one"},
		{"REST patch ddl", restReq("PATCH", "/v1/projects/proj-one/instances/i/databases/d/ddl"), true, "proj-one"},
		{"REST delete database", restReq("DELETE", "/v1/projects/proj-one/instances/i/databases/d"), true, "proj-one"},
		{"REST get", restReq("GET", "/v1/projects/proj-one/instances/i"), false, "proj-one"},
		{"REST commit", restReq("POST", "/v1/projects/proj-one/instances/i/databases/d/sessions/s:commit"), false, "proj-one"},
		{"REST create session", restReq("POST", "/v1/projects/proj-one/instances/i/databases/d/sessions"), false, "proj-one"},
	} {
		if got := isAdminWrite(c.req); got != c.write {
			t.Errorf("%s: isAdminWrite %v, want %v", c.name, got, c.write)
		}
		if got := requestProject(c.req); got != c.proj {
			t.Errorf("%s: project %q, want %q", c.name, got, c.proj)
		}
	}

	for path, want := range map[string]bool{
		"/v1/projects/p/instances/i:getIamPolicy":                   true,
		"/v1/projects/p/instances/i/databases/d:setIamPolicy":       true,
		"/v1/projects/p/instances/i/databases/d:testIamPermissions": true,
		"/v1/projects/p/instances/i/backups/b:getIamPolicy":         false,
		"/v1/projects/p/instances/i:getIamPolicyX":                  false,
		"/v1/projects/p/instances/i/databases/d/ddl":                false,
		"/v1/projects/p/instances/i/databases/d/sessions/s:commit":  false,
		"/projects/p/instances/i:getIamPolicy":                      false,
	} {
		if got := isIAMPath(path); got != want {
			t.Errorf("isIAMPath(%s) = %v", path, got)
		}
	}

	if parent, id, _ := splitName("projects/p/instances/i/databases/d"); parent != "projects/p/instances/i" || id != "d" {
		t.Errorf("splitName: %s %s", parent, id)
	}
	if parent, id, _ := splitName("projects/p/instances/i"); parent != "projects/p" || id != "i" {
		t.Errorf("splitName: %s %s", parent, id)
	}
}
