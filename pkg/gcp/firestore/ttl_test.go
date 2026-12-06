package firestore

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/firestore/apiv1/admin/adminpb"
)

// A TTL policy deletes the documents whose timestamp has passed, on the
// service's clock, through the emulator's API.
func TestTTLSweep(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(now.UnixNano())
	e := openWith(t, t.TempDir(), func(o *Options) { o.Now = func() time.Time { return time.Unix(0, clock.Load()) } })
	c := e.client("my-project")
	a := e.adminClient()
	const group = "projects/my-project/databases/(default)/collectionGroups/sessions"

	// Nothing to delete while the emulator isn't running: the sweep doesn't start it.
	if n, err := e.svc.ExpireDocuments(ctx); n != 0 || err != nil || e.svc.emulatorAddr() != "" {
		t.Fatalf("sweep before the emulator runs: %d %v", n, err)
	}

	set := func(path string, data map[string]any) {
		t.Helper()
		if _, err := c.Doc(path).Set(ctx, data); err != nil {
			t.Fatal(err)
		}
	}
	set("sessions/old", map[string]any{"expireAt": now.Add(-time.Minute)})
	set("sessions/later", map[string]any{"expireAt": now.Add(time.Hour)})
	set("sessions/not-a-time", map[string]any{"expireAt": "yesterday"})
	set("sessions/no-field", map[string]any{"user": "u1"})
	set("users/u1/sessions/nested", map[string]any{"expireAt": now.Add(-time.Hour)})                        // the same collection group
	set("sessions/exempt", map[string]any{"expireAt": now.Add(time.Hour), "priority": now.Add(-time.Hour)}) // a field with settings of its own but no TTL
	set("carts/old", map[string]any{"expireAt": now.Add(-time.Hour)})                                       // no policy on carts

	// No policy yet: nothing is deleted.
	if n, err := e.svc.ExpireDocuments(ctx); n != 0 || err != nil {
		t.Fatalf("sweep without a policy: %d %v", n, err)
	}

	ttl := func(on bool) {
		t.Helper()
		f := &adminpb.Field{Name: group + "/fields/expireAt"}
		if on {
			f.TtlConfig = &adminpb.Field_TtlConfig{}
		}
		op, err := a.UpdateField(ctx, &adminpb.UpdateFieldRequest{Field: f})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := op.Wait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	ttl(true)
	// A field with other settings but no TTL isn't swept.
	op, err := a.UpdateField(ctx, &adminpb.UpdateFieldRequest{Field: &adminpb.Field{Name: group + "/fields/priority", IndexConfig: &adminpb.Field_IndexConfig{}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}

	const docs = "projects/my-project/databases/(default)/documents/"
	e.svc.mu.Lock()
	e.svc.dirty = map[string]bool{} // what the setup wrote is no matter: the sweep must mark it itself
	e.svc.mu.Unlock()
	n, err := e.svc.ExpireDocuments(ctx)
	if err != nil || n != 2 {
		t.Fatalf("first sweep: %d %v", n, err)
	}
	e.emu.mu.Lock()
	deleted := append([]string(nil), e.emu.deleted...)
	for _, kept := range []string{"sessions/later", "sessions/exempt", "sessions/not-a-time", "sessions/no-field", "carts/old"} {
		if e.emu.docs[docs+kept] == nil {
			t.Errorf("%s was deleted", kept)
		}
	}
	e.emu.mu.Unlock()
	if len(deleted) != 2 || !contains(deleted, docs+"sessions/old") || !contains(deleted, docs+"users/u1/sessions/nested") {
		t.Errorf("deleted through the emulator: %v", deleted)
	}
	e.svc.mu.Lock()
	dirty := e.svc.dirty["projects/my-project/databases/(default)"]
	e.svc.mu.Unlock()
	if !dirty {
		t.Error("the deletes didn't mark the database for saving")
	}

	// Time passes: the two documents an hour away expire. The clock decides,
	// not the wall clock.
	now = now.Add(time.Hour)
	clock.Store(now.UnixNano())
	if n, err := e.svc.ExpireDocuments(ctx); err != nil || n != 2 {
		t.Fatalf("sweep an hour later: %d %v", n, err)
	}
	if n, err := e.svc.ExpireDocuments(ctx); err != nil || n != 0 {
		t.Fatalf("a second sweep at the same time: %d %v", n, err)
	}

	// Without the policy, documents stay.
	set("sessions/after", map[string]any{"expireAt": now.Add(-time.Hour)})
	ttl(false)
	if n, err := e.svc.ExpireDocuments(ctx); err != nil || n != 0 {
		t.Fatalf("sweep after the policy was removed: %d %v", n, err)
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
