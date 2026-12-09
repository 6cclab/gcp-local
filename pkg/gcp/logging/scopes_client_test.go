package logging

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/kms/apiv1/kmspb"
	golog "cloud.google.com/go/logging"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/api/iterator"
	loggingrest "google.golang.org/api/logging/v2"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/hierarchy"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
	"github.com/6cclab/stackyard/pkg/gcp/kms"
)

type projectParents map[string]string

func (p projectParents) Parent(project string) string { return p[project] }
func (p projectParents) Under(parent string) []string {
	var projects []string
	for project, resource := range p {
		if resource == parent {
			projects = append(projects, project)
		}
	}
	return projects
}

func (e *env) createBucket(parent, id string, config *loggingpb.LogBucket) *loggingpb.LogBucket {
	e.t.Helper()
	b, err := e.config.CreateBucket(e.ctx, &loggingpb.CreateBucketRequest{Parent: parent + "/locations/global", BucketId: id, Bucket: config})
	if err != nil {
		e.t.Fatal(err)
	}
	return b
}

func (e *env) createSink(parent, id, destination, filter string, children, unique bool) *loggingpb.LogSink {
	e.t.Helper()
	sink, err := e.config.CreateSink(e.ctx, &loggingpb.CreateSinkRequest{Parent: parent, UniqueWriterIdentity: unique,
		Sink: &loggingpb.LogSink{Name: id, Destination: destination, Filter: filter, IncludeChildren: children}})
	if err != nil {
		e.t.Fatal(err)
	}
	return sink
}

func (e *env) wantEntries(resource, filter, want string) {
	e.t.Helper()
	entries := e.readEntries(resource, filter)
	var got []string
	for _, entry := range entries {
		got = append(got, entry.GetTextPayload())
	}
	if strings.Join(got, ",") != want {
		e.t.Errorf("%s entries = %q, want %q", resource, strings.Join(got, ","), want)
	}
}

func (e *env) readEntries(resource, filter string) []*loggingpb.LogEntry {
	e.t.Helper()
	it := e.rest.ListLogEntries(e.ctx, &loggingpb.ListLogEntriesRequest{ResourceNames: []string{resource}, Filter: filter})
	var entries []*loggingpb.LogEntry
	for {
		entry, err := it.Next()
		if err == iterator.Done {
			return entries
		}
		if err != nil {
			e.t.Fatal(err)
		}
		entries = append(entries, entry)
	}
}

func TestClientAggregatedAndInterceptingSinks(t *testing.T) {
	e := newEnv(t)
	organization := "organizations/1234"
	hier := hierarchy.Open(hierarchy.Options{StateDir: e.svc.stateDir, Organization: gcplocal.OrganizationConfig{ID: "1234", DisplayName: "example.com"}, Now: e.clock.now})
	t.Cleanup(func() { hier.Close() })
	folder, err := hier.CreateFolder(organization, "Services")
	if err != nil {
		t.Fatal(err)
	}
	hier.SetProjects(projectParents{project: folder.Name, "other-project": organization})
	e.svc.SetRouting(hier.Ancestors, nil)
	// The REST discovery client exposes interceptChildren. The protobuf client
	// used for the other methods does not have that field.
	api, restErr := loggingrest.NewService(e.ctx, option.WithEndpoint(e.url), option.WithoutAuthentication())
	if restErr != nil {
		t.Fatal(restErr)
	}
	archive := e.createBucket(organization, "archive", nil)
	e.createSink(organization, "all-projects", "logging.googleapis.com/"+archive.Name, `log_id("app")`, true, false)
	e.createSink("projects/"+project, "custom", "logging.googleapis.com/"+e.createBucket("projects/"+project, "custom", nil).Name, `log_id("app")`, false, false)

	interceptor, restErr := api.Folders.Sinks.Create(folder.Name, &loggingrest.LogSink{
		Name: "intercept", Destination: "logging.googleapis.com/projects/intercept-dest",
		IncludeChildren: true, InterceptChildren: true, Filter: `severity>=ERROR`,
	}).Do()
	if restErr != nil || !interceptor.InterceptChildren {
		t.Fatalf("intercept sink: %v, %v", interceptor, restErr)
	}
	interceptor, restErr = api.Folders.Sinks.Get(folder.Name + "/sinks/intercept").Do()
	if restErr != nil || !interceptor.InterceptChildren {
		t.Fatalf("get intercept sink: %v, %v", interceptor, restErr)
	}

	e.write("app", golog.Entry{Payload: "normal"})
	e.clock.step(time.Second)
	e.write("app", golog.Entry{Payload: "error", Severity: golog.Error})
	e.clock.step(time.Second)
	e.write("cloudaudit.googleapis.com/activity", golog.Entry{Payload: "audit", Severity: golog.Error})
	e.wantEntries(organization, `log_id("app")`, "normal,error")
	e.wantEntries("projects/"+project+"/locations/global/buckets/_Default/views/_AllLogs", `log_id("app")`, "normal")
	e.wantEntries("projects/"+project+"/locations/global/buckets/custom/views/_AllLogs", `log_id("app")`, "normal")
	e.wantEntries("projects/"+project+"/locations/global/buckets/_Required/views/_AllLogs", `log_id("cloudaudit.googleapis.com/activity")`, "audit")
	e.wantEntries("projects/intercept-dest", `log_id("app")`, "error")
	e.wantEntries("projects/intercept-dest", `log_id("cloudaudit.googleapis.com/activity")`, "")

	e.clock.step(time.Second)
	if _, err := e.rest.WriteLogEntries(e.ctx, &loggingpb.WriteLogEntriesRequest{
		LogName: "projects/other-project/logs/app", Entries: []*loggingpb.LogEntry{{Payload: &loggingpb.LogEntry_TextPayload{TextPayload: "other"}}},
	}); err != nil {
		t.Fatal(err)
	}
	e.wantEntries(organization, `log_id("app")`, "normal,error,other")
}

func TestClientCrossProjectSinkIAM(t *testing.T) {
	e := newEnv(t)
	guard := iamcheck.New(iamcheck.Options{StateDir: e.svc.stateDir, Now: e.clock.now})
	t.Cleanup(func() { guard.Close() })
	e.svc.SetRouting(nil, func(member, permission, resource string) error {
		if err := guard.Check(iamcheck.Principal{Member: member}, permission, resource, []string{"locations", "buckets"}); err != nil {
			return err.GRPC()
		}
		return nil
	})
	target := e.createBucket("projects/other-project", "archive", nil)
	sink := e.createSink("projects/"+project, "export", "logging.googleapis.com/"+target.Name, `log_id("cross")`, false, true)
	if sink.WriterIdentity == "" || sink.WriterIdentity == writerIdentity(project, destination{}) {
		t.Fatalf("expected a unique sink identity, got %q", sink.WriterIdentity)
	}
	e.write("cross", golog.Entry{Payload: "denied"})
	e.wantEntries(target.Name+"/views/_AllLogs", "", "")
	failures := e.readEntries("projects/"+project, `log_id("logging.googleapis.com/sink_error") AND jsonPayload.error:"Permission"`)
	if len(failures) != 1 {
		t.Fatalf("sink errors: %v", failures)
	}

	db, err := gcplocal.OpenProjectDB(e.svc.stateDir, "other-project")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := iampolicy.Migrate(db); err != nil {
		t.Fatal(err)
	}
	if _, err := iampolicy.Set(db, "projects/other-project", &iampb.Policy{Bindings: []*iampb.Binding{
		{Role: "roles/logging.bucketWriter", Members: []string{sink.WriterIdentity}},
	}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	e.clock.step(time.Second)
	e.write("cross", golog.Entry{Payload: "allowed"})
	e.wantEntries(target.Name+"/views/_AllLogs", "", "allowed")
}

func TestClientCopyAndSoftDeleteBucket(t *testing.T) {
	e := newEnv(t)
	parent := "billingAccounts/000000-000000-000000"
	opts := &loggingpb.LogBucket{}
	bucket := e.createBucket(parent, "copy-source", opts)
	e.createSink("projects/"+project, "billing", "logging.googleapis.com/"+bucket.Name, `log_id("copy")`, false, false)
	if err := e.st.EnsureBucket(project, "logging-copy-archive", "US"); err != nil {
		t.Fatal(err)
	}
	e.write("copy", golog.Entry{Payload: "selected"}, golog.Entry{Payload: "unselected"})
	logs := e.rest.ListLogs(e.ctx, &loggingpb.ListLogsRequest{Parent: parent})
	if name, err := logs.Next(); err != nil || name != "projects/"+project+"/logs/copy" {
		t.Fatalf("billing account logs: %q, %v", name, err)
	}
	op, err := e.config.CopyLogEntries(e.ctx, &loggingpb.CopyLogEntriesRequest{Name: bucket.Name,
		Destination: "storage.googleapis.com/logging-copy-archive", Filter: `textPayload="selected"`})
	if err != nil {
		t.Fatal(err)
	}
	copied, err := op.Wait(e.ctx)
	if err != nil || copied.GetLogEntriesCopiedCount() != 1 {
		t.Fatalf("copied %v, %v", copied, err)
	}
	obj, _, err := e.st.ReadObject("logging-copy-archive", "copy/2026/12/03/12:00:00_12:59:59_S0.json", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer obj.Close()
	var export struct{ TextPayload string }
	decoder := json.NewDecoder(obj)
	if err := decoder.Decode(&export); err != nil || export.TextPayload != "selected" {
		t.Fatalf("export: %+v %v", export, err)
	}
	if err := decoder.Decode(&export); err != io.EOF {
		t.Fatalf("end of file: %v", err)
	}
	if err := e.config.DeleteBucket(e.ctx, &loggingpb.DeleteBucketRequest{Name: bucket.Name}); err != nil {
		t.Fatal(err)
	}
	e.clock.step(bucketUndeletePeriod - time.Nanosecond)
	e.write("copy", golog.Entry{Payload: "during undelete window"})
	b, err := e.config.GetBucket(e.ctx, &loggingpb.GetBucketRequest{Name: bucket.Name})
	if err != nil || b.GetLifecycleState() != loggingpb.LifecycleState_DELETE_REQUESTED {
		t.Fatalf("deleted bucket: %v %v", b, err)
	}
	_, err = e.config.CreateBucket(e.ctx, &loggingpb.CreateBucketRequest{Parent: parent + "/locations/global", BucketId: "copy-source"})
	if status.Code(err) != codes.AlreadyExists {
		t.Fatalf("name held: %v", err)
	}
	if err := e.config.UndeleteBucket(e.ctx, &loggingpb.UndeleteBucketRequest{Name: bucket.Name}); err != nil {
		t.Fatal(err)
	}
	e.wantEntries(bucket.Name+"/views/_AllLogs", `textPayload!="unselected"`, "selected,during undelete window")
	if err := e.config.DeleteBucket(e.ctx, &loggingpb.DeleteBucketRequest{Name: bucket.Name}); err != nil {
		t.Fatal(err)
	}
	e.clock.step(bucketUndeletePeriod)
	if _, err := e.config.GetBucket(e.ctx, &loggingpb.GetBucketRequest{Name: bucket.Name}); status.Code(err) != codes.NotFound {
		t.Fatalf("purged bucket: %v", err)
	}
	recreated := e.createBucket(parent, "copy-source", nil)
	e.wantEntries(recreated.Name+"/views/_AllLogs", "", "")
}

func TestClientBucketCMEK(t *testing.T) {
	e := newEnv(t)
	keys, err := kms.Open(e.svc.stateDir, e.clock.now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { keys.Close() })
	e.svc.SetKeys(keys)
	parent := "projects/" + project
	ring, err := keys.CreateKeyRing(e.ctx, &kmspb.CreateKeyRingRequest{Parent: parent + "/locations/global", KeyRingId: "logging"})
	if err != nil {
		t.Fatal(err)
	}
	key, err := keys.CreateCryptoKey(e.ctx, &kmspb.CreateCryptoKeyRequest{Parent: ring.Name, CryptoKeyId: "logs", CryptoKey: &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.config.UpdateCmekSettings(e.ctx, &loggingpb.UpdateCmekSettingsRequest{Name: "organizations/1234/cmekSettings",
		CmekSettings: &loggingpb.CmekSettings{KmsKeyName: key.Name}})
	if err != nil {
		t.Fatal(err)
	}
	b := e.createBucket(parent, "encrypted", &loggingpb.LogBucket{CmekSettings: &loggingpb.CmekSettings{KmsKeyName: key.Name}})
	e.createSink(parent, "encrypted", "logging.googleapis.com/"+b.Name, `log_id("cmek")`, false, false)
	e.write("cmek", golog.Entry{Payload: "before"})
	e.clock.step(time.Second)
	if _, err := keys.UpdateCryptoKeyVersion(e.ctx, &kmspb.UpdateCryptoKeyVersionRequest{
		CryptoKeyVersion: &kmspb.CryptoKeyVersion{Name: key.Name + "/cryptoKeyVersions/1", State: kmspb.CryptoKeyVersion_DISABLED},
		UpdateMask:       &fieldmaskpb.FieldMask{Paths: []string{"state"}},
	}); err != nil {
		t.Fatal(err)
	}
	e.write("cmek", golog.Entry{Payload: "after"})
	e.wantEntries(b.Name+"/views/_AllLogs", "", "before")
	_, err = e.config.CreateBucket(e.ctx, &loggingpb.CreateBucketRequest{Parent: parent + "/locations/global", BucketId: "disabled-key",
		Bucket: &loggingpb.LogBucket{CmekSettings: &loggingpb.CmekSettings{KmsKeyName: key.Name}}})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("disabled key: %v", err)
	}
}

func TestClientScopedSettings(t *testing.T) {
	e := newEnv(t)
	const org = "organizations/1234"
	e.svc.SetRouting(func(resource string) []string {
		if resource == "projects/"+project || resource == "projects/new-project" {
			return []string{org}
		}
		return nil
	}, nil)
	api, err := loggingrest.NewService(e.ctx, option.WithEndpoint(e.url), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	e.write("existing", golog.Entry{Payload: "before defaults changed"})
	settings, err := api.Organizations.UpdateSettings(org, &loggingrest.Settings{
		StorageLocation: "europe-west1",
		DefaultSinkConfig: &loggingrest.DefaultSinkConfig{Mode: "APPEND", Filter: `severity>=ERROR`,
			Exclusions: []*loggingrest.LogExclusion{{Name: "health", Filter: `log_id("health")`}}},
	}).UpdateMask("storageLocation,defaultSinkConfig").Do()
	if err != nil || settings.DefaultSinkConfig == nil || settings.DefaultSinkConfig.Mode != "APPEND" {
		t.Fatalf("update settings = %v, %v", settings, err)
	}
	settings, err = api.Organizations.GetSettings(org).Do()
	if err != nil || settings.StorageLocation != "europe-west1" || settings.DefaultSinkConfig == nil || len(settings.DefaultSinkConfig.Exclusions) != 1 || settings.DefaultSinkConfig.Exclusions[0].Name != "health" {
		t.Fatalf("get settings = %v, %v", settings, err)
	}
	initial, err := e.config.GetSink(e.ctx, &loggingpb.GetSinkRequest{SinkName: "projects/" + project + "/sinks/_Default"})
	if err != nil || !strings.Contains(initial.GetDestination(), "/global/") {
		t.Fatalf("existing default sink = %v, %v", initial, err)
	}
	inherited, err := e.config.GetSink(e.ctx, &loggingpb.GetSinkRequest{SinkName: "projects/new-project/sinks/_Default"})
	if err != nil || !strings.Contains(inherited.GetDestination(), "/europe-west1/") ||
		!strings.Contains(inherited.GetFilter(), "severity>=ERROR") || len(inherited.GetExclusions()) != 1 {
		t.Fatalf("new default sink = %v, %v", inherited, err)
	}
}
