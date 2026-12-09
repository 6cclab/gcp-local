package firestore

// These tests run the service with a fake emulator, served by the fake
// container runtime: it answers the emulator's own API (export, import,
// triggers, clearing data) and a small part of Firestore's gRPC API, enough
// for the real client library to pass through the proxy. The real emulator
// is tested by docker_test.go with STACKYARD_DOCKER_TESTS=1.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	firestore "cloud.google.com/go/firestore"
	admin "cloud.google.com/go/firestore/apiv1/admin"
	"cloud.google.com/go/firestore/apiv1/admin/adminpb"
	"cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

// fakeEmulator records what gcp-local asks of the emulator.
type fakeEmulator struct {
	mu       sync.Mutex
	docs     map[string]*firestorepb.Document
	imports  []string // export metadata paths, in the container
	triggers map[string]map[string]any
	cleared  []string
	deleted  []string // documents deleted through the REST API
	noMount  bool     // act as if Docker didn't share the state directory
	firestorepb.UnimplementedFirestoreServer
}

func newFakeEmulator() *fakeEmulator {
	return &fakeEmulator{docs: map[string]*firestorepb.Document{}, triggers: map[string]map[string]any{}}
}

func (f *fakeEmulator) Commit(_ context.Context, r *firestorepb.CommitRequest) (*firestorepb.CommitResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	res := &firestorepb.CommitResponse{CommitTime: timestamppb.Now()}
	for _, w := range r.Writes {
		if d := w.GetUpdate(); d != nil {
			d = proto.Clone(d).(*firestorepb.Document)
			d.CreateTime, d.UpdateTime = res.CommitTime, res.CommitTime
			f.docs[d.Name] = d
		}
		res.WriteResults = append(res.WriteResults, &firestorepb.WriteResult{UpdateTime: res.CommitTime})
	}
	return res, nil
}

func (f *fakeEmulator) BatchGetDocuments(r *firestorepb.BatchGetDocumentsRequest, stream firestorepb.Firestore_BatchGetDocumentsServer) error {
	for _, name := range r.Documents {
		f.mu.Lock()
		d := f.docs[name]
		f.mu.Unlock()
		res := &firestorepb.BatchGetDocumentsResponse{ReadTime: timestamppb.Now()}
		if d != nil {
			res.Result = &firestorepb.BatchGetDocumentsResponse_Found{Found: d}
		} else {
			res.Result = &firestorepb.BatchGetDocumentsResponse_Missing{Missing: name}
		}
		if err := stream.Send(res); err != nil {
			return err
		}
	}
	return nil
}

// handler serves one fake emulator container.
func (f *fakeEmulator) handler(c containers.Container) http.Handler {
	hostState := ""
	for host, inside := range c.Mounts {
		if inside == stateMount {
			hostState = host
		}
	}
	g := grpc.NewServer()
	firestorepb.RegisterFirestoreServer(g, f)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			g.ServeHTTP(w, r)
			return
		}
		if r.ProtoMajor == 2 {
			// As the emulator: its REST API takes JSON over HTTP/1.1 only.
			http.Error(w, "Content-Type 'application/json' is not supported", http.StatusUnsupportedMediaType)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		path := r.URL.Path
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case path == "/" && r.Method == http.MethodGet:
			io.WriteString(w, "Ok")
		case r.Method == http.MethodGet && strings.Contains(path, "/documents/"):
			d := f.docs[strings.TrimPrefix(path, "/v1/")]
			if d == nil {
				http.Error(w, `{"error":{"code":404}}`, http.StatusNotFound)
				return
			}
			io.WriteString(w, `{"name":"`+d.Name+`"}`)
		case strings.HasSuffix(path, ":export"):
			dir, _ := body["export_directory"].(string)
			name, _ := body["export_name"].(string)
			if f.noMount {
				return // written inside the container only
			}
			out := filepath.Join(hostState, strings.TrimPrefix(dir, stateMount), name)
			os.MkdirAll(out, 0o755)
			os.WriteFile(filepath.Join(out, name+".overall_export_metadata"), []byte(body["database"].(string)), 0o644)
			io.WriteString(w, "{}")
		case strings.HasSuffix(path, ":import"):
			f.imports = append(f.imports, body["export_directory"].(string))
			io.WriteString(w, "{}")
		case strings.HasSuffix(path, "/eventarcTrigger"):
			f.triggers[r.URL.Query().Get("eventarcTriggerId")] = body
			io.WriteString(w, "{}")
		case strings.HasSuffix(path, "/documents:runQuery"):
			f.runQuery(w, body)
		case r.Method == http.MethodDelete && strings.Contains(path, "/documents/"):
			name := strings.TrimPrefix(path, "/v1/")
			delete(f.docs, name)
			f.deleted = append(f.deleted, name)
			io.WriteString(w, "{}")
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "/emulator/v1/"):
			f.cleared = append(f.cleared, strings.TrimSuffix(strings.TrimPrefix(path, "/emulator/v1/"), "/documents"))
			io.WriteString(w, "{}")
		default:
			http.Error(w, "not faked: "+r.Method+" "+path, http.StatusNotImplemented)
		}
	})
}

// runQuery answers the one query the TTL sweep asks: documents of a collection
// group whose field is a timestamp at or before a bound. A query with no
// match answers one row with only a read time, as the emulator does.
func (f *fakeEmulator) runQuery(w http.ResponseWriter, body map[string]any) {
	q := body["structuredQuery"].(map[string]any)
	group := q["from"].([]any)[0].(map[string]any)["collectionId"].(string)
	filter := q["where"].(map[string]any)["fieldFilter"].(map[string]any)
	field := filter["field"].(map[string]any)["fieldPath"].(string)
	if filter["op"] != "LESS_THAN_OR_EQUAL" {
		panic(fmt.Sprintf("the TTL sweep asked for %v, not LESS_THAN_OR_EQUAL", filter["op"]))
	}
	bound, _ := time.Parse(time.RFC3339Nano, filter["value"].(map[string]any)["timestampValue"].(string))
	rows := []map[string]any{}
	for name, d := range f.docs {
		parts := strings.Split(name, "/")
		ts := d.Fields[field].GetTimestampValue()
		if parts[len(parts)-2] == group && ts != nil && !ts.AsTime().After(bound) {
			rows = append(rows, map[string]any{"document": map[string]any{"name": name}})
		}
	}
	if len(rows) == 0 {
		rows = append(rows, map[string]any{"readTime": "2026-12-04T00:00:00Z"})
	}
	json.NewEncoder(w).Encode(rows)
}

type env struct {
	t   *testing.T
	dir string
	svc *Service
	emu *fakeEmulator
	rt  *containerstest.Runtime
	srv *httptest.Server
	// waits are the retry delays the service asked for.
	waits *waitLog
}

// open starts the service on dir with a fresh fake emulator (an emulator
// keeps nothing across restarts).
func open(t *testing.T, dir string, edit ...func(*fakeEmulator)) *env {
	t.Helper()
	return openWith(t, dir, nil, edit...)
}

// openWith is open with changes to the service's options.
func openWith(t *testing.T, dir string, options func(*Options), edit ...func(*fakeEmulator)) *env {
	t.Helper()
	emu := newFakeEmulator()
	for _, e := range edit {
		e(emu)
	}
	rt := containerstest.New()
	rt.Handler = emu.handler
	waits := newWaitLog()
	opts := Options{Runtime: rt, EventsHost: "host.docker.internal:9007", ExportDelay: time.Hour, TTLInterval: time.Hour, Wait: waits.wait}
	if options != nil {
		options(&opts)
	}
	svc, err := Open(dir, opts)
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
	e := &env{t, dir, svc, emu, rt, srv, waits}
	t.Cleanup(e.close)
	return e
}

func (e *env) close() {
	if e.svc != nil {
		e.svc.Close()
		e.srv.Close()
		e.svc = nil
	}
}

func (e *env) client(project string) *firestore.Client {
	e.t.Helper()
	e.t.Setenv("FIRESTORE_EMULATOR_HOST", strings.TrimPrefix(e.srv.URL, "http://"))
	c, err := firestore.NewClient(context.Background(), project)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { c.Close() })
	return c
}

func (e *env) adminClient() *admin.FirestoreAdminClient {
	e.t.Helper()
	c, err := admin.NewFirestoreAdminRESTClient(context.Background(), option.WithEndpoint(e.srv.URL), option.WithoutAuthentication())
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { c.Close() })
	return c
}

// Data written through gcp-local is exported, and loaded into the next
// emulator.
func TestProxyAndPersistence(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	e := open(t, dir)
	c := e.client("my-project")
	if _, err := c.Doc("users/alice").Set(ctx, map[string]any{"name": "Alice"}); err != nil {
		t.Fatal(err)
	}
	snap, err := c.Doc("users/alice").Get(ctx)
	if err != nil || snap.Data()["name"] != "Alice" {
		t.Fatalf("read back: %v %v", snap, err)
	}
	// REST reaches the emulator too (as Terraform's google_firestore_document).
	res, err := http.Get(e.srv.URL + "/v1/projects/my-project/databases/(default)/documents/users/alice")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(raw), "users/alice") {
		t.Errorf("REST read: %d %s", res.StatusCode, raw)
	}
	if _, err := e.client("other-project").Collection("x").Doc("y").Get(ctx); status.Code(err) != codes.NotFound {
		t.Errorf("missing document: %v", err)
	}

	// The write marked the database; the read-only project isn't.
	e.svc.exportAll(true)
	meta := e.svc.latestExport("projects/my-project/databases/(default)")
	if !strings.HasPrefix(meta, filepath.Join("projects", "my-project", "firestore", "(default)", "export-")) {
		t.Fatalf("export: %q", meta)
	}
	if e.svc.latestExport("projects/other-project/databases/(default)") != "" {
		t.Error("a read exported a database")
	}
	// A second export replaces the first.
	time.Sleep(time.Microsecond) // export names are timestamps; make the next one differ
	e.svc.exportAll(false)
	entries, _ := os.ReadDir(filepath.Join(dir, "projects", "my-project", "firestore", "(default)"))
	if len(entries) != 1 {
		t.Errorf("exports kept: %v", entries)
	}
	e.close()

	e = open(t, dir)
	if _, err := e.svc.wait(ctx); err != nil {
		t.Fatal(err)
	}
	want := stateMount + "/" + filepath.ToSlash(e.svc.latestExport("projects/my-project/databases/(default)"))
	e.emu.mu.Lock()
	imports := e.emu.imports
	e.emu.mu.Unlock()
	found := false
	for _, imp := range imports {
		found = found || imp == want
	}
	if !found {
		t.Errorf("imports after restart: %v, want %s", imports, want)
	}
}

func TestStartFailures(t *testing.T) {
	ctx := context.Background()
	// Docker didn't share the state directory: saying so beats losing data.
	e := open(t, t.TempDir(), func(f *fakeEmulator) { f.noMount = true })
	if _, err := e.svc.wait(ctx); err == nil || !strings.Contains(err.Error(), "file sharing") {
		t.Errorf("unshared folder: %v", err)
	}
	res, err := http.Get(e.srv.URL + "/v1/projects/p/databases/(default)/documents/a/b")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 503 || !strings.Contains(string(body), "file sharing") {
		t.Errorf("request while broken: %d %s", res.StatusCode, body)
	}
	// The Admin API doesn't need the emulator.
	if _, err := e.adminClient().GetField(ctx, &adminpb.GetFieldRequest{Name: "projects/p-1234/databases/(default)/collectionGroups/c/fields/f"}); err != nil {
		t.Errorf("admin while broken: %v", err)
	}

	// No container runtime at all, over gRPC.
	svc, err := Open(t.TempDir(), Options{ExportDelay: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	h, _ := svc.Handler()
	srv := httptest.NewUnstartedServer(h)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	defer srv.Close()
	conn, err := grpc.NewClient(strings.TrimPrefix(srv.URL, "http://"), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, err = firestorepb.NewFirestoreClient(conn).GetDocument(ctx, &firestorepb.GetDocumentRequest{Name: "projects/p/databases/(default)/documents/a/b"})
	if status.Code(err) != codes.Unavailable || !strings.Contains(status.Convert(err).Message(), "no container runtime") {
		t.Errorf("no runtime: %v", err)
	}
}

func TestTriggersRegistered(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	e := open(t, dir)
	if _, err := e.svc.wait(ctx); err != nil {
		t.Fatal(err)
	}
	trig := Trigger{EventType: "google.cloud.firestore.document.v1.written", Database: "(default)", Document: "users/{userId}", Pattern: true}
	if err := e.svc.SetTrigger("my-project", "europe-west1-on-user-ab12", trig); err != nil {
		t.Fatal(err)
	}
	e.svc.SetTrigger("my-project", "europe-west1-gone-cd34", trig)
	e.svc.RemoveTrigger("my-project", "europe-west1-gone-cd34")
	e.emu.mu.Lock()
	got := e.emu.triggers["europe-west1-on-user-ab12"]
	e.emu.mu.Unlock()
	doc, _ := got["document"].(map[string]any)
	if got["eventType"] != trig.EventType || got["database"] != "(default)" || got["namespace"] != "(default)" ||
		doc["value"] != "users/{userId}" || doc["matchType"] != "PATH_PATTERN" {
		t.Fatalf("registered: %v", got)
	}
	e.close()

	// A new emulator gets the kept triggers, not the removed one.
	e = open(t, dir)
	e.svc.wait(ctx)
	e.emu.mu.Lock()
	defer e.emu.mu.Unlock()
	if _, ok := e.emu.triggers["europe-west1-on-user-ab12"]; !ok || len(e.emu.triggers) != 1 {
		t.Errorf("after restart: %v", e.emu.triggers)
	}
}

func TestEmulatorAuth(t *testing.T) {
	for in, want := range map[string]string{
		"":                   "",
		"Bearer gcp-local":   "Bearer owner",
		"Bearer owner":       "Bearer owner",
		"Bearer aaa.bbb.ccc": "Bearer aaa.bbb.ccc",
		"Basic dXNlcjpwYXNz": "Bearer owner",
	} {
		if got := emulatorAuth(in); got != want {
			t.Errorf("emulatorAuth(%q) = %q", in, got)
		}
	}
}

func TestRouting(t *testing.T) {
	for path, want := range map[string]bool{
		"/v1/projects/p/databases":                              true,
		"/v1/projects/p/databases/(default)":                    true,
		"/v1/projects/p/databases/(default):exportDocuments":    true,
		"/v1/projects/p/databases/d/collectionGroups/c/indexes": true,
		"/v1/projects/p/databases/d/operations/x":               true,
		"/v1/projects/p/databases/d/documents/users/a":          false,
		"/v1/projects/p/databases/d/documents:commit":           false,
		"/emulator/v1/projects/p/databases/(default)/documents": false,
		"/v1/projects/p/databases/d/documents":                  false,
		"/":                                                     false,
	} {
		if got := isAdminPath(path); got != want {
			t.Errorf("isAdminPath(%s) = %v", path, got)
		}
	}
	for _, c := range []struct {
		method, path, prefix, params string
		db                           string
		write                        bool
	}{
		{"POST", "/google.firestore.v1.Firestore/Commit", "projects/p/databases/(default)", "", "projects/p/databases/(default)", true},
		{"POST", "/google.firestore.v1.Firestore/RunQuery", "", "parent=projects%2Fp%2Fdatabases%2Fd%2Fdocuments", "projects/p/databases/d", false},
		{"GET", "/v1/projects/p/databases/d/documents/a/b", "", "", "projects/p/databases/d", false},
		{"POST", "/v1/projects/p/databases/d/documents:runQuery", "", "", "projects/p/databases/d", false},
		{"PATCH", "/v1/projects/p/databases/d/documents/a/b", "", "", "projects/p/databases/d", true},
		{"DELETE", "/emulator/v1/projects/p/databases/d/documents", "", "", "projects/p/databases/d", true},
	} {
		r := httptest.NewRequest(c.method, c.path, nil)
		if strings.HasPrefix(c.path, "/google.") {
			r.ProtoMajor = 2
			r.Header.Set("Content-Type", "application/grpc")
		}
		if c.prefix != "" {
			r.Header.Set("google-cloud-resource-prefix", c.prefix)
		}
		if c.params != "" {
			r.Header.Set("x-goog-request-params", c.params)
		}
		if db, write := requestDatabase(r); db != c.db || write != c.write {
			t.Errorf("%s %s: %s %v", c.method, c.path, db, write)
		}
	}
}

func TestAdminAPI(t *testing.T) {
	ctx := context.Background()
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	e := openWith(t, t.TempDir(), func(o *Options) { o.Now = func() time.Time { return time.Unix(0, clock.Load()) } })
	a := e.adminClient()
	const db = "projects/my-project/databases/(default)"
	if _, err := e.svc.wait(ctx); err != nil { // running, so deleting the database clears it
		t.Fatal(err)
	}

	op, err := a.CreateDatabase(ctx, &adminpb.CreateDatabaseRequest{Parent: "projects/my-project", DatabaseId: "(default)",
		Database: &adminpb.Database{LocationId: "eur3", Type: adminpb.Database_FIRESTORE_NATIVE}})
	if err != nil {
		t.Fatal(err)
	}
	d, err := op.Wait(ctx)
	if err != nil || d.Name != db || d.ConcurrencyMode != adminpb.Database_PESSIMISTIC || d.Uid == "" || d.Etag == "" ||
		d.VersionRetentionPeriod.AsDuration() != time.Hour {
		t.Fatalf("created: %v %v", d, err)
	}
	if _, err := a.CreateDatabase(ctx, &adminpb.CreateDatabaseRequest{Parent: "projects/my-project", DatabaseId: "(default)",
		Database: &adminpb.Database{LocationId: "eur3"}}); httpCode(err) != 409 {
		t.Errorf("twice: %v", err)
	}
	if _, err := a.CreateDatabase(ctx, &adminpb.CreateDatabaseRequest{Parent: "projects/my-project", DatabaseId: "Bad_ID",
		Database: &adminpb.Database{LocationId: "eur3"}}); httpCode(err) != 400 {
		t.Errorf("bad ID: %v", err)
	}

	// Delete protection blocks deletes until it's turned off.
	up, err := a.UpdateDatabase(ctx, &adminpb.UpdateDatabaseRequest{Database: &adminpb.Database{Name: db,
		DeleteProtectionState: adminpb.Database_DELETE_PROTECTION_ENABLED}})
	if err != nil {
		t.Fatal(err)
	}
	if d, err := up.Wait(ctx); err != nil || d.DeleteProtectionState != adminpb.Database_DELETE_PROTECTION_ENABLED {
		t.Fatalf("update: %v %v", d, err)
	}
	if _, err := a.DeleteDatabase(ctx, &adminpb.DeleteDatabaseRequest{Name: db}); httpCode(err) != 400 {
		t.Errorf("delete while protected: %v", err)
	}

	// Indexes end on __name__, and can't be made twice.
	group := db + "/collectionGroups/orders"
	ix := &adminpb.Index{QueryScope: adminpb.Index_COLLECTION, Fields: []*adminpb.Index_IndexField{
		{FieldPath: "status", ValueMode: &adminpb.Index_IndexField_Order_{Order: adminpb.Index_IndexField_ASCENDING}},
		{FieldPath: "total", ValueMode: &adminpb.Index_IndexField_Order_{Order: adminpb.Index_IndexField_DESCENDING}},
	}}
	iop, err := a.CreateIndex(ctx, &adminpb.CreateIndexRequest{Parent: group, Index: ix})
	if err != nil {
		t.Fatal(err)
	}
	indexes, err := a.ListIndexes(ctx, &adminpb.ListIndexesRequest{Parent: group}).Next()
	if err != nil || indexes.GetState() != adminpb.Index_CREATING {
		t.Fatalf("creating index: %v %v", indexes, err)
	}
	clock.Add(int64(indexBuildTime))
	if err := e.svc.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	idx, err := iop.Wait(ctx)
	if err != nil || idx.State != adminpb.Index_READY || len(idx.Fields) != 3 || idx.Fields[2].FieldPath != "__name__" ||
		idx.Fields[2].GetOrder() != adminpb.Index_IndexField_DESCENDING || !strings.HasPrefix(idx.Name, group+"/indexes/") {
		t.Fatalf("index: %v %v", idx, err)
	}
	if _, err := a.CreateIndex(ctx, &adminpb.CreateIndexRequest{Parent: group, Index: ix}); httpCode(err) != 409 {
		t.Errorf("same index twice: %v", err)
	}
	if got, err := a.GetIndex(ctx, &adminpb.GetIndexRequest{Name: idx.Name}); err != nil || !proto.Equal(got, idx) {
		t.Errorf("get index: %v %v", got, err)
	}

	// A field has the default settings until it gets its own.
	field := group + "/fields/expiresAt"
	if f, err := a.GetField(ctx, &adminpb.GetFieldRequest{Name: field}); err != nil || !f.IndexConfig.UsesAncestorConfig || f.TtlConfig != nil {
		t.Errorf("default field: %v %v", f, err)
	}
	fop, err := a.UpdateField(ctx, &adminpb.UpdateFieldRequest{Field: &adminpb.Field{Name: field, TtlConfig: &adminpb.Field_TtlConfig{}}})
	if err != nil {
		t.Fatal(err)
	}
	if f, err := fop.Wait(ctx); err != nil || f.TtlConfig.GetState() != adminpb.Field_TtlConfig_ACTIVE {
		t.Errorf("TTL: %v %v", f, err)
	}

	// Deleting the database clears its documents in the emulator.
	a.UpdateDatabase(ctx, &adminpb.UpdateDatabaseRequest{Database: &adminpb.Database{Name: db}})
	dop, err := a.DeleteDatabase(ctx, &adminpb.DeleteDatabaseRequest{Name: db})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := a.GetDatabase(ctx, &adminpb.GetDatabaseRequest{Name: db}); httpCode(err) != 404 {
		t.Errorf("after delete: %v", err)
	}
	if _, err := a.GetIndex(ctx, &adminpb.GetIndexRequest{Name: idx.Name}); httpCode(err) != 404 {
		t.Errorf("index after delete: %v", err)
	}
	e.emu.mu.Lock()
	defer e.emu.mu.Unlock()
	if len(e.emu.cleared) != 1 || e.emu.cleared[0] != db {
		t.Errorf("cleared: %v", e.emu.cleared)
	}
}

// httpCode is a REST client error's HTTP status, or 0.
func httpCode(err error) int {
	var ge *googleapi.Error
	if errors.As(err, &ge) {
		return ge.Code
	}
	return 0
}

// The emulator starts with the first request for data, not before: the
// Admin API and triggers don't need it.
func TestLazyStart(t *testing.T) {
	ctx := context.Background()
	e := open(t, t.TempDir())
	if _, err := e.adminClient().ListDatabases(ctx, &adminpb.ListDatabasesRequest{Parent: "projects/my-project"}); err != nil {
		t.Fatal(err)
	}
	trig := Trigger{EventType: "google.cloud.firestore.document.v1.created", Database: "(default)", Document: "orders/{id}", Pattern: true}
	if err := e.svc.SetTrigger("my-project", "europe-west1-on-order-ab12", trig); err != nil {
		t.Fatal(err)
	}
	e.rt.Mu.Lock()
	started := len(e.rt.Started)
	e.rt.Mu.Unlock()
	if started != 0 {
		t.Fatalf("the emulator started without a data request")
	}
	if _, err := e.client("my-project").Doc("orders/1").Set(ctx, map[string]any{"n": 1}); err != nil {
		t.Fatal(err)
	}
	e.emu.mu.Lock()
	defer e.emu.mu.Unlock()
	if _, ok := e.emu.triggers["europe-west1-on-order-ab12"]; !ok {
		t.Errorf("a trigger set before the start wasn't registered: %v", e.emu.triggers)
	}
}
