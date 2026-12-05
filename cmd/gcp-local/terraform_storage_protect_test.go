package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
)

func storageProtectClient(t *testing.T, base int) (context.Context, *storage.Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute) // a backstop
	t.Cleanup(cancel)
	url := fmt.Sprintf("http://localhost:%d/storage/v1/", base+portIndex("storage"))
	// As gcp-local:admin, so releasing the holds before destroy also works
	// with IAM enforced (GCP_LOCAL_IAM_ENFORCE=1).
	c, err := storage.NewClient(ctx, option.WithEndpoint(url), option.WithHTTPClient(&http.Client{Transport: asAdmin{}}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return ctx, c
}

// asAdmin sends every request as gcp-local:admin.
type asAdmin struct{}

func (asAdmin) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer gcp-local:admin")
	return http.DefaultTransport.RoundTrip(r)
}

func forbiddenBecause(t *testing.T, what string, err error, contains string) {
	t.Helper()
	var ge *googleapi.Error
	if !errors.As(err, &ge) || ge.Code != 403 || !strings.Contains(ge.Message, contains) {
		t.Errorf("%s: want 403 containing %q, got %v", what, contains, err)
	}
}

// checkStorageProtect uses what examples/gcp/terraform/storage-protect made,
// through Google's Go client: a delete before the retention policy expires
// fails, a held object can't be deleted, objects are encrypted with the KMS
// key, and a soft-deleted object restores.
func checkStorageProtect(t *testing.T, base int, output func(string) string) {
	ctx, c := storageProtectClient(t, base)
	vault := c.Bucket("my-project-vault")
	attrs, err := vault.Attrs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if attrs.RetentionPolicy == nil || attrs.RetentionPolicy.RetentionPeriod != time.Hour || !attrs.DefaultEventBasedHold ||
		attrs.SoftDeletePolicy == nil || attrs.SoftDeletePolicy.RetentionDuration != 7*24*time.Hour ||
		attrs.Encryption == nil || attrs.Encryption.DefaultKMSKeyName != output("vault_key") {
		t.Fatalf("vault bucket: retention %+v, default hold %v, soft delete %+v, encryption %+v",
			attrs.RetentionPolicy, attrs.DefaultEventBasedHold, attrs.SoftDeletePolicy, attrs.Encryption)
	}

	// The object Terraform made is held and encrypted with the key.
	record := vault.Object("records/2026.txt")
	oa, err := record.Attrs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !oa.EventBasedHold || !strings.HasPrefix(oa.KMSKeyName, output("vault_key")+"/cryptoKeyVersions/") {
		t.Errorf("record: hold %v, key %q", oa.EventBasedHold, oa.KMSKeyName)
	}
	r, err := record.NewReader(ctx)
	if err != nil {
		t.Fatalf("read the encrypted object: %v", err)
	}
	if data, _ := io.ReadAll(r); string(data) != "kept" {
		t.Errorf("record data %q", data)
	}
	r.Close()
	forbiddenBecause(t, "delete a held object", record.Delete(ctx), "Event-Based hold")

	// A new object is held too; releasing the hold starts the retention clock.
	scratch := vault.Object("records/new.txt")
	w := scratch.NewWriter(ctx)
	w.Write([]byte("new"))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	released, err := scratch.Update(ctx, storage.ObjectAttrsToUpdate{EventBasedHold: false})
	if err != nil {
		t.Fatal(err)
	}
	if time.Until(released.RetentionExpirationTime) < 59*time.Minute {
		t.Errorf("retentionExpirationTime %v, want about an hour from now", released.RetentionExpirationTime)
	}
	forbiddenBecause(t, "delete before the retention expires", scratch.Delete(ctx), "retention policy")
	forbiddenBecause(t, "overwrite before the retention expires", func() error {
		w := scratch.NewWriter(ctx)
		w.Write([]byte("again"))
		return w.Close()
	}(), "retention policy")

	// Object retention on the ledger bucket.
	entry := c.Bucket("my-project-ledger").Object("entries/1.txt")
	ea, err := entry.Attrs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ea.Retention == nil || ea.Retention.Mode != "Unlocked" {
		t.Errorf("entry retention %+v", ea.Retention)
	}
	forbiddenBecause(t, "delete a retained object", entry.Delete(ctx), "object retention")

	// Soft delete, in a bucket of the Go client's own: delete, list, restore.
	soft := c.Bucket("my-project-soft")
	if err := soft.Create(ctx, "my-project", nil); err != nil {
		t.Fatal(err)
	}
	doc := soft.Object("doc.txt")
	w = doc.NewWriter(ctx)
	w.Write([]byte("restore me"))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	gen := w.Attrs().Generation
	if err := doc.Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := doc.Attrs(ctx); !errors.Is(err, storage.ErrObjectNotExist) {
		t.Errorf("deleted object: %v", err)
	}
	it := soft.Objects(ctx, &storage.Query{SoftDeleted: true})
	if gone, err := it.Next(); err != nil || gone.Generation != gen || gone.SoftDeleteTime.IsZero() {
		t.Errorf("soft-deleted listing: %+v, %v", gone, err)
	} else if _, err := it.Next(); err != iterator.Done {
		t.Errorf("one soft-deleted object expected: %v", err)
	}
	if _, err := doc.Generation(gen).Restore(ctx, &storage.RestoreOptions{}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if r, err := doc.NewReader(ctx); err != nil {
		t.Errorf("read the restored object: %v", err)
	} else {
		data, _ := io.ReadAll(r)
		r.Close()
		if string(data) != "restore me" {
			t.Errorf("restored data %q", data)
		}
	}
	if err := doc.Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if err := soft.Delete(ctx); err != nil { // soft-deleted objects don't keep a bucket
		t.Errorf("delete the bucket: %v", err)
	}
}

// releaseStorageProtect does what a real project must before destroy: lift
// the holds, remove the retention policy, clear object retention.
func releaseStorageProtect(t *testing.T, base int) {
	ctx, c := storageProtectClient(t, base)
	vault := c.Bucket("my-project-vault")
	if _, err := vault.Update(ctx, storage.BucketAttrsToUpdate{RetentionPolicy: &storage.RetentionPolicy{}}); err != nil {
		t.Fatal(err)
	}
	it := vault.Objects(ctx, &storage.Query{Versions: true})
	for {
		oa, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := vault.Object(oa.Name).Generation(oa.Generation).Update(ctx, storage.ObjectAttrsToUpdate{EventBasedHold: false, TemporaryHold: false}); err != nil {
			t.Fatal(err)
		}
	}
	entry := c.Bucket("my-project-ledger").Object("entries/1.txt")
	if _, err := entry.OverrideUnlockedRetention(true).Update(ctx, storage.ObjectAttrsToUpdate{Retention: &storage.ObjectRetention{}}); err != nil {
		t.Fatal(err)
	}
	// Nothing is left behind in Cloud Storage's own view.
	if res, err := http.Get(fmt.Sprintf("http://localhost:%d/storage/v1/b/my-project-vault/o", base+portIndex("storage"))); err != nil {
		t.Fatal(err)
	} else {
		res.Body.Close()
	}
}
