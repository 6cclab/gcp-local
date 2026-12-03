package functions

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/functions/apiv2/functionspb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func source(bucket, object string) *functionspb.Source {
	return &functionspb.Source{Source: &functionspb.Source_StorageSource{StorageSource: &functionspb.StorageSource{Bucket: bucket, Object: object}}}
}

func validFunction() *functionspb.Function {
	return &functionspb.Function{BuildConfig: &functionspb.BuildConfig{Runtime: "nodejs22", EntryPoint: "hello", Source: source("b", "o.zip")}}
}

func TestParseFunctionName(t *testing.T) {
	n, err := parseFunctionName("projects/my-project/locations/europe-west1/functions/hello-world")
	if err != nil || n.Project != "my-project" || n.Location != "europe-west1" || n.ID != "hello-world" {
		t.Fatalf("%+v %v", n, err)
	}
	for _, bad := range []string{
		"projects/my-project/locations/europe-west1/functions/Hello",
		"projects/my-project/locations/europe-west1/functions/hello-",
		"projects/my-project/locations/nowhere/functions/hello",
		"projects/my-project/functions/hello",
	} {
		if _, err := parseFunctionName(bad); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestValidateFunction(t *testing.T) {
	if err := validateFunction(validFunction()); err != nil {
		t.Fatal(err)
	}
	storageFn := validFunction()
	storageFn.EventTrigger = &functionspb.EventTrigger{EventType: "google.cloud.storage.object.v1.deleted",
		EventFilters: []*functionspb.EventFilter{{Attribute: "bucket", Value: "uploads"}}}
	if err := validateFunction(storageFn); err != nil || triggerBucket(storageFn.EventTrigger) != "uploads" {
		t.Fatalf("storage trigger: %v", err)
	}
	cases := map[string]struct {
		edit func(*functionspb.Function)
		code codes.Code
	}{
		"no build config": {func(f *functionspb.Function) { f.BuildConfig = nil }, codes.InvalidArgument},
		"bad runtime":     {func(f *functionspb.Function) { f.BuildConfig.Runtime = "node" }, codes.InvalidArgument},
		"no entry point":  {func(f *functionspb.Function) { f.BuildConfig.EntryPoint = "" }, codes.InvalidArgument},
		"no source":       {func(f *functionspb.Function) { f.BuildConfig.Source = nil }, codes.InvalidArgument},
		"repo source": {func(f *functionspb.Function) {
			f.BuildConfig.Source = &functionspb.Source{Source: &functionspb.Source_RepoSource{RepoSource: &functionspb.RepoSource{}}}
		}, codes.Unimplemented},
		"storage event without a bucket": {func(f *functionspb.Function) {
			f.EventTrigger = &functionspb.EventTrigger{EventType: "google.cloud.storage.object.v1.finalized"}
		}, codes.InvalidArgument},
		"storage event with another filter": {func(f *functionspb.Function) {
			f.EventTrigger = &functionspb.EventTrigger{EventType: "google.cloud.storage.object.v1.finalized",
				EventFilters: []*functionspb.EventFilter{{Attribute: "bucket", Value: "b"}, {Attribute: "name", Value: "x"}}}
		}, codes.InvalidArgument},
		"firestore event without filters": {func(f *functionspb.Function) {
			f.EventTrigger = &functionspb.EventTrigger{EventType: "google.cloud.firestore.document.v1.written"}
		}, codes.InvalidArgument},
		"firestore event with an unknown filter": {func(f *functionspb.Function) {
			f.EventTrigger = &functionspb.EventTrigger{EventType: "google.cloud.firestore.document.v1.written", EventFilters: []*functionspb.EventFilter{
				{Attribute: "database", Value: "(default)"}, {Attribute: "document", Value: "a/b"}, {Attribute: "collection", Value: "a"}}}
		}, codes.InvalidArgument},
		"an event local-stack doesn't deliver": {func(f *functionspb.Function) {
			f.EventTrigger = &functionspb.EventTrigger{EventType: "google.cloud.audit.log.v1.written"}
		}, codes.Unimplemented},
		"pub/sub event with a filter": {func(f *functionspb.Function) {
			f.EventTrigger = &functionspb.EventTrigger{EventType: pubsubEvent, EventFilters: []*functionspb.EventFilter{{Attribute: "x", Value: "y"}}}
		}, codes.Unimplemented},
		"bad topic": {func(f *functionspb.Function) {
			f.EventTrigger = &functionspb.EventTrigger{EventType: pubsubEvent, PubsubTopic: "orders"}
		}, codes.InvalidArgument},
	}
	for name, c := range cases {
		f := validFunction()
		c.edit(f)
		if err := validateFunction(f); status.Code(err) != c.code {
			t.Errorf("%s: want %v, got %v", name, c.code, err)
		}
	}
}

func TestFillDefaultsAndBuildEnv(t *testing.T) {
	f := validFunction()
	f.EventTrigger = &functionspb.EventTrigger{EventType: pubsubEvent}
	f.BuildConfig.EnvironmentVariables = map[string]string{"GOOGLE_NODE_RUN_SCRIPTS": ""}
	n := functionName{"my-project", "europe-west1", "hello"}
	fillDefaults(f, n, "http://localhost:9003/", 2, time.Unix(0, 0))
	sc := f.ServiceConfig
	if f.Url != "http://localhost:9003/my-project/europe-west1/hello" || sc.Uri != f.Url || sc.Revision != "hello-00002-lcl" ||
		sc.TimeoutSeconds != 60 || sc.AvailableMemory != "256M" || f.Environment != functionspb.Environment_GEN_2 {
		t.Errorf("defaults: %v", f)
	}
	env := buildEnv(f)
	if env["GOOGLE_FUNCTION_TARGET"] != "hello" || env["GOOGLE_FUNCTION_SIGNATURE_TYPE"] != "cloudevent" || env["GOOGLE_RUNTIME"] != "nodejs22" || env["GOOGLE_NODE_RUN_SCRIPTS"] != "" {
		t.Errorf("build env: %v", env)
	}
}

func TestNeedsRebuild(t *testing.T) {
	a := validFunction()
	b := validFunction()
	b.ServiceConfig = &functionspb.ServiceConfig{EnvironmentVariables: map[string]string{"X": "1"}}
	b.Labels = map[string]string{"team": "web"}
	if needsRebuild(a, b) {
		t.Error("service config and labels don't need a rebuild")
	}
	b.BuildConfig.Source = source("b", "o2.zip")
	if !needsRebuild(a, b) {
		t.Error("a new source needs a rebuild")
	}
	c := validFunction()
	c.EventTrigger = &functionspb.EventTrigger{EventType: pubsubEvent}
	if !needsRebuild(a, c) {
		t.Error("switching to an event trigger changes the signature type")
	}
}

func zipOf(t *testing.T, files map[string]string) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	zw.Close()
	return buf.Bytes()
}

func TestUnzip(t *testing.T) {
	dir := t.TempDir()
	if err := unzip(zipOf(t, map[string]string{"index.js": "x", "lib/a.js": "y"}), dir); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "lib", "a.js")); string(b) != "y" {
		t.Errorf("lib/a.js = %q", b)
	}
	if err := unzip(zipOf(t, map[string]string{"../escape.js": "x"}), t.TempDir()); err == nil {
		t.Error("an entry outside the root was extracted")
	}
	if err := unzip([]byte("not a zip"), t.TempDir()); err == nil {
		t.Error("garbage accepted as a zip")
	}
}

func TestCloudEvent(t *testing.T) {
	push := []byte(`{"message":{"data":"aGk=","messageId":"42","publishTime":"2026-12-03T12:00:00Z"},"subscription":"projects/p/subscriptions/s"}`)
	h, body, err := cloudEvent(push, "projects/my-project/topics/orders")
	if err != nil {
		t.Fatal(err)
	}
	if h["Ce-Id"] != "42" || h["Ce-Source"] != "//pubsub.googleapis.com/projects/my-project/topics/orders" ||
		h["Ce-Type"] != pubsubEvent || h["Ce-Specversion"] != "1.0" || h["Ce-Time"] != "2026-12-03T12:00:00Z" || !bytes.Equal(body, push) {
		t.Errorf("%v %s", h, body)
	}
	if _, _, err := cloudEvent([]byte(`{}`), "t"); err == nil {
		t.Error("a non-push body was accepted")
	}
}

func TestImagePrefixSeparatesProjects(t *testing.T) {
	image := imageName("k", functionName{"my-project-two", "europe-west1", "hello"}, "r1")
	if image != "local-stack-fn/k/my-project-two/europe-west1/hello:r1" {
		t.Errorf("image name: %s", image)
	}
	if strings.HasPrefix(image, imagePrefix("k", "my-project")) {
		t.Error("my-project's prefix matches my-project-two's images")
	}
	if !strings.HasPrefix(image, imagePrefix("k", "my-project-two")) || !strings.HasPrefix(image, imagePrefix("k", "")) {
		t.Error("prefix doesn't match its own images")
	}
}

func TestStorageCloudEvent(t *testing.T) {
	push := []byte(`{"message":{"data":"eyJuYW1lIjoiYS50eHQifQ==","messageId":"7","publishTime":"2026-12-03T12:00:01Z",
		"attributes":{"eventType":"OBJECT_FINALIZE","bucketId":"uploads","objectId":"in/a.txt","eventTime":"2026-12-03T12:00:00Z"}}}`)
	h, body, err := storageCloudEvent(push)
	if err != nil {
		t.Fatal(err)
	}
	if h["Ce-Type"] != "google.cloud.storage.object.v1.finalized" || h["Ce-Source"] != "//storage.googleapis.com/projects/_/buckets/uploads" ||
		h["Ce-Subject"] != "objects/in/a.txt" || h["Ce-Id"] != "7" || h["Ce-Time"] != "2026-12-03T12:00:00Z" || string(body) != `{"name":"a.txt"}` {
		t.Errorf("%v %s", h, body)
	}
	if _, _, err := storageCloudEvent([]byte(`{"message":{"messageId":"1","attributes":{"eventType":"SOMETHING"}}}`)); err == nil {
		t.Error("a message that isn't a storage notification was accepted")
	}
}
