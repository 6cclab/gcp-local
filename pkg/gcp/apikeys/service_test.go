package apikeys

import (
	"errors"
	"strings"
	"testing"
	"time"

	api "cloud.google.com/go/apikeys/apiv2"
	pb "cloud.google.com/go/apikeys/apiv2/apikeyspb"
	"github.com/googleapis/gax-go/v2/apierror"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/rest/resttest"
)

func noError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func httpCode(err error) int {
	var apiErr *apierror.APIError
	if errors.As(err, &apiErr) {
		return apiErr.HTTPCode()
	}
	return 0
}

func newClient(t *testing.T) *api.Client {
	t.Helper()
	now := time.Unix(1700000000, 0).UTC()
	s := Open(t.TempDir(), func() time.Time { return now })
	t.Cleanup(func() { noError(t, s.Close()) })
	h, err := s.Handler()
	noError(t, err)
	c, err := api.NewRESTClient(t.Context(), option.WithEndpoint("http://local"), option.WithHTTPClient(resttest.Client(h)), option.WithoutAuthentication())
	noError(t, err)
	t.Cleanup(func() { c.Close() })
	return c
}

func TestKeyLifecycle(t *testing.T) {
	c := newClient(t)
	ctx := t.Context()
	const parent = "projects/test-project/locations/global"
	name := "projects/" + gcplocal.ProjectNumber("test-project") + "/locations/global/keys/places-dev"

	restrictions := &pb.Restrictions{
		ClientRestrictions: &pb.Restrictions_BrowserKeyRestrictions{BrowserKeyRestrictions: &pb.BrowserKeyRestrictions{AllowedReferrers: []string{"https://example.com/*"}}},
		ApiTargets:         []*pb.ApiTarget{{Service: "places.googleapis.com"}},
	}
	op, err := c.CreateKey(ctx, &pb.CreateKeyRequest{Parent: parent, KeyId: "places-dev", Key: &pb.Key{DisplayName: "Places", Restrictions: restrictions}})
	noError(t, err)
	key, err := op.Wait(ctx)
	noError(t, err)
	if key.Name != name || key.Uid == "" || key.Etag == "" || !strings.HasPrefix(key.KeyString, "AIza") || len(key.KeyString) != 39 ||
		key.DisplayName != "Places" || key.Restrictions.GetBrowserKeyRestrictions().GetAllowedReferrers()[0] != "https://example.com/*" {
		t.Fatalf("created key: %v", key)
	}

	// Get leaves the key string out; GetKeyString returns it. The project ID
	// works in names as well as the number.
	got, err := c.GetKey(ctx, &pb.GetKeyRequest{Name: "projects/test-project/locations/global/keys/places-dev"})
	noError(t, err)
	if got.Name != name || got.KeyString != "" || got.Uid != key.Uid {
		t.Fatalf("get: %v", got)
	}
	s, err := c.GetKeyString(ctx, &pb.GetKeyStringRequest{Name: name})
	noError(t, err)
	if s.KeyString != key.KeyString {
		t.Fatalf("key string %q, want %q", s.KeyString, key.KeyString)
	}

	op2, err := c.UpdateKey(ctx, &pb.UpdateKeyRequest{Key: &pb.Key{Name: name, DisplayName: "Places (dev)"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
	noError(t, err)
	updated, err := op2.Wait(ctx)
	noError(t, err)
	if updated.DisplayName != "Places (dev)" || updated.Etag == key.Etag || updated.Restrictions.GetApiTargets()[0].Service != "places.googleapis.com" {
		t.Fatalf("updated: %v", updated)
	}
	if _, err := c.UpdateKey(ctx, &pb.UpdateKeyRequest{Key: &pb.Key{Name: name, KeyString: "x"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"key_string"}}}); httpCode(err) != 400 {
		t.Fatalf("update of key_string: %v", err)
	}
	if _, err := c.CreateKey(ctx, &pb.CreateKeyRequest{Parent: parent, KeyId: "places-dev", Key: &pb.Key{}}); httpCode(err) != 409 {
		t.Fatalf("duplicate: %v", err)
	}

	// A generated ID when the request names none.
	op3, err := c.CreateKey(ctx, &pb.CreateKeyRequest{Parent: parent, Key: &pb.Key{}})
	noError(t, err)
	other, err := op3.Wait(ctx)
	noError(t, err)

	del, err := c.DeleteKey(ctx, &pb.DeleteKeyRequest{Name: name})
	noError(t, err)
	deleted, err := del.Wait(ctx)
	noError(t, err)
	if deleted.DeleteTime == nil {
		t.Fatalf("deleted: %v", deleted)
	}
	if _, err := c.GetKey(ctx, &pb.GetKeyRequest{Name: name}); httpCode(err) != 404 {
		t.Fatalf("get after delete: %v", err)
	}
	live, err := c.ListKeys(ctx, &pb.ListKeysRequest{Parent: parent}).Next()
	noError(t, err)
	if live.Name != other.Name {
		t.Fatalf("list: %v", live)
	}
	all := c.ListKeys(ctx, &pb.ListKeysRequest{Parent: parent, ShowDeleted: true})
	n := 0
	for _, err := all.Next(); err == nil; _, err = all.Next() {
		n++
	}
	if n != 2 {
		t.Fatalf("list with deleted: %d keys", n)
	}

	un, err := c.UndeleteKey(ctx, &pb.UndeleteKeyRequest{Name: name})
	noError(t, err)
	restored, err := un.Wait(ctx)
	noError(t, err)
	if restored.DeleteTime != nil {
		t.Fatalf("undeleted: %v", restored)
	}
	if _, err := c.GetKey(ctx, &pb.GetKeyRequest{Name: name}); err != nil {
		t.Fatalf("get after undelete: %v", err)
	}
}

func TestOperationPoll(t *testing.T) {
	c := newClient(t)
	ctx := t.Context()
	op, err := c.CreateKey(ctx, &pb.CreateKeyRequest{Parent: "projects/test-project/locations/global", KeyId: "k", Key: &pb.Key{}})
	noError(t, err)
	if !strings.HasPrefix(op.Name(), "operations/akmf.test-project.") {
		t.Fatalf("operation name %q", op.Name())
	}
	polled := c.CreateKeyOperation(op.Name())
	key, err := polled.Poll(ctx)
	noError(t, err)
	if !polled.Done() || key.GetName() == "" {
		t.Fatalf("polled operation: done %v, key %v", polled.Done(), key)
	}
	if _, err := c.CreateKeyOperation("operations/akmf.test-project.missing").Poll(ctx); httpCode(err) != 404 {
		t.Fatalf("missing operation: %v", err)
	}
	if _, err := c.CreateKey(ctx, &pb.CreateKeyRequest{Parent: "projects/test-project/locations/us-central1", Key: &pb.Key{}}); httpCode(err) != 400 {
		t.Fatalf("regional parent: %v", err)
	}
}
