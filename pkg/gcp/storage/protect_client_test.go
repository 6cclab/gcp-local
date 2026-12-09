package storage

// Data protection through the real Go client: retention, holds, object
// retention, soft delete and encryption keys. Time is the emulator's stepped
// clock; nothing here waits.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/kms/apiv1/kmspb"
	gcs "cloud.google.com/go/storage"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/kms"
)

// noSoftDelete turns soft delete off, so a test sees a delete as a delete.
var noSoftDelete = &gcs.SoftDeletePolicy{}

func writeErr(obj *gcs.ObjectHandle, data string, configure func(*gcs.Writer)) error {
	w := obj.NewWriter(context.Background())
	if configure != nil {
		configure(w)
	}
	if _, err := w.Write([]byte(data)); err != nil {
		return err
	}
	return w.Close()
}

// readErr opens an object for reading and returns the error. A reader that
// opens anyway is closed: an open response would hold the test server up.
func readErr(ctx context.Context, obj *gcs.ObjectHandle) error {
	r, err := obj.NewReader(ctx)
	if err == nil {
		r.Close()
	}
	return err
}

// wantForbidden checks err is GCS's 403 and says why.
func wantForbidden(t *testing.T, err error, contains string) {
	t.Helper()
	if httpCode(err) != 403 || !strings.Contains(err.Error(), contains) {
		t.Errorf("want 403 containing %q, got %v", contains, err)
	}
}

func listNames(t *testing.T, b *gcs.BucketHandle, q *gcs.Query) []*gcs.ObjectAttrs {
	t.Helper()
	var out []*gcs.ObjectAttrs
	it := b.Objects(context.Background(), q)
	for {
		oa, err := it.Next()
		if err == iterator.Done {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, oa)
	}
}

func TestClientBucketRetentionPolicy(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	created := e.clock.Now()
	b := e.client.Bucket("kept")
	if err := b.Create(ctx, testProject, &gcs.BucketAttrs{
		RetentionPolicy:  &gcs.RetentionPolicy{RetentionPeriod: 24 * time.Hour},
		SoftDeletePolicy: noSoftDelete,
	}); err != nil {
		t.Fatal(err)
	}
	attrs, err := b.Attrs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rp := attrs.RetentionPolicy; rp == nil || rp.RetentionPeriod != 24*time.Hour || !rp.EffectiveTime.Equal(created) || rp.IsLocked {
		t.Fatalf("retention policy %+v", rp)
	}

	obj := b.Object("report")
	oa := write(t, obj, []byte("v1"), nil)
	if want := created.Add(24 * time.Hour); !oa.RetentionExpirationTime.Equal(want) {
		t.Errorf("retentionExpirationTime %v, want %v", oa.RetentionExpirationTime, want)
	}

	// Neither delete nor overwrite before the expiry, to the second.
	e.clock.Advance(24*time.Hour - time.Second)
	wantForbidden(t, obj.Delete(ctx), "is subject to bucket's retention policy and cannot be deleted, overwritten or archived until "+formatTime(oa.RetentionExpirationTime))
	wantForbidden(t, writeErr(obj, "v2", nil), "retention policy")
	if got := read(t, obj); string(got) != "v1" {
		t.Errorf("object after refused overwrite: %q", got)
	}
	e.clock.Advance(time.Second)
	if err := obj.Delete(ctx); err != nil {
		t.Errorf("delete at expiry: %v", err)
	}
}

func TestClientLockRetentionPolicy(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	b := e.client.Bucket("locked")
	if err := b.Create(ctx, testProject, &gcs.BucketAttrs{RetentionPolicy: &gcs.RetentionPolicy{RetentionPeriod: time.Hour}}); err != nil {
		t.Fatal(err)
	}
	attrs, _ := b.Attrs(ctx)

	// The metageneration condition is required, and must match.
	if err := b.If(gcs.BucketConditions{MetagenerationMatch: attrs.MetaGeneration + 1}).LockRetentionPolicy(ctx); httpCode(err) != 412 {
		t.Errorf("lock with a stale metageneration: %v", err)
	}
	if err := b.If(gcs.BucketConditions{MetagenerationMatch: attrs.MetaGeneration}).LockRetentionPolicy(ctx); err != nil {
		t.Fatal(err)
	}
	locked, _ := b.Attrs(ctx)
	if !locked.RetentionPolicy.IsLocked || locked.MetaGeneration != attrs.MetaGeneration+1 {
		t.Errorf("after lock: %+v, metageneration %d", locked.RetentionPolicy, locked.MetaGeneration)
	}

	// Locked: it can grow, not shrink or go.
	_, err := b.Update(ctx, gcs.BucketAttrsToUpdate{RetentionPolicy: &gcs.RetentionPolicy{RetentionPeriod: 30 * time.Minute}})
	wantForbidden(t, err, "locked")
	_, err = b.Update(ctx, gcs.BucketAttrsToUpdate{RetentionPolicy: &gcs.RetentionPolicy{}})
	wantForbidden(t, err, "locked")
	grown, err := b.Update(ctx, gcs.BucketAttrsToUpdate{RetentionPolicy: &gcs.RetentionPolicy{RetentionPeriod: 2 * time.Hour}})
	if err != nil {
		t.Fatal(err)
	}
	if rp := grown.RetentionPolicy; rp.RetentionPeriod != 2*time.Hour || !rp.IsLocked {
		t.Errorf("grown policy %+v", rp)
	}
}

func TestClientUnlockedRetentionPolicyCanChange(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	b := e.client.Bucket("unlocked")
	if err := b.Create(ctx, testProject, &gcs.BucketAttrs{RetentionPolicy: &gcs.RetentionPolicy{RetentionPeriod: time.Hour}, SoftDeletePolicy: noSoftDelete}); err != nil {
		t.Fatal(err)
	}
	if err := b.If(gcs.BucketConditions{MetagenerationMatch: 99}).LockRetentionPolicy(ctx); httpCode(err) != 412 {
		t.Fatal(err)
	}
	obj := b.Object("o")
	write(t, obj, []byte("x"), nil)
	e.clock.Advance(time.Minute)
	short, err := b.Update(ctx, gcs.BucketAttrsToUpdate{RetentionPolicy: &gcs.RetentionPolicy{RetentionPeriod: time.Minute}})
	if err != nil {
		t.Fatal(err)
	}
	if !short.RetentionPolicy.EffectiveTime.Equal(e.clock.Now()) {
		t.Errorf("effectiveTime after a change: %v", short.RetentionPolicy.EffectiveTime)
	}
	// A shorter period covers objects already there, from their creation.
	if err := obj.Delete(ctx); err != nil {
		t.Errorf("delete under the shortened policy: %v", err)
	}
	if _, err := b.Update(ctx, gcs.BucketAttrsToUpdate{RetentionPolicy: &gcs.RetentionPolicy{}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := b.Attrs(ctx); got.RetentionPolicy != nil {
		t.Errorf("policy after removal: %+v", got.RetentionPolicy)
	}
}

func TestClientHolds(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	b := e.bucket(t, "held", &gcs.BucketAttrs{SoftDeletePolicy: noSoftDelete})

	// A temporary hold stops delete and overwrite until it is released.
	obj := b.Object("temp")
	write(t, obj, []byte("x"), func(w *gcs.Writer) { w.TemporaryHold = true })
	wantForbidden(t, obj.Delete(ctx), "is under active Temporary hold and cannot be deleted, overwritten or archived until hold is removed.")
	wantForbidden(t, writeErr(obj, "y", nil), "Temporary hold")
	if _, err := obj.Update(ctx, gcs.ObjectAttrsToUpdate{TemporaryHold: false}); err != nil {
		t.Fatal(err)
	}
	if err := obj.Delete(ctx); err != nil {
		t.Errorf("delete after release: %v", err)
	}

	// A copy starts with the source's metadata, not its hold.
	held := b.Object("held")
	write(t, held, []byte("x"), func(w *gcs.Writer) { w.TemporaryHold = true; w.ContentType = "text/plain" })
	cp, err := b.Object("copy").CopierFrom(held).Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cp.TemporaryHold || cp.ContentType != "text/plain" {
		t.Errorf("copy: hold %v, content type %q", cp.TemporaryHold, cp.ContentType)
	}
	if err := b.Object("copy").Delete(ctx); err != nil {
		t.Errorf("delete the copy: %v", err)
	}

	// An event-based hold set on the object, likewise.
	ev := b.Object("event")
	write(t, ev, []byte("x"), func(w *gcs.Writer) { w.EventBasedHold = true })
	wantForbidden(t, ev.Delete(ctx), "Event-Based hold")
}

func TestClientDefaultEventBasedHoldRestartsRetention(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	b := e.client.Bucket("evented")
	if err := b.Create(ctx, testProject, &gcs.BucketAttrs{
		RetentionPolicy:  &gcs.RetentionPolicy{RetentionPeriod: time.Hour},
		SoftDeletePolicy: noSoftDelete,
	}); err != nil {
		t.Fatal(err)
	}
	// The Go client sets the default hold on update, not on create.
	if attrs, err := b.Update(ctx, gcs.BucketAttrsToUpdate{DefaultEventBasedHold: true}); err != nil || !attrs.DefaultEventBasedHold {
		t.Fatalf("defaultEventBasedHold: %+v, %v", attrs, err)
	}
	obj := b.Object("record")
	oa := write(t, obj, []byte("x"), nil)
	if !oa.EventBasedHold || !oa.RetentionExpirationTime.IsZero() {
		t.Fatalf("new object: eventBasedHold %v, expiry %v (the clock hasn't started)", oa.EventBasedHold, oa.RetentionExpirationTime)
	}

	// The retention period passes with the hold on: it makes no difference.
	e.clock.Advance(3 * time.Hour)
	wantForbidden(t, obj.Delete(ctx), "Event-Based hold")

	// Releasing the hold starts the clock then, not at creation.
	released, err := obj.Update(ctx, gcs.ObjectAttrsToUpdate{EventBasedHold: false})
	if err != nil {
		t.Fatal(err)
	}
	if want := e.clock.Now().Add(time.Hour); !released.RetentionExpirationTime.Equal(want) {
		t.Errorf("expiry after release %v, want %v", released.RetentionExpirationTime, want)
	}
	wantForbidden(t, obj.Delete(ctx), "retention policy")
	e.clock.Advance(time.Hour)
	if err := obj.Delete(ctx); err != nil {
		t.Errorf("delete an hour after the release: %v", err)
	}
}

func TestClientObjectRetention(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	b := e.client.Bucket("lockbox").SetObjectRetention(true)
	if err := b.Create(ctx, testProject, &gcs.BucketAttrs{SoftDeletePolicy: noSoftDelete}); err != nil {
		t.Fatal(err)
	}
	if attrs, _ := b.Attrs(ctx); attrs.ObjectRetentionMode != "Enabled" {
		t.Fatalf("objectRetention mode %q", attrs.ObjectRetentionMode)
	}
	until := func(d time.Duration) *gcs.ObjectRetention {
		return &gcs.ObjectRetention{Mode: "Unlocked", RetainUntil: e.clock.Now().Add(d)}
	}

	// Unlocked: nothing deletes it, unless the request overrides.
	a := b.Object("a")
	oa := write(t, a, []byte("x"), func(w *gcs.Writer) { w.Retention = until(time.Hour) })
	if oa.Retention == nil || oa.Retention.Mode != "Unlocked" || !oa.Retention.RetainUntil.Equal(e.clock.Now().Add(time.Hour)) {
		t.Fatalf("retention %+v", oa.Retention)
	}
	wantForbidden(t, a.Delete(ctx), "is subject to object retention")
	wantForbidden(t, writeErr(a, "y", nil), "object retention")
	_, err := a.Update(ctx, gcs.ObjectAttrsToUpdate{Retention: &gcs.ObjectRetention{}})
	wantForbidden(t, err, "overrideUnlockedRetention")
	if _, err := a.OverrideUnlockedRetention(true).Update(ctx, gcs.ObjectAttrsToUpdate{Retention: &gcs.ObjectRetention{}}); err != nil {
		t.Fatalf("remove retention with override: %v", err)
	}
	if err := a.Delete(ctx); err != nil {
		t.Errorf("delete once the retention is removed: %v", err)
	}

	// Reducing unlocked retention takes the override; extending doesn't.
	c := b.Object("c")
	write(t, c, []byte("x"), func(w *gcs.Writer) { w.Retention = until(time.Hour) })
	_, err = c.Update(ctx, gcs.ObjectAttrsToUpdate{Retention: until(time.Minute)})
	wantForbidden(t, err, "overrideUnlockedRetention")
	if _, err := c.Update(ctx, gcs.ObjectAttrsToUpdate{Retention: until(2 * time.Hour)}); err != nil {
		t.Errorf("extend: %v", err)
	}
	if _, err := c.OverrideUnlockedRetention(true).Update(ctx, gcs.ObjectAttrsToUpdate{Retention: until(time.Minute)}); err != nil {
		t.Errorf("reduce with override: %v", err)
	}

	// Locked: only extended, and the override doesn't open it.
	l := b.Object("l")
	write(t, l, []byte("x"), func(w *gcs.Writer) {
		w.Retention = &gcs.ObjectRetention{Mode: "Locked", RetainUntil: e.clock.Now().Add(time.Hour)}
	})
	_, err = l.OverrideUnlockedRetention(true).Update(ctx, gcs.ObjectAttrsToUpdate{
		Retention: &gcs.ObjectRetention{Mode: "Locked", RetainUntil: e.clock.Now().Add(time.Minute)}})
	wantForbidden(t, err, "locked")
	_, err = l.OverrideUnlockedRetention(true).Update(ctx, gcs.ObjectAttrsToUpdate{Retention: &gcs.ObjectRetention{}})
	wantForbidden(t, err, "locked")
	wantForbidden(t, l.Delete(ctx), "object retention")
	if _, err := l.Update(ctx, gcs.ObjectAttrsToUpdate{
		Retention: &gcs.ObjectRetention{Mode: "Locked", RetainUntil: e.clock.Now().Add(2 * time.Hour)}}); err != nil {
		t.Errorf("extend locked: %v", err)
	}
	e.clock.Advance(time.Hour)
	wantForbidden(t, l.Delete(ctx), "object retention")
	e.clock.Advance(time.Hour)
	if err := l.Delete(ctx); err != nil {
		t.Errorf("delete after retention: %v", err)
	}

	// Only buckets that turned it on take it.
	plain := e.bucket(t, "plain-bucket", nil)
	err = writeErr(plain.Object("x"), "x", func(w *gcs.Writer) { w.Retention = until(time.Hour) })
	if httpCode(err) != 400 || !strings.Contains(err.Error(), "object retention enabled") {
		t.Errorf("retention on a bucket without it: %v", err)
	}
}

func TestClientObjectRetentionAllowsArchiving(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	b := e.client.Bucket("versioned-lock").SetObjectRetention(true)
	if err := b.Create(ctx, testProject, &gcs.BucketAttrs{VersioningEnabled: true, SoftDeletePolicy: noSoftDelete}); err != nil {
		t.Fatal(err)
	}
	obj := b.Object("o")
	oa := write(t, obj, []byte("x"), func(w *gcs.Writer) {
		w.Retention = &gcs.ObjectRetention{Mode: "Locked", RetainUntil: e.clock.Now().Add(time.Hour)}
	})
	// Making it noncurrent is allowed; deleting that generation isn't.
	if err := obj.Delete(ctx); err != nil {
		t.Errorf("archive: %v", err)
	}
	wantForbidden(t, obj.Generation(oa.Generation).Delete(ctx), "object retention")
}

func TestClientSoftDelete(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	b := e.client.Bucket("soft")
	if err := b.Create(ctx, testProject, nil); err != nil {
		t.Fatal(err)
	}
	attrs, _ := b.Attrs(ctx)
	if sd := attrs.SoftDeletePolicy; sd == nil || sd.RetentionDuration != 7*24*time.Hour {
		t.Fatalf("default soft delete policy %+v", sd)
	}
	blobs := func() int {
		entries, _ := os.ReadDir(filepath.Join(e.dir, "projects", testProject, "storage", "soft"))
		return len(entries)
	}

	obj := b.Object("doc")
	v1 := write(t, obj, []byte("precious"), func(w *gcs.Writer) { w.ContentType = "text/plain" })
	deletedAt := e.clock.Now()
	if err := obj.Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := obj.Attrs(ctx); !errors.Is(err, gcs.ErrObjectNotExist) {
		t.Errorf("a soft-deleted object is gone from the live view: %v", err)
	}
	if live := listNames(t, b, nil); len(live) != 0 {
		t.Errorf("live listing: %d objects", len(live))
	}
	if all := listNames(t, b, &gcs.Query{Versions: true}); len(all) != 0 {
		t.Errorf("versions listing: %d objects", len(all))
	}

	soft := listNames(t, b, &gcs.Query{SoftDeleted: true})
	if len(soft) != 1 || soft[0].Generation != v1.Generation {
		t.Fatalf("soft-deleted listing: %+v", soft)
	}
	if !soft[0].SoftDeleteTime.Equal(deletedAt) || !soft[0].HardDeleteTime.Equal(deletedAt.Add(7*24*time.Hour)) {
		t.Errorf("softDeleteTime %v, hardDeleteTime %v", soft[0].SoftDeleteTime, soft[0].HardDeleteTime)
	}
	if got, err := obj.Generation(v1.Generation).SoftDeleted().Attrs(ctx); err != nil || got.Size != 8 {
		t.Errorf("soft-deleted attrs: %+v, %v", got, err)
	}

	// Restore brings it back as a new generation, with the data.
	e.clock.Advance(time.Hour)
	if _, err := obj.Restore(ctx, &gcs.RestoreOptions{}); httpCode(err) != 400 {
		t.Errorf("restore without a generation: %v", err)
	}
	restored, err := obj.Generation(v1.Generation).Restore(ctx, &gcs.RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if restored.Generation == v1.Generation || !restored.SoftDeleteTime.IsZero() || !restored.Created.Equal(e.clock.Now()) {
		t.Errorf("restored %+v", restored)
	}
	if got := read(t, obj); string(got) != "precious" {
		t.Errorf("restored data %q", got)
	}
	if left := listNames(t, b, &gcs.Query{SoftDeleted: true}); len(left) != 0 {
		t.Errorf("still soft-deleted after restore: %d", len(left))
	}
	if blobs() != 1 {
		t.Errorf("blobs after restore: %d", blobs())
	}
	if _, err := obj.Generation(restored.Generation).Restore(ctx, &gcs.RestoreOptions{}); !errors.Is(err, gcs.ErrObjectNotExist) {
		t.Errorf("restoring a live generation: %v", err)
	}
}

func TestClientSoftDeletePurgesOnTheClock(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	b := e.bucket(t, "purged", nil)
	obj := b.Object("doc")
	v1 := write(t, obj, []byte("x"), nil)
	if err := obj.Delete(ctx); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(7*24*time.Hour - time.Second)
	if got := listNames(t, b, &gcs.Query{SoftDeleted: true}); len(got) != 1 {
		t.Fatalf("a second before the hard delete: %d soft-deleted", len(got))
	}
	e.clock.Advance(time.Second)
	if got := listNames(t, b, &gcs.Query{SoftDeleted: true}); len(got) != 0 {
		t.Errorf("at the hard delete time: %d soft-deleted", len(got))
	}
	if _, err := obj.Generation(v1.Generation).Restore(ctx, &gcs.RestoreOptions{}); !errors.Is(err, gcs.ErrObjectNotExist) {
		t.Errorf("restore after the purge: %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(e.dir, "projects", testProject, "storage", "purged")); len(entries) != 0 {
		t.Errorf("blobs left after the purge: %d", len(entries))
	}
}

func TestClientSoftDeletePolicyChangesAreNotRetroactive(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	b := e.bucket(t, "policy", nil)
	write(t, b.Object("a"), []byte("x"), nil)
	b.Object("a").Delete(ctx)
	if _, err := b.Update(ctx, gcs.BucketAttrsToUpdate{SoftDeletePolicy: &gcs.SoftDeletePolicy{RetentionDuration: 30 * 24 * time.Hour}}); err != nil {
		t.Fatal(err)
	}
	write(t, b.Object("b"), []byte("x"), nil)
	b.Object("b").Delete(ctx)
	e.clock.Advance(8 * 24 * time.Hour)
	got := listNames(t, b, &gcs.Query{SoftDeleted: true})
	if len(got) != 1 || got[0].Name != "b" {
		t.Errorf("after 8 days: %+v (a kept its 7 days, b has 30)", got)
	}

	_, err := b.Update(ctx, gcs.BucketAttrsToUpdate{SoftDeletePolicy: &gcs.SoftDeletePolicy{RetentionDuration: 24 * time.Hour}})
	if httpCode(err) != 400 {
		t.Errorf("one day of soft delete: %v", err)
	}
}

func TestClientSoftDeleteMeetsOverwritesVersionsAndBucketDelete(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)

	// An overwrite soft-deletes the generation it replaces.
	b := e.bucket(t, "overwrites", nil)
	v1 := write(t, b.Object("o"), []byte("one"), nil)
	e.clock.Advance(time.Second)
	write(t, b.Object("o"), []byte("two"), nil)
	if got := listNames(t, b, &gcs.Query{SoftDeleted: true}); len(got) != 1 || got[0].Generation != v1.Generation {
		t.Errorf("soft-deleted after overwrite: %+v", got)
	}
	// Restoring over a live object replaces it, which is soft-deleted in turn.
	if _, err := b.Object("o").Generation(v1.Generation).Restore(ctx, &gcs.RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, b.Object("o")); string(got) != "one" {
		t.Errorf("live after restore: %q", got)
	}
	if got := listNames(t, b, &gcs.Query{SoftDeleted: true}); len(got) != 1 {
		t.Errorf("the replaced live object should be soft-deleted: %d", len(got))
	}

	// With versioning, a live delete archives; deleting a noncurrent version soft-deletes it.
	vb := e.bucket(t, "versioned-soft", &gcs.BucketAttrs{VersioningEnabled: true})
	g1 := write(t, vb.Object("o"), []byte("x"), nil)
	vb.Object("o").Delete(ctx)
	if got := listNames(t, vb, &gcs.Query{SoftDeleted: true}); len(got) != 0 {
		t.Errorf("archived version listed as soft-deleted: %d", len(got))
	}
	if err := vb.Object("o").Generation(g1.Generation).Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if got := listNames(t, vb, &gcs.Query{SoftDeleted: true}); len(got) != 1 {
		t.Errorf("soft-deleted noncurrent version: %d", len(got))
	}

	// A bucket with only soft-deleted objects can be deleted, and takes them along.
	nb := e.bucket(t, "emptied", nil)
	write(t, nb.Object("o"), []byte("x"), nil)
	nb.Object("o").Delete(ctx)
	if err := nb.Delete(ctx); err != nil {
		t.Errorf("delete bucket holding only soft-deleted objects: %v", err)
	}
}

// ---- Customer-managed keys ----

type keyEnv struct {
	kms *kms.Service
	key string // crypto key name
	ver string // its first version
}

// withKMS starts a Cloud KMS next to the emulator with an encryption key the
// project's storage service agent may use (when shared).
func withKMS(t *testing.T, e *emulator, shared bool) keyEnv {
	t.Helper()
	ctx := context.Background()
	k, err := kms.Open(t.TempDir(), e.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { k.Close() })
	ring := "projects/" + testProject + "/locations/us/keyRings/ring"
	if _, err := k.CreateKeyRing(ctx, &kmspb.CreateKeyRingRequest{Parent: "projects/" + testProject + "/locations/us", KeyRingId: "ring"}); err != nil {
		t.Fatal(err)
	}
	key, err := k.CreateCryptoKey(ctx, &kmspb.CreateCryptoKeyRequest{Parent: ring, CryptoKeyId: "data",
		CryptoKey: &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT}})
	if err != nil {
		t.Fatal(err)
	}
	if shared {
		agent := "serviceAccount:service-" + gcplocal.ProjectNumber(testProject) + "@gs-project-accounts.iam.gserviceaccount.com"
		if _, err := k.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: key.Name,
			Policy: &iampb.Policy{Bindings: []*iampb.Binding{{Role: kms.EncrypterRole, Members: []string{agent}}}}}); err != nil {
			t.Fatal(err)
		}
	}
	e.svc.SetKeys(k)
	return keyEnv{kms: k, key: key.Name, ver: key.Name + "/cryptoKeyVersions/1"}
}

func (k keyEnv) setVersionState(t *testing.T, s kmspb.CryptoKeyVersion_CryptoKeyVersionState) {
	t.Helper()
	if _, err := k.kms.UpdateCryptoKeyVersion(context.Background(), &kmspb.UpdateCryptoKeyVersionRequest{
		CryptoKeyVersion: &kmspb.CryptoKeyVersion{Name: k.ver, State: s}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"state"}}}); err != nil {
		t.Fatal(err)
	}
}

func TestClientCMEK(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	k := withKMS(t, e, true)

	// A bucket default key, and an object with its own.
	b := e.bucket(t, "cmek", &gcs.BucketAttrs{Encryption: &gcs.BucketEncryption{DefaultKMSKeyName: k.key}})
	if attrs, _ := b.Attrs(ctx); attrs.Encryption == nil || attrs.Encryption.DefaultKMSKeyName != k.key {
		t.Fatalf("bucket encryption %+v", attrs.Encryption)
	}
	byDefault := write(t, b.Object("default"), []byte("a"), nil)
	if byDefault.KMSKeyName != k.ver {
		t.Errorf("default key recorded as %q, want the version %q", byDefault.KMSKeyName, k.ver)
	}
	own := write(t, b.Object("own"), []byte("b"), func(w *gcs.Writer) { w.KMSKeyName = k.key })
	if own.KMSKeyName != k.ver {
		t.Errorf("object key recorded as %q", own.KMSKeyName)
	}
	if got := read(t, b.Object("own")); string(got) != "b" {
		t.Errorf("read %q", got)
	}

	// A disabled key version fails reads and writes, with GCS's error.
	k.setVersionState(t, kmspb.CryptoKeyVersion_DISABLED)
	err := readErr(ctx, b.Object("own"))
	if httpCode(err) != 400 || !strings.Contains(err.Error(), "Cloud KMS key is disabled, destroyed, or scheduled to be destroyed.") {
		t.Errorf("read with a disabled key: %v", err)
	}
	if err := writeErr(b.Object("new"), "c", nil); httpCode(err) != 400 {
		t.Errorf("write with a disabled key: %v", err)
	}
	if attrs, err := b.Object("own").Attrs(ctx); err != nil || attrs.KMSKeyName != k.ver {
		t.Errorf("metadata stays readable: %+v, %v", attrs, err)
	}
	k.setVersionState(t, kmspb.CryptoKeyVersion_ENABLED)
	if got := read(t, b.Object("own")); string(got) != "b" {
		t.Errorf("read after enabling %q", got)
	}

	// Destroyed: the same.
	if _, err := k.kms.DestroyCryptoKeyVersion(ctx, &kmspb.DestroyCryptoKeyVersionRequest{Name: k.ver}); err != nil {
		t.Fatal(err)
	}
	if err := readErr(ctx, b.Object("own")); httpCode(err) != 400 {
		t.Errorf("read with a destroyed key: %v", err)
	}

	// Rewrites to another key work through the copier too.
	if _, err := b.Object("own").CopierFrom(b.Object("own")).Run(ctx); httpCode(err) != 400 {
		t.Errorf("copy of an object whose key is destroyed: %v", err)
	}
}

func TestClientCMEKNeedsAKeyThatExistsAndIsShared(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	k := withKMS(t, e, false)

	err := e.client.Bucket("nokey").Create(ctx, testProject, &gcs.BucketAttrs{Encryption: &gcs.BucketEncryption{
		DefaultKMSKeyName: "projects/" + testProject + "/locations/us/keyRings/ring/cryptoKeys/missing"}})
	if httpCode(err) != 400 || !strings.Contains(err.Error(), "doesn't exist") {
		t.Errorf("a key that doesn't exist: %v", err)
	}
	err = e.client.Bucket("noshare").Create(ctx, testProject, &gcs.BucketAttrs{Encryption: &gcs.BucketEncryption{DefaultKMSKeyName: k.key}})
	wantForbidden(t, err, "Permission denied on Cloud KMS key")
	if !strings.Contains(err.Error(), "gs-project-accounts.iam.gserviceaccount.com") {
		t.Errorf("the error should name the service agent to grant: %v", err)
	}

	// The same for an object's own key.
	b := e.bucket(t, "plain-keys", nil)
	err = writeErr(b.Object("o"), "x", func(w *gcs.Writer) { w.KMSKeyName = k.key })
	wantForbidden(t, err, "Permission denied on Cloud KMS key")

	// Sharing it fixes that.
	agent := "serviceAccount:service-" + gcplocal.ProjectNumber(testProject) + "@gs-project-accounts.iam.gserviceaccount.com"
	if _, err := k.kms.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: k.key,
		Policy: &iampb.Policy{Bindings: []*iampb.Binding{{Role: kms.EncrypterRole, Members: []string{agent}}}}}); err != nil {
		t.Fatal(err)
	}
	if err := writeErr(b.Object("o"), "x", func(w *gcs.Writer) { w.KMSKeyName = k.key }); err != nil {
		t.Errorf("write with a shared key: %v", err)
	}
}

// ---- Customer-supplied keys ----

func TestClientCSEK(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	b := e.bucket(t, "csek", nil)
	key := []byte("0123456789abcdef0123456789abcdef")
	other := []byte("fedcba9876543210fedcba9876543210")

	obj := b.Object("secret").Key(key)
	oa := write(t, obj, []byte("hidden"), nil)
	if oa.CustomerKeySHA256 == "" {
		t.Error("the object should show the key's hash")
	}

	if got := read(t, obj); string(got) != "hidden" {
		t.Errorf("read with the key %q", got)
	}
	err := readErr(ctx, b.Object("secret"))
	if httpCode(err) != 400 || !strings.Contains(err.Error(), "customer-supplied encryption key") {
		t.Errorf("read without the key: %v", err)
	}
	err = readErr(ctx, b.Object("secret").Key(other))
	if httpCode(err) != 400 {
		t.Errorf("read with the wrong key: %v", err)
	}
	// Metadata needs no key.
	if attrs, err := b.Object("secret").Attrs(ctx); err != nil || attrs.CustomerKeySHA256 != oa.CustomerKeySHA256 {
		t.Errorf("metadata without the key: %+v, %v", attrs, err)
	}

	// A key on a plain object is refused too.
	write(t, b.Object("plain"), []byte("open"), nil)
	if err := readErr(ctx, b.Object("plain").Key(key)); httpCode(err) != 400 {
		t.Errorf("a key on an unencrypted object: %v", err)
	}

	// A copy needs the source key, and can use a new one.
	if _, err := b.Object("copy").CopierFrom(b.Object("secret")).Run(ctx); httpCode(err) != 400 {
		t.Errorf("copy without the source key: %v", err)
	}
	cp := b.Object("copy").Key(other).CopierFrom(b.Object("secret").Key(key))
	if _, err := cp.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if got := read(t, b.Object("copy").Key(other)); string(got) != "hidden" {
		t.Errorf("copy read %q", got)
	}
}

// Protection lives in the database, so a restart keeps it.
func TestClientProtectionSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	dir, clock := t.TempDir(), newStepClock()
	e := startEmulator(t, dir, clock)
	b := e.client.Bucket("durable")
	if err := b.Create(ctx, testProject, &gcs.BucketAttrs{RetentionPolicy: &gcs.RetentionPolicy{RetentionPeriod: time.Hour}}); err != nil {
		t.Fatal(err)
	}
	write(t, b.Object("kept"), []byte("x"), func(w *gcs.Writer) { w.TemporaryHold = true })
	write(t, b.Object("gone"), []byte("x"), nil)
	e.stop()

	e = startEmulator(t, dir, clock)
	b = e.client.Bucket("durable")
	wantForbidden(t, b.Object("kept").Delete(ctx), "Temporary hold")
	wantForbidden(t, b.Object("gone").Delete(ctx), "retention policy")
	clock.Advance(2 * time.Hour)
	if err := b.Object("gone").Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if got := listNames(t, b, &gcs.Query{SoftDeleted: true}); len(got) != 1 || got[0].Name != "gone" {
		t.Errorf("soft-deleted after restart: %+v", got)
	}
}

// gcp-local's own writes (a log sink's hourly file, written again for each
// entry) replace the object without keeping a copy, soft-deleted or
// noncurrent, so a busy log doesn't fill the disk with copies.
func TestWriteObjectKeepsNoCopies(t *testing.T) {
	e := newEmulator(t)
	b := e.bucket(t, "sink", nil) // soft delete on, as by default
	for _, line := range []string{"a\n", "a\nb\n", "a\nb\nc\n"} {
		if err := e.svc.WriteObject("sink", "log.json", "application/json", strings.NewReader(line)); err != nil {
			t.Fatal(err)
		}
	}
	if got := listNames(t, b, &gcs.Query{SoftDeleted: true}); len(got) != 0 {
		t.Errorf("%d soft-deleted copies", len(got))
	}
	if got := listNames(t, b, &gcs.Query{Versions: true}); len(got) != 1 {
		t.Errorf("%d generations", len(got))
	}
	if entries, _ := os.ReadDir(filepath.Join(e.dir, "projects", testProject, "storage", "sink")); len(entries) != 1 {
		t.Errorf("%d blobs on disk", len(entries))
	}
}
