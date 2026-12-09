package firestore

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	client "cloud.google.com/go/firestore"
	admin "cloud.google.com/go/firestore/apiv1/admin"
	"cloud.google.com/go/firestore/apiv1/admin/adminpb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/storage"
)

func TestDockerAdminData(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	dir := t.TempDir()
	store, err := storage.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const project = "my-project"
	if err := store.EnsureBucket(project, "firestore-exports", "EU"); err != nil {
		t.Fatal(err)
	}
	var clock atomic.Int64
	clock.Store(time.Date(2026, 2, 2, 10, 0, 0, 0, time.UTC).UnixNano())
	tokens := iamcheck.NewTokens(nil, nil)
	start := func() (*Service, *httptest.Server) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		_, port, _ := net.SplitHostPort(ln.Addr().String())
		s, err := Open(dir, Options{Runtime: &containers.Docker{}, Storage: store, ExportDelay: time.Hour,
			EventsHost: "host.docker.internal:" + port, Tokens: tokens,
			Now: func() time.Time { return time.Unix(0, clock.Load()) }})
		if err != nil {
			t.Fatal(err)
		}
		h, err := s.Handler()
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewUnstartedServer(h)
		_ = srv.Listener.Close()
		srv.Listener = ln
		srv.Config.Protocols = new(http.Protocols)
		srv.Config.Protocols.SetHTTP1(true)
		srv.Config.Protocols.SetUnencryptedHTTP2(true)
		srv.Start()
		t.Setenv("FIRESTORE_EMULATOR_HOST", strings.TrimPrefix(srv.URL, "http://"))

		return s, srv
	}
	s, srv := start()
	defer func() { srv.Close(); s.Close() }()
	a, err := admin.NewFirestoreAdminClient(ctx, option.WithEndpoint(srv.Listener.Addr().String()),
		option.WithoutAuthentication(), option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	const parent = "projects/" + project
	const source = parent + "/databases/orders-db"
	const destination = parent + "/databases/imported-db"
	for _, id := range []string{"orders-db", "imported-db"} {
		op, err := a.CreateDatabase(ctx, &adminpb.CreateDatabaseRequest{
			Parent: parent, DatabaseId: id, Database: &adminpb.Database{LocationId: "eur3"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := op.Wait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	dbClient := func(id string) *client.Client {
		c, err := client.NewClientWithDatabase(ctx, project, id)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	c := dbClient("orders-db")
	for _, name := range []string{"orders/a", "private/a"} {
		if _, err := c.Doc(name).Set(ctx, map[string]any{"status": "open", "total": int64(9)}); err != nil {
			t.Fatal(err)
		}
	}
	query := c.Collection("orders").Where("status", "==", "open").OrderBy("total", client.Desc)
	if _, err := query.Documents(ctx).GetAll(); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "create_composite=") {
		t.Fatalf("query without index: %v", err)
	}
	const group = source + "/collectionGroups/orders"
	o, err := a.UpdateField(ctx, &adminpb.UpdateFieldRequest{Field: &adminpb.Field{
		Name: group + "/fields/status", IndexConfig: &adminpb.Field_IndexConfig{},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	singleField := c.Collection("orders").Where("status", "==", "open")
	if _, err := singleField.Documents(ctx).GetAll(); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("query using an exempt single field: %v", err)
	}
	iop, err := a.CreateIndex(ctx, &adminpb.CreateIndexRequest{Parent: group, Index: &adminpb.Index{
		Fields: []*indexField{orderedField("status", false), orderedField("total", true)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := query.Documents(ctx).GetAll(); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("query with building index: %v", err)
	}
	clock.Add(int64(indexBuildTime))
	if err := s.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := iop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if rows, err := query.Documents(ctx).GetAll(); err != nil || len(rows) != 1 {
		t.Fatalf("query with ready index: got %d rows, %v", len(rows), err)
	}
	exp, err := a.ExportDocuments(ctx, &adminpb.ExportDocumentsRequest{
		Name: source, CollectionIds: []string{"orders"}, OutputUriPrefix: "gs://firestore-exports/test-export",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	out, err := exp.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	imp, err := a.ImportDocuments(ctx, &adminpb.ImportDocumentsRequest{Name: destination, InputUriPrefix: out.GetOutputUriPrefix()})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if err := imp.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	imported := dbClient("imported-db")
	if _, err := imported.Doc("orders/a").Get(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := imported.Doc("private/a").Get(ctx); status.Code(err) != codes.NotFound {
		t.Fatalf("collection outside export: %v", err)
	}
	daily, err := a.CreateBackupSchedule(ctx, &adminpb.CreateBackupScheduleRequest{Parent: source, BackupSchedule: &adminpb.BackupSchedule{
		Retention:  durationpb.New(48 * time.Hour),
		Recurrence: &adminpb.BackupSchedule_DailyRecurrence{DailyRecurrence: &adminpb.DailyRecurrence{}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	clock.Add(int64(24 * time.Hour))
	if err := s.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	loc := parent + "/locations/eur3"
	backups, err := a.ListBackups(ctx, &adminpb.ListBackupsRequest{Parent: loc})
	if err != nil || len(backups.GetBackups()) != 1 {
		t.Fatalf("backups: %v %v", backups, err)
	}
	rop, err := a.RestoreDatabase(ctx, &adminpb.RestoreDatabaseRequest{Parent: loc, DatabaseId: "restored-db", Backup: backups.GetBackups()[0].GetName()})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := rop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	restored := dbClient("restored-db")
	if _, err := restored.Doc("private/a").Get(ctx); err != nil {
		t.Fatal(err)
	}
	rows, err := restored.Collection("orders").Where("status", "==", "open").OrderBy("total", client.Desc).Documents(ctx).GetAll()
	if err != nil || len(rows) != 1 {
		t.Fatalf("restored index: got %d rows, %v", len(rows), err)
	}
	if _, err := restored.Collection("orders").Where("status", "==", "open").Documents(ctx).GetAll(); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("restored field exemption: %v", err)
	}
	if err := a.DeleteBackupSchedule(ctx, &adminpb.DeleteBackupScheduleRequest{Name: daily.GetName()}); err != nil {
		t.Fatal(err)
	}
	clock.Add(int64(49 * time.Hour))
	if err := s.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := a.GetBackup(ctx, &adminpb.GetBackupRequest{Name: backups.GetBackups()[0].GetName()}); status.Code(err) != codes.NotFound {
		t.Fatalf("expired backup: %v", err)
	}
	received := make(chan http.Header, 1)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header.Clone()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()
	if err := s.SetTrigger(project, "named-auth", Trigger{
		EventType: "google.cloud.firestore.document.v1.written.withAuthContext", Database: "orders-db",
		Document: "auth/probe", Target: target.URL,
	}); err != nil {
		t.Fatal(err)
	}
	const email = "worker@my-project.iam.gserviceaccount.com"
	accessToken, _, err := tokens.Issue(email, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	write, err := http.NewRequestWithContext(ctx, http.MethodPatch, srv.URL+"/v1/"+source+"/documents/auth/probe",
		strings.NewReader(`{"fields":{"ok":{"booleanValue":true}}}`))
	if err != nil {
		t.Fatal(err)
	}
	write.Header.Set("Authorization", "Bearer "+accessToken)
	write.Header.Set("Content-Type", "application/json")
	wrote, err := srv.Client().Do(write)
	if err != nil {
		t.Fatal(err)
	}
	wrote.Body.Close()
	if wrote.StatusCode != http.StatusOK {
		t.Fatalf("authenticated write: %d", wrote.StatusCode)
	}
	expectIdentity := func() {
		t.Helper()
		select {
		case ev := <-received:
			if ev.Get("Ce-Authtype") != "service_account" || ev.Get("Ce-Authid") != email || ev.Get("Ce-Database") != "orders-db" {
				t.Fatalf("authenticated named database event: %v", ev)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("named database trigger did not fire")
		}
	}
	expectIdentity()
	remove, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/"+source+"/documents:commit",
		strings.NewReader(`{"writes":[{"delete":"`+source+`/documents/auth/probe"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	remove.Header.Set("Authorization", "Bearer "+accessToken)
	remove.Header.Set("Content-Type", "application/json")
	deleted, err := srv.Client().Do(remove)
	if err != nil {
		t.Fatal(err)
	}
	if deleted.StatusCode != http.StatusOK {
		t.Fatalf("authenticated commit: %d", deleted.StatusCode)
	}
	deleted.Body.Close()
	expectIdentity()
	const deny = `{"rules":{"files":[{"name":"firestore.rules","content":"service cloud.firestore { match /databases/{database}/documents { match /{document=**} { allow read, write: if false; } } }"}]}}`
	r, err := http.NewRequestWithContext(ctx, http.MethodPut, srv.URL+"/emulator/v1/"+source+":securityRules", bytes.NewBufferString(deny))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	res, err := srv.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("apply rules: %d", res.StatusCode)
	}
	const rulesAPI = "/firebaserules/v1/" + parent
	firebase := func(path, data string) []byte {
		t.Helper()
		res, err := srv.Client().Post(srv.URL+rulesAPI+path, "application/json", strings.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("Firebase rules POST %s: %d %s %v", path, res.StatusCode, body, err)
		}
		return body
	}
	set := firebase("/rulesets", strings.Replace(deny, `"rules":`, `"source":`, 1))
	var rules rulesetRecord
	if err := json.Unmarshal(set, &rules); err != nil {
		t.Fatal(err)
	}
	firebase("/releases", `{"name":"`+parent+`/releases/cloud.firestore/imported-db","rulesetName":"`+rules.Name+`"}`)
	checkDenied := func(srv *httptest.Server, database string) {
		t.Helper()
		res, err := srv.Client().Get(srv.URL + "/v1/" + database + "/documents/orders/a")
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusForbidden {
			t.Fatalf("read with deny rules: %d", res.StatusCode)
		}
	}
	checkDenied(srv, source)
	checkDenied(srv, destination)
	srv.Close()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, srv = start()
	checkDenied(srv, source)
	checkDenied(srv, destination)
}
