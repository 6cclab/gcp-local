package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	gcs "cloud.google.com/go/storage"
	controlclient "cloud.google.com/go/storage/control/apiv2"
	pb "cloud.google.com/go/storage/control/apiv2/controlpb"
	"google.golang.org/api/option"
	storageapi "google.golang.org/api/storage/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func blobWithoutPlaintext(t *testing.T, e *emulator, bucket string, gen int64, data []byte) {
	t.Helper()
	onDisk, err := os.ReadFile(e.svc.blobPath(testProject, bucket, gen))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(onDisk, data) {
		t.Fatal("plaintext is present in the generation file")
	}
}

func TestClientEncryptedBlobsAndCompose(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	plaintext := []byte("encryption must hide this complete test string")
	key := bytes.Repeat([]byte{42}, 32)
	b := e.bucket(t, "ciphertext", nil)
	a := b.Object("a").Key(key)
	z := b.Object("z").Key(key)
	attrs := write(t, a, plaintext, nil)
	write(t, z, []byte(" world"), nil)
	blobWithoutPlaintext(t, e, "ciphertext", attrs.Generation, plaintext)
	if got := read(t, a); !bytes.Equal(got, plaintext) {
		t.Fatalf("decrypted contents: %q", got)
	}
	if err := readErr(ctx, b.Object("a")); httpCode(err) != 400 {
		t.Fatalf("unkeyed read: %v", err)
	}
	composite := b.Object("combined").Key(key)
	composed, err := composite.ComposerFrom(b.Object("a"), b.Object("z")).Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	blobWithoutPlaintext(t, e, "ciphertext", composed.Generation, plaintext)
	if got := read(t, composite); string(got) != string(plaintext)+" world" {
		t.Fatalf("composite: %q", got)
	}
	k := withKMS(t, e, true)
	kmsBucket := e.bucket(t, "wrapped-key", &gcs.BucketAttrs{Encryption: &gcs.BucketEncryption{DefaultKMSKeyName: k.key}})
	kmsObject := kmsBucket.Object("record")
	kmsAttrs := write(t, kmsObject, plaintext, nil)
	blobWithoutPlaintext(t, e, "wrapped-key", kmsAttrs.Generation, plaintext)
	if got := read(t, kmsObject); !bytes.Equal(got, plaintext) {
		t.Fatalf("envelope decryption: %q", got)
	}
}

func TestClientBucketAndBulkRecovery(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	raw, err := storageapi.NewService(ctx, option.WithEndpoint(e.srv.URL+"/storage/v1/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	b := e.bucket(t, "recoverable", nil)
	for _, name := range []string{"recover/nested/a.txt", "skip/b.txt"} {
		o := b.Object(name)
		write(t, o, []byte(name), nil)
		e.clock.Advance(time.Second)
		if err := o.Delete(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Delete(ctx); err != nil {
		t.Fatal(err)
	}
	list, err := raw.Buckets.List(testProject).SoftDeleted(true).Do()
	if err != nil || len(list.Items) != 1 {
		t.Fatalf("deleted buckets: %+v %v", list, err)
	}
	gen := list.Items[0].Generation
	deleted, err := raw.Buckets.Get("recoverable").Generation(gen).SoftDeleted(true).Do()
	if err != nil || deleted.SoftDeleteTime == "" {
		t.Fatalf("deleted attrs: %+v %v", deleted, err)
	}
	// A live recreation does not replace the earlier bucket generation.
	recreated := e.bucket(t, "recoverable", &gcs.BucketAttrs{SoftDeletePolicy: &gcs.SoftDeletePolicy{}})
	if _, err := raw.Buckets.Restore("recoverable", gen).Do(); httpCode(err) != 409 {
		t.Fatalf("restore with live name: %v", err)
	}
	if err := recreated.Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Buckets.Restore("recoverable", gen).Do(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Object("recover/nested/a.txt").Attrs(ctx); !errors.Is(err, gcs.ErrObjectNotExist) {
		t.Fatalf("bucket restore exposed object: %v", err)
	}
	op, err := raw.Objects.BulkRestore("recoverable", &storageapi.BulkRestoreObjectsRequest{MatchGlobs: []string{"recover/**/*.txt"}}).Do()
	if err != nil || op.Done {
		t.Fatalf("start: %+v %v", op, err)
	}
	if err := e.svc.Tick(); err != nil {
		t.Fatal(err)
	}
	id := op.Name[strings.LastIndex(op.Name, "/")+1:]
	op, err = raw.Operations.Get("recoverable", id).Do()
	if err != nil || !op.Done || op.Error != nil {
		t.Fatalf("operation: %+v %v", op, err)
	}
	if got := read(t, b.Object("recover/nested/a.txt")); string(got) != "recover/nested/a.txt" {
		t.Fatalf("restored: %q", got)
	}
	if _, err := b.Object("skip/b.txt").Attrs(ctx); !errors.Is(err, gcs.ErrObjectNotExist) {
		t.Fatalf("unmatched object: %v", err)
	}
}

func TestClientAutoclass(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	b := e.bucket(t, "autoclass", &gcs.BucketAttrs{Autoclass: &gcs.Autoclass{Enabled: true, TerminalStorageClass: "ARCHIVE"}})
	attrs, err := b.Attrs(ctx)
	if err != nil || attrs.Autoclass == nil || !attrs.Autoclass.ToggleTime.Equal(e.clock.Now()) {
		t.Fatalf("Autoclass: %+v %v", attrs, err)
	}
	o := b.Object("activity")
	write(t, o, []byte("keep"), nil)
	for _, step := range []struct {
		days  int
		class string
	}{{30, "NEARLINE"}, {60, "COLDLINE"}, {275, "ARCHIVE"}} {
		e.clock.Advance(time.Duration(step.days) * 24 * time.Hour)
		attrs, err := o.Attrs(ctx)
		if err != nil || attrs.StorageClass != step.class {
			t.Fatalf("after %d more days: %+v %v", step.days, attrs, err)
		}
	}
	read(t, o)
	attrsAfter, err := o.Attrs(ctx)
	if err != nil || attrsAfter.StorageClass != "STANDARD" {
		t.Fatalf("after read: %+v %v", attrsAfter, err)
	}
}

func newControlGRPCClient(t *testing.T, e *emulator) *controlclient.StorageControlClient {
	t.Helper()
	server := httptest.NewUnstartedServer(e.svc.Handler())
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	t.Cleanup(server.Close)
	client, err := controlclient.NewStorageControlClient(context.Background(), option.WithEndpoint(server.Listener.Addr().String()), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	return client
}

func TestClientHNSFolderRename(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	b := e.bucket(t, "hierarchical", &gcs.BucketAttrs{UniformBucketLevelAccess: gcs.UniformBucketLevelAccess{Enabled: true},
		HierarchicalNamespace: &gcs.HierarchicalNamespace{Enabled: true}})
	write(t, b.Object("incoming/nested/item"), []byte("move me"), nil)
	client := newControlGRPCClient(t, e)
	parent := controlBucketName("hierarchical")
	if _, err := client.GetFolder(ctx, &pb.GetFolderRequest{Name: parent + "/folders/incoming/nested/"}); err != nil {
		t.Fatal(err)
	}
	op, err := client.RenameFolder(ctx, &pb.RenameFolderRequest{Name: parent + "/folders/incoming/", DestinationFolderId: "processed/"})
	if err != nil {
		t.Fatal(err)
	}
	if folder, err := op.Wait(ctx); err != nil || folder.GetName() != parent+"/folders/processed/" {
		t.Fatalf("rename: %v %v", folder, err)
	}
	if got := read(t, b.Object("processed/nested/item")); string(got) != "move me" {
		t.Fatalf("moved: %q", got)
	}
	if _, err := b.Object("incoming/nested/item").Attrs(ctx); !errors.Is(err, gcs.ErrObjectNotExist) {
		t.Fatalf("old path: %v", err)
	}
}

func TestClientInventoryReport(t *testing.T) {
	e := newEmulator(t)
	b := e.bucket(t, "inventory-source", nil)
	out := e.bucket(t, "inventory-dest", nil)
	write(t, b.Object("a.txt"), []byte("abc"), nil)
	res, err := http.Post(e.srv.URL+"/v1/projects/"+testProject+"/locations/us/reportConfigs", "application/json", strings.NewReader(`{
		"frequencyOptions":{"frequency":"DAILY"},
		"csvOptions":{"headerRequired":true},
		"objectMetadataReportOptions":{"metadataFields":["name","size"],"storageFilters":{"bucket":"inventory-source"},
		"storageDestinationOptions":{"bucket":"inventory-dest","destinationPath":"reports"}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var cfg inventoryConfig
	if err := json.NewDecoder(res.Body).Decode(&cfg); err != nil || res.StatusCode != 200 || cfg.Name == "" {
		t.Fatalf("create: %s %+v %v", res.Status, cfg, err)
	}
	e.clock.Advance(24 * time.Hour)
	if err := e.svc.Tick(); err != nil {
		t.Fatal(err)
	}
	reports := listNames(t, out, &gcs.Query{Prefix: "reports/"})
	if len(reports) != 1 || !strings.HasSuffix(reports[0].Name, ".csv") {
		t.Fatalf("reports: %+v", reports)
	}
	if contents := read(t, out.Object(reports[0].Name)); string(contents) != "name,size\na.txt,3\n" {
		t.Fatalf("CSV: %q", contents)
	}
}

func TestStorageGapRules(t *testing.T) {
	for _, test := range []struct {
		bucket, key string
		compatible  bool
	}{
		{"US", "us", true}, {"us-central1", "us", true}, {"US", "us-central1", false}, {"EU", "us", false},
		{"europe-west1", "eu", true}, {"europe-west2", "eu", false}, {"asia-east1", "asia", true}, {"us-central1", "global", false},
	} {
		if got := keyLocationCompatible(test.bucket, test.key); got != test.compatible {
			t.Errorf("%s and %s: %t", test.bucket, test.key, got)
		}
	}
	begin := time.Unix(100, 0)
	for _, test := range []struct {
		days           int
		terminal, want string
	}{
		{29, "ARCHIVE", "STANDARD"}, {30, "ARCHIVE", "NEARLINE"}, {89, "ARCHIVE", "NEARLINE"}, {90, "ARCHIVE", "COLDLINE"},
		{365, "ARCHIVE", "ARCHIVE"}, {365, "NEARLINE", "NEARLINE"},
	} {
		if got, _ := autoclassTransition(begin, begin.Add(time.Duration(test.days)*24*time.Hour), test.terminal); got != test.want {
			t.Errorf("%+v: %s", test, got)
		}
	}
	deleted := begin.Add(time.Hour)
	r := bulkRestoreRequest{MatchGlobs: []string{"a/**/{x,y}[0-9].txt"}, CreatedBeforeTime: deleted, SoftDeletedAfterTime: begin}
	patterns, err := r.globs()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		at   time.Time
		want bool
	}{
		{"a/x0.txt", deleted, true}, {"a/sub/y9.txt", deleted, true}, {"a/z9.txt", deleted, false}, {"a/x0.txt", begin, false},
	} {
		if got := r.matches(&objectRecord{Name: test.name, Created: begin, SoftDeleted: &test.at}, patterns); got != test.want {
			t.Errorf("%+v: %t", test, got)
		}
	}
}

func TestClientStorageControlRESTAndCaches(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	e.bucket(t, "control-rest", &gcs.BucketAttrs{UniformBucketLevelAccess: gcs.UniformBucketLevelAccess{Enabled: true},
		HierarchicalNamespace: &gcs.HierarchicalNamespace{Enabled: true}})
	client, err := controlclient.NewStorageControlRESTClient(ctx, option.WithEndpoint(e.srv.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	parent := controlBucketName("control-rest")
	f, err := client.CreateFolder(ctx, &pb.CreateFolderRequest{Parent: parent, FolderId: "directory/"})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.DeleteFolder(ctx, &pb.DeleteFolderRequest{Name: f.Name}); err != nil {
		t.Fatal(err)
	}
	grpcClient := newControlGRPCClient(t, e)
	op, err := grpcClient.CreateAnywhereCache(ctx, &pb.CreateAnywhereCacheRequest{Parent: parent, AnywhereCache: &pb.AnywhereCache{Zone: "us-central1-a"}})
	if err != nil {
		t.Fatal(err)
	}
	cache, err := op.Wait(ctx)
	if err != nil || cache.GetState() != "running" {
		t.Fatalf("created: %v %v", cache, err)
	}
	name := cache.GetName()
	if cache, err := grpcClient.PauseAnywhereCache(ctx, &pb.PauseAnywhereCacheRequest{Name: name}); err != nil || cache.GetState() != "paused" {
		t.Fatalf("paused: %v %v", cache, err)
	}
	if cache, err := grpcClient.ResumeAnywhereCache(ctx, &pb.ResumeAnywhereCacheRequest{Name: name}); err != nil || cache.GetState() != "running" {
		t.Fatalf("resumed: %v %v", cache, err)
	}
	if cache, err := grpcClient.DisableAnywhereCache(ctx, &pb.DisableAnywhereCacheRequest{Name: name}); err != nil || cache.GetState() != "disabled" {
		t.Fatalf("disabled: %v %v", cache, err)
	}
}
