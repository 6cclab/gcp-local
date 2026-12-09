package storage

// These tests drive the emulator with the real Go client library, configured
// only through STORAGE_EMULATOR_HOST, the way gcp-local users will run it.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	mathrand "math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	gcs "cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/local"
)

const testProject = "my-project"

// stepClock only moves when a test advances it.
type stepClock struct {
	mu sync.Mutex
	t  time.Time
}

func newStepClock() *stepClock {
	return &stepClock{t: time.Now().UTC().Truncate(time.Second)}
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *stepClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type emulator struct {
	svc    *Service
	srv    *httptest.Server
	client *gcs.Client
	clock  *stepClock
	dir    string
}

// startEmulator serves a Service on stateDir and returns a real client pointed
// at it. Call stop (or let cleanup) to shut it down.
func startEmulator(t *testing.T, stateDir string, clock *stepClock) *emulator {
	t.Helper()
	svc, err := Open(stateDir, clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(svc.Handler())
	t.Setenv("STORAGE_EMULATOR_HOST", srv.Listener.Addr().String())
	client, err := gcs.NewClient(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	e := &emulator{svc: svc, srv: srv, client: client, clock: clock, dir: stateDir}
	t.Cleanup(e.stop)
	return e
}

func (e *emulator) stop() {
	if e.client != nil {
		e.client.Close()
		e.srv.Close()
		e.svc.Close()
		e.client = nil
	}
}

func newEmulator(t *testing.T) *emulator {
	return startEmulator(t, t.TempDir(), newStepClock())
}

func (e *emulator) bucket(t *testing.T, name string, attrs *gcs.BucketAttrs) *gcs.BucketHandle {
	t.Helper()
	b := e.client.Bucket(name)
	if err := b.Create(context.Background(), testProject, attrs); err != nil {
		t.Fatalf("create bucket %s: %v", name, err)
	}
	return b
}

func write(t *testing.T, obj *gcs.ObjectHandle, data []byte, configure func(*gcs.Writer)) *gcs.ObjectAttrs {
	t.Helper()
	w := obj.NewWriter(context.Background())
	if configure != nil {
		configure(w)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatalf("write %s: %v", obj.ObjectName(), err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close writer %s: %v", obj.ObjectName(), err)
	}
	return w.Attrs()
}

func read(t *testing.T, obj *gcs.ObjectHandle) []byte {
	t.Helper()
	r, err := obj.NewReader(context.Background())
	if err != nil {
		t.Fatalf("read %s: %v", obj.ObjectName(), err)
	}
	defer r.Close()
	data, err := io.ReadAll(r) // the client checks the CRC32C at EOF
	if err != nil {
		t.Fatalf("read %s: %v", obj.ObjectName(), err)
	}
	return data
}

func httpCode(err error) int {
	var ge *googleapi.Error
	if errors.As(err, &ge) {
		return ge.Code
	}
	return 0
}

func TestClientBuckets(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)

	b := e.bucket(t, "photos", &gcs.BucketAttrs{Location: "EU", Labels: map[string]string{"team": "web"}})
	e.bucket(t, "archive", nil)

	attrs, err := b.Attrs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if attrs.Name != "photos" || attrs.Location != "EU" || attrs.Labels["team"] != "web" || attrs.VersioningEnabled || attrs.MetaGeneration != 1 {
		t.Errorf("attrs: %+v", attrs)
	}
	if attrs.Created.IsZero() || len(attrs.ACL) != 3 {
		t.Errorf("created %v, acl %v (want projectPrivate's 3 entries)", attrs.Created, attrs.ACL)
	}

	var listed []string
	it := e.client.Buckets(ctx, testProject)
	for {
		ba, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		listed = append(listed, ba.Name)
	}
	if strings.Join(listed, ",") != "archive,photos" {
		t.Errorf("listed %v", listed)
	}

	updated, err := b.Update(ctx, gcs.BucketAttrsToUpdate{VersioningEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if !updated.VersioningEnabled || updated.MetaGeneration != 2 {
		t.Errorf("after update: versioning %v metageneration %d", updated.VersioningEnabled, updated.MetaGeneration)
	}

	if err := b.Create(ctx, testProject, nil); httpCode(err) != http.StatusConflict {
		t.Errorf("duplicate create: %v", err)
	}
	if err := e.client.Bucket("Bad_Name").Create(ctx, testProject, nil); httpCode(err) != http.StatusBadRequest {
		t.Errorf("invalid name: %v", err)
	}

	write(t, b.Object("x"), []byte("x"), nil)
	if err := b.Delete(ctx); httpCode(err) != http.StatusConflict {
		t.Errorf("delete non-empty bucket: %v", err)
	}
	if err := b.Object("x").Delete(ctx); err != nil {
		t.Fatal(err)
	}
	// Versioning is on, so the deleted object is still there as a noncurrent version.
	if err := b.Delete(ctx); httpCode(err) != http.StatusConflict {
		t.Errorf("delete bucket with noncurrent versions: %v", err)
	}
}

func TestClientEmptyBucketDelete(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	b := e.bucket(t, "temp-bucket", nil)
	if err := b.Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Attrs(ctx); !errors.Is(err, gcs.ErrBucketNotExist) {
		t.Fatalf("got %v, want ErrBucketNotExist", err)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "projects", testProject, "storage", "temp-bucket")); !os.IsNotExist(err) {
		t.Errorf("bucket dir still on disk: %v", err)
	}
}

func TestClientWriteAndRead(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	b := e.bucket(t, "data", nil)
	obj := b.Object("dir/hello world.txt")

	attrs := write(t, obj, []byte("hello, world"), func(w *gcs.Writer) {
		w.ContentType = "text/plain"
		w.Metadata = map[string]string{"owner": "andre"}
		w.CacheControl = "no-cache"
	})
	if attrs.Size != 12 || attrs.Generation == 0 || attrs.ContentType != "text/plain" || attrs.Metadata["owner"] != "andre" {
		t.Errorf("writer attrs: %+v", attrs)
	}

	if got := read(t, obj); string(got) != "hello, world" {
		t.Errorf("read %q", got)
	}

	r, err := obj.NewRangeReader(ctx, 7, 5)
	if err != nil {
		t.Fatal(err)
	}
	part, _ := io.ReadAll(r)
	r.Close()
	if string(part) != "world" || r.Attrs.Size != 12 || r.Attrs.StartOffset != 7 {
		t.Errorf("range read %q, attrs %+v", part, r.Attrs)
	}

	r, err = obj.NewRangeReader(ctx, -5, -1)
	if err != nil {
		t.Fatal(err)
	}
	tail, _ := io.ReadAll(r)
	r.Close()
	if string(tail) != "world" {
		t.Errorf("suffix read %q", tail)
	}

	got, err := obj.Attrs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got.CacheControl != "no-cache" || got.CRC32C != attrs.CRC32C || !bytes.Equal(got.MD5, attrs.MD5) || got.Generation != attrs.Generation {
		t.Errorf("attrs: %+v", got)
	}

	// Writer.Attrs, Attrs and a JSON-API read (WithJSONReads) all agree.
	jsonClient, err := gcs.NewClient(ctx, gcs.WithJSONReads())
	if err != nil {
		t.Fatal(err)
	}
	defer jsonClient.Close()
	if data := read(t, jsonClient.Bucket("data").Object("dir/hello world.txt")); string(data) != "hello, world" {
		t.Errorf("JSON read %q", data)
	}

	if _, err := b.Object("missing").NewReader(ctx); !errors.Is(err, gcs.ErrObjectNotExist) {
		t.Errorf("missing object read: %v", err)
	}
	if _, err := b.Object("missing").Attrs(ctx); !errors.Is(err, gcs.ErrObjectNotExist) {
		t.Errorf("missing object attrs: %v", err)
	}
	if _, err := e.client.Bucket("nope").Object("x").NewReader(ctx); err == nil {
		t.Error("read from missing bucket: want error")
	}
}

func TestClientResumableUpload(t *testing.T) {
	e := newEmulator(t)
	b := e.bucket(t, "big", nil)

	data := make([]byte, 600*1024)
	mathrand.New(mathrand.NewSource(1)).Read(data)
	attrs := write(t, b.Object("blob.bin"), data, func(w *gcs.Writer) {
		w.ChunkSize = 256 * 1024 // the minimum, so 600 KiB takes three chunks
	})
	if attrs.Size != int64(len(data)) {
		t.Fatalf("size %d", attrs.Size)
	}
	if got := read(t, b.Object("blob.bin")); !bytes.Equal(got, data) {
		t.Fatal("resumable upload round trip differs")
	}

	// The session is gone once the upload completes.
	var n int
	if err := e.svc.dbs[testProject].QueryRow(`SELECT COUNT(*) FROM uploads`).Scan(&n); err != nil || n != 0 {
		t.Errorf("upload sessions left: %d %v", n, err)
	}
}

func TestClientListObjects(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	b := e.bucket(t, "tree", nil)
	for _, name := range []string{"a.txt", "dir/1", "dir/2", "dir/sub/3", "docs/x", "z.txt"} {
		write(t, b.Object(name), []byte(name), nil)
	}

	list := func(q *gcs.Query, pageSize int) (items, prefixes []string) {
		it := b.Objects(ctx, q)
		it.PageInfo().MaxSize = pageSize
		for {
			oa, err := it.Next()
			if err == iterator.Done {
				return items, prefixes
			}
			if err != nil {
				t.Fatal(err)
			}
			if oa.Prefix != "" {
				prefixes = append(prefixes, oa.Prefix)
			} else {
				items = append(items, oa.Name)
			}
		}
	}

	items, prefixes := list(&gcs.Query{Delimiter: "/"}, 1)
	if strings.Join(items, ",") != "a.txt,z.txt" || strings.Join(prefixes, ",") != "dir/,docs/" {
		t.Errorf("delimiter, page size 1: items %v prefixes %v", items, prefixes)
	}
	items, prefixes = list(&gcs.Query{Prefix: "dir/", Delimiter: "/"}, 2)
	if strings.Join(items, ",") != "dir/1,dir/2" || strings.Join(prefixes, ",") != "dir/sub/" {
		t.Errorf("prefix dir/: items %v prefixes %v", items, prefixes)
	}
	items, _ = list(nil, 4)
	if len(items) != 6 {
		t.Errorf("flat listing: %v", items)
	}
}

func TestClientPreconditions(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	b := e.bucket(t, "cond", nil)
	obj := b.Object("once")

	attrs := write(t, obj.If(gcs.Conditions{DoesNotExist: true}), []byte("first"), nil)

	w := obj.If(gcs.Conditions{DoesNotExist: true}).NewWriter(ctx)
	w.Write([]byte("second"))
	if err := w.Close(); httpCode(err) != http.StatusPreconditionFailed {
		t.Errorf("create-only over an existing object: %v", err)
	}

	stale := obj.If(gcs.Conditions{GenerationMatch: attrs.Generation + 1})
	if _, err := stale.Update(ctx, gcs.ObjectAttrsToUpdate{ContentType: "text/plain"}); httpCode(err) != http.StatusPreconditionFailed {
		t.Errorf("update with wrong generation: %v", err)
	}
	if _, err := stale.NewReader(ctx); httpCode(err) != http.StatusPreconditionFailed {
		t.Errorf("XML read with wrong generation: %v", err)
	}
	if err := stale.Delete(ctx); httpCode(err) != http.StatusPreconditionFailed {
		t.Errorf("delete with wrong generation: %v", err)
	}
	if got := read(t, obj); string(got) != "first" {
		t.Errorf("object changed: %q", got)
	}

	if err := obj.If(gcs.Conditions{GenerationMatch: attrs.Generation}).Delete(ctx); err != nil {
		t.Errorf("delete with matching generation: %v", err)
	}
}

func TestClientVersioning(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	b := e.bucket(t, "versions", &gcs.BucketAttrs{VersioningEnabled: true, SoftDeletePolicy: &gcs.SoftDeletePolicy{}})
	obj := b.Object("doc")

	v1 := write(t, obj, []byte("v1"), nil)
	e.clock.Advance(time.Second)
	v2 := write(t, obj, []byte("v2"), nil)
	if v2.Generation <= v1.Generation {
		t.Fatalf("generations %d then %d", v1.Generation, v2.Generation)
	}
	if got := read(t, obj); string(got) != "v2" {
		t.Errorf("live %q", got)
	}
	if got := read(t, obj.Generation(v1.Generation)); string(got) != "v1" {
		t.Errorf("v1 %q", got)
	}

	if err := obj.Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := obj.Attrs(ctx); !errors.Is(err, gcs.ErrObjectNotExist) {
		t.Errorf("live object after delete: %v", err)
	}

	var gens []int64
	it := b.Objects(ctx, &gcs.Query{Versions: true})
	for {
		oa, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		gens = append(gens, oa.Generation)
		if oa.Deleted.IsZero() {
			t.Errorf("generation %d should be noncurrent", oa.Generation)
		}
	}
	if len(gens) != 2 || gens[0] != v1.Generation || gens[1] != v2.Generation {
		t.Errorf("versions %v", gens)
	}

	// Deleting a specific generation removes it for good, blob included.
	if err := obj.Generation(v1.Generation).Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := obj.Generation(v1.Generation).NewReader(ctx); !errors.Is(err, gcs.ErrObjectNotExist) {
		t.Errorf("deleted generation: %v", err)
	}
	blobs, _ := os.ReadDir(filepath.Join(e.dir, "projects", testProject, "storage", "versions"))
	if len(blobs) != 1 {
		t.Errorf("want 1 blob left (v2), got %d", len(blobs))
	}
}

func TestClientOverwriteWithoutVersioningRemovesOldBlob(t *testing.T) {
	e := newEmulator(t)
	b := e.bucket(t, "plain", &gcs.BucketAttrs{SoftDeletePolicy: &gcs.SoftDeletePolicy{}})
	write(t, b.Object("f"), []byte("old"), nil)
	write(t, b.Object("f"), []byte("new"), nil)
	if got := read(t, b.Object("f")); string(got) != "new" {
		t.Errorf("read %q", got)
	}
	blobs, _ := os.ReadDir(filepath.Join(e.dir, "projects", testProject, "storage", "plain"))
	if len(blobs) != 1 {
		t.Errorf("want 1 blob, got %d", len(blobs))
	}
}

func TestClientUpdateAndCopy(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	src := e.bucket(t, "src-bucket", nil)
	dst := e.bucket(t, "dst-bucket", nil)
	obj := src.Object("report.csv")
	write(t, obj, []byte("a,b\n1,2\n"), func(w *gcs.Writer) {
		w.ContentType = "text/csv"
		w.Metadata = map[string]string{"keep": "1", "drop": "1"}
	})

	updated, err := obj.Update(ctx, gcs.ObjectAttrsToUpdate{
		ContentDisposition: "attachment",
		Metadata:           map[string]string{"keep": "2", "drop": ""},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The Go client sends "" as a value, not a deletion; only null deletes a key
	// (see TestPatchNullDeletesMetadataKey).
	if updated.Metageneration != 2 || updated.ContentDisposition != "attachment" ||
		updated.Metadata["keep"] != "2" || updated.Metadata["drop"] != "" || len(updated.Metadata) != 2 {
		t.Errorf("updated: %+v", updated)
	}

	copier := dst.Object("copy.csv").CopierFrom(obj)
	copier.ContentType = "application/octet-stream"
	copied, err := copier.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if copied.Bucket != "dst-bucket" || copied.ContentType != "application/octet-stream" || copied.Size != 8 {
		t.Errorf("copied: %+v", copied)
	}
	if got := read(t, dst.Object("copy.csv")); string(got) != "a,b\n1,2\n" {
		t.Errorf("copy content %q", got)
	}
}

func TestClientACLs(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	b := e.bucket(t, "shared", nil)

	if err := b.ACL().Set(ctx, gcs.AllUsers, gcs.RoleReader); err != nil {
		t.Fatal(err)
	}
	rules, err := b.ACL().List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !hasRule(rules, gcs.AllUsers, gcs.RoleReader) {
		t.Errorf("bucket ACL %v", rules)
	}

	defaults, err := b.DefaultObjectACL().List(ctx)
	if err != nil || len(defaults) != 3 {
		t.Fatalf("default object ACL %v %v", defaults, err)
	}

	obj := b.Object("public.txt")
	write(t, obj, []byte("hi"), func(w *gcs.Writer) { w.PredefinedACL = "publicRead" })
	rules, err = obj.ACL().List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !hasRule(rules, gcs.AllUsers, gcs.RoleReader) || len(rules) != 2 {
		t.Errorf("publicRead object ACL %v", rules)
	}
	if err := obj.ACL().Delete(ctx, gcs.AllUsers); err != nil {
		t.Fatal(err)
	}
	if err := obj.ACL().Delete(ctx, gcs.AllUsers); httpCode(err) != http.StatusNotFound {
		t.Errorf("deleting a missing entry: %v", err)
	}
	if err := obj.ACL().Set(ctx, gcs.AllUsers, "WRITER"); httpCode(err) != http.StatusBadRequest {
		t.Errorf("WRITER on an object: %v", err)
	}

	// A new object without predefinedAcl gets the bucket's default object ACL.
	write(t, b.Object("private.txt"), []byte("hi"), nil)
	if rules, _ := b.Object("private.txt").ACL().List(ctx); len(rules) != 3 || hasRule(rules, gcs.AllUsers, gcs.RoleReader) {
		t.Errorf("default ACL not applied: %v", rules)
	}
}

func hasRule(rules []gcs.ACLRule, entity gcs.ACLEntity, role gcs.ACLRole) bool {
	for _, r := range rules {
		if r.Entity == entity && r.Role == role {
			return true
		}
	}
	return false
}

func TestClientSignedURLs(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	b := e.bucket(t, "signed", nil)

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	sign := func(method string, scheme gcs.SigningScheme) string {
		u, err := b.SignedURL("upload.txt", &gcs.SignedURLOptions{
			GoogleAccessID: "uploader@my-project.iam.gserviceaccount.com",
			PrivateKey:     keyPEM,
			Method:         method,
			Expires:        e.clock.Now().Add(time.Hour),
			Scheme:         scheme,
			Insecure:       true,
		})
		if err != nil {
			t.Fatal(err)
		}
		return u
	}

	putURL := sign(http.MethodPut, gcs.SigningSchemeV4)
	req, _ := http.NewRequest(http.MethodPut, putURL, strings.NewReader("via signed url"))
	req.Header.Set("Content-Type", "text/plain")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("signed PUT: %d", res.StatusCode)
	}
	if attrs, err := b.Object("upload.txt").Attrs(ctx); err != nil || attrs.ContentType != "text/plain" {
		t.Errorf("uploaded attrs %+v %v", attrs, err)
	}

	for _, scheme := range []gcs.SigningScheme{gcs.SigningSchemeV4, gcs.SigningSchemeV2} {
		// The client's V2 signer always writes https and ignores Insecure
		// (storage.go signedURLV2), so V2 users against gcp-local swap the scheme.
		getURL := strings.Replace(sign(http.MethodGet, scheme), "https://", "http://", 1)
		res, err := http.Get(getURL)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusOK || string(body) != "via signed url" {
			t.Errorf("scheme %v GET: %d %q", scheme, res.StatusCode, body)
		}

		e.clock.Advance(2 * time.Hour)
		res, err = http.Get(getURL)
		if err != nil {
			t.Fatal(err)
		}
		body, _ = io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "<Code>ExpiredToken</Code>") {
			t.Errorf("scheme %v expired GET: %d %s", scheme, res.StatusCode, body)
		}
	}
}

func TestClientStateSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	dir, clock := t.TempDir(), newStepClock()

	e := startEmulator(t, dir, clock)
	b := e.bucket(t, "durable", &gcs.BucketAttrs{VersioningEnabled: true})
	first := write(t, b.Object("notes/today.md"), []byte("# notes"), func(w *gcs.Writer) { w.ContentType = "text/markdown" })
	e.stop()

	// Same state dir, same clock time: the new process must not reuse generations.
	e = startEmulator(t, dir, clock)
	b = e.client.Bucket("durable")
	attrs, err := b.Attrs(ctx)
	if err != nil || !attrs.VersioningEnabled {
		t.Fatalf("bucket after restart: %+v %v", attrs, err)
	}
	if got := read(t, b.Object("notes/today.md")); string(got) != "# notes" {
		t.Errorf("object after restart %q", got)
	}
	second := write(t, b.Object("notes/today.md"), []byte("# more notes"), nil)
	if second.Generation <= first.Generation {
		t.Errorf("generation went from %d to %d across a restart", first.Generation, second.Generation)
	}
}

func TestClientObjectNamesStayInsideStateDir(t *testing.T) {
	e := newEmulator(t)
	b := e.bucket(t, "names", nil)
	weird := []string{"../../escape", "a//b", "dir/", "dir", "dir/../dir", "?#%"}
	for _, n := range weird {
		write(t, b.Object(n), []byte(n), nil)
	}
	for _, n := range weird {
		if got := read(t, b.Object(n)); string(got) != n {
			t.Errorf("%q read back as %q", n, got)
		}
	}

	var files []string
	filepath.Walk(filepath.Dir(e.dir), func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && !strings.HasPrefix(path, e.dir) {
			files = append(files, path)
		}
		return nil
	})
	sort.Strings(files)
	if len(files) > 0 {
		t.Errorf("files written outside the state dir: %v", files)
	}
}

// A state database from before migration 2 (no extra columns) opens and works.
func TestOpenUpgradesOlderSchema(t *testing.T) {
	dir := t.TempDir()
	db, err := gcplocal.OpenProjectDB(dir, testProject)
	if err != nil {
		t.Fatal(err)
	}
	if err := local.Migrate(db, serviceName, migrations[:1]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO buckets (name, location, storage_class, metageneration, created_at, updated_at) VALUES ('old-bucket', 'US', 'STANDARD', 1, 0, 0)`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	e := startEmulator(t, dir, newStepClock())
	if _, err := e.client.Bucket("old-bucket").Attrs(context.Background()); err != nil {
		t.Fatalf("bucket from the older schema: %v", err)
	}
	write(t, e.client.Bucket("old-bucket").Object("new"), []byte("x"), nil)
}

func TestClientBucketIAM(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	b := e.bucket(t, "guarded", nil)

	p, err := b.IAM().Policy(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !p.HasRole("projectOwner:"+testProject, "roles/storage.legacyBucketOwner") {
		t.Errorf("default policy: %v", p.Roles())
	}
	p.Add("allUsers", "roles/storage.objectViewer")
	if err := b.IAM().SetPolicy(ctx, p); err != nil {
		t.Fatal(err)
	}
	got, err := b.IAM().Policy(ctx)
	if err != nil || !got.HasRole("allUsers", "roles/storage.objectViewer") {
		t.Fatalf("after set: %v %v", got, err)
	}
	// Setting from a stale read fails, so concurrent read-modify-writes can't
	// lose each other's changes.
	p.Add("domain:example.com", "roles/storage.objectViewer")
	var gerr *googleapi.Error
	if err := b.IAM().SetPolicy(ctx, p); !errors.As(err, &gerr) || gerr.Code != http.StatusPreconditionFailed {
		t.Errorf("stale policy: %v", err)
	}
	perms, err := b.IAM().TestPermissions(ctx, []string{"storage.objects.get", "storage.buckets.delete"})
	if err != nil || len(perms) != 2 {
		t.Errorf("test permissions: %v %v", perms, err)
	}
	// Bad members are rejected.
	got.Add("nobody", "roles/storage.objectViewer")
	if err := b.IAM().SetPolicy(ctx, got); !errors.As(err, &gerr) || gerr.Code != http.StatusBadRequest {
		t.Errorf("bad member: %v", err)
	}
}
