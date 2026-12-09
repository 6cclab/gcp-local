package iamcheck

import (
	"bytes"
	"github.com/6cclab/stackyard/pkg/gcp/delivery"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/genproto/googleapis/type/expr"
)

func policy(bindings ...*iampb.Binding) *iampb.Policy { return &iampb.Policy{Bindings: bindings} }

func bind(role string, members ...string) *iampb.Binding {
	return &iampb.Binding{Role: role, Members: members}
}

var ana = Principal{Member: "user:ana@example.com"}

func TestAllowed(t *testing.T) {
	var e Evaluator
	for _, c := range []struct {
		name string
		p    Principal
		perm string
		pols []*iampb.Policy
		want bool
	}{
		{"role grants its permission", ana, "storage.objects.get", []*iampb.Policy{policy(bind("roles/storage.objectViewer", "user:ana@example.com"))}, true},
		{"role doesn't grant another", ana, "storage.objects.delete", []*iampb.Policy{policy(bind("roles/storage.objectViewer", "user:ana@example.com"))}, false},
		{"other member", ana, "storage.objects.get", []*iampb.Policy{policy(bind("roles/storage.objectViewer", "user:bo@example.com"))}, false},
		{"email case is ignored", ana, "storage.objects.get", []*iampb.Policy{policy(bind("roles/storage.objectViewer", "user:Ana@Example.com"))}, true},
		{"union of ancestors", ana, "storage.objects.get", []*iampb.Policy{policy(), policy(bind("roles/storage.objectViewer", "user:ana@example.com"))}, true},
		{"owner grants everything", ana, "cloudkms.cryptoKeyVersions.useToSign", []*iampb.Policy{policy(bind("roles/owner", "user:ana@example.com"))}, true},
		{"editor can't set policies", ana, "pubsub.topics.setIamPolicy", []*iampb.Policy{policy(bind("roles/editor", "user:ana@example.com"))}, false},
		{"editor can write", ana, "pubsub.topics.publish", []*iampb.Policy{policy(bind("roles/editor", "user:ana@example.com"))}, true},
		{"viewer reads metadata", ana, "secretmanager.secrets.get", []*iampb.Policy{policy(bind("roles/viewer", "user:ana@example.com"))}, true},
		{"viewer can't read secret values", ana, "secretmanager.versions.access", []*iampb.Policy{policy(bind("roles/viewer", "user:ana@example.com"))}, false},
		{"unknown role grants nothing", ana, "storage.objects.get", []*iampb.Policy{policy(bind("projects/p/roles/custom", "user:ana@example.com"))}, false},
		{"expired conditional binding grants nothing", ana, "storage.objects.get", []*iampb.Policy{policy(&iampb.Binding{
			Role: "roles/storage.objectViewer", Members: []string{"user:ana@example.com"}, Condition: &expr.Expr{Expression: "request.time > timestamp('9999-01-01T00:00:00Z')"}}),
		}, false},
		{"allUsers includes anonymous", Principal{}, "storage.objects.get", []*iampb.Policy{policy(bind("roles/storage.objectViewer", "allUsers"))}, true},
		{"allAuthenticatedUsers excludes anonymous", Principal{}, "storage.objects.get", []*iampb.Policy{policy(bind("roles/storage.objectViewer", "allAuthenticatedUsers"))}, false},
		{"allAuthenticatedUsers includes ana", ana, "storage.objects.get", []*iampb.Policy{policy(bind("roles/storage.objectViewer", "allAuthenticatedUsers"))}, true},
		{"domain", ana, "storage.objects.get", []*iampb.Policy{policy(bind("roles/storage.objectViewer", "domain:example.com"))}, true},
		{"other domain", ana, "storage.objects.get", []*iampb.Policy{policy(bind("roles/storage.objectViewer", "domain:example.org"))}, false},
		{"admin passes", Principal{Admin: true}, "anything", nil, true},
		{"service account", Principal{Member: "serviceAccount:w@p.iam.gserviceaccount.com"}, "pubsub.topics.publish",
			[]*iampb.Policy{policy(bind("roles/pubsub.publisher", "serviceAccount:w@p.iam.gserviceaccount.com"))}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := e.Allowed(c.p, c.perm, c.pols...); got != c.want {
				t.Errorf("Allowed = %v, want %v", got, c.want)
			}
		})
	}
}

func TestLegacyProjectMembers(t *testing.T) {
	proj := policy(bind("roles/editor", "user:ana@example.com"))
	e := Evaluator{Project: func(string) *iampb.Policy { return proj }}
	bucket := policy(bind("roles/storage.legacyBucketOwner", "projectEditor:p1", "projectOwner:p1"))
	if !e.Allowed(ana, "storage.objects.create", bucket) {
		t.Error("an editor of the project should own a bucket with the default policy")
	}
	if e.Allowed(Principal{Member: "user:bo@example.com"}, "storage.objects.create", bucket) {
		t.Error("a stranger must not")
	}
}

func TestAncestors(t *testing.T) {
	for _, c := range []struct {
		name  string
		colls []string
		want  []string
	}{
		{"projects/p/locations/l/keyRings/r/cryptoKeys/k/cryptoKeyVersions/1", kmsCollections,
			[]string{"projects/p/locations/l/keyRings/r/cryptoKeys/k", "projects/p/locations/l/keyRings/r", "projects/p"}},
		{"projects/p/secrets/s/versions/latest", secretCollections, []string{"projects/p/secrets/s", "projects/p"}},
		{"projects/p/locations/l/queues/q/tasks/t", queueCollections, []string{"projects/p/locations/l/queues/q", "projects/p"}},
		{"projects/p/locations/l", kmsCollections, []string{"projects/p"}},
		{"projects/p", secretCollections, []string{"projects/p"}},
	} {
		got, ok := ancestors(c.name, c.colls)
		if !ok || !equal(got, c.want) {
			t.Errorf("ancestors(%q) = %v, want %v", c.name, got, c.want)
		}
	}
	if _, ok := ancestors("buckets/b", nil); ok {
		t.Error("a name outside projects/ has no ancestors")
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestPermissionFor(t *testing.T) {
	get := methods["google.iam.v1.IAMPolicy.GetIamPolicy"]
	for name, want := range map[string]string{
		"projects/p/secrets/s":                                   "secretmanager.secrets.getIamPolicy",
		"projects/p/locations/l/keyRings/r":                      "cloudkms.keyRings.getIamPolicy",
		"projects/p/locations/l/keyRings/r/cryptoKeys/k":         "cloudkms.cryptoKeys.getIamPolicy",
		"projects/p/topics/t":                                    "pubsub.topics.getIamPolicy",
		"projects/p/subscriptions/s":                             "pubsub.subscriptions.getIamPolicy",
		"projects/p/serviceAccounts/a@p.iam.gserviceaccount.com": "iam.serviceAccounts.getIamPolicy",
	} {
		if got := get.permissionFor(name); got != want {
			t.Errorf("permissionFor(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestResourceName(t *testing.T) {
	if got := resourceName(&adminpb.PatchServiceAccountRequest{ServiceAccount: &adminpb.ServiceAccount{Name: "projects/p/serviceAccounts/x"}}); got != "projects/p/serviceAccounts/x" {
		t.Errorf("embedded name = %q", got)
	}
	if got := resourceName(&adminpb.CreateServiceAccountRequest{Name: "projects/p", AccountId: "x"}); got != "projects/p" {
		t.Errorf("name = %q", got)
	}
}

func TestTokens(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	tk := NewTokens(func() time.Time { return now }, bytes.NewReader(bytes.Repeat([]byte{7}, 100)))
	for token, want := range map[string]Principal{
		"":                                {},
		"gcp-local:admin":                 {Admin: true},
		"gcp-local:user:ana@example.com":  {Member: "user:ana@example.com"},
		"gcp-local:serviceAccount:a@b.co": {Member: "serviceAccount:a@b.co"},
	} {
		if got, err := tk.Resolve(token); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("Resolve(%q) = %v, %v; want %v", token, got, err, want)
		}
	}
	for _, bad := range []string{"gcp-local", "gcp-local:user:nobody", "gcp-local:group:g@x.co", "ya29.something", "gcp-local-token-unknown", "a.b.c"} {
		if _, err := tk.Resolve(bad); err == nil {
			t.Errorf("Resolve(%q) should fail", bad)
		}
	}
	token, expires, err := tk.Issue("a@p.iam.gserviceaccount.com", time.Hour)
	if err != nil || !expires.Equal(now.Add(time.Hour)) {
		t.Fatalf("Issue = %v, %v", expires, err)
	}
	if p, err := tk.Resolve(token); err != nil || p.Member != "serviceAccount:a@p.iam.gserviceaccount.com" {
		t.Errorf("issued token resolves to %v, %v", p, err)
	}
	now = now.Add(time.Hour)
	if _, err := tk.Resolve(token); err == nil {
		t.Error("an expired token must fail")
	}
}

func TestStorageRoute(t *testing.T) {
	for _, c := range []struct {
		method, url string
		want        []storageCheck
	}{
		{"GET", "/storage/v1/b?project=p1", []storageCheck{{perm: "storage.buckets.list", project: "p1"}}},
		{"POST", "/storage/v1/b?project=p1", []storageCheck{{perm: "storage.buckets.create", project: "p1"}}},
		{"GET", "/storage/v1/b/bk", []storageCheck{{perm: "storage.buckets.get", bucket: "bk"}}},
		{"DELETE", "/storage/v1/b/bk", []storageCheck{{perm: "storage.buckets.delete", bucket: "bk"}}},
		{"GET", "/storage/v1/b/bk/iam", []storageCheck{{perm: "storage.buckets.getIamPolicy", bucket: "bk"}}},
		{"PUT", "/storage/v1/b/bk/iam", []storageCheck{{perm: "storage.buckets.setIamPolicy", bucket: "bk"}}},
		{"GET", "/storage/v1/b/bk/o", []storageCheck{{perm: "storage.objects.list", bucket: "bk"}}},
		{"GET", "/storage/v1/b/bk/o/a%2Fb.txt", []storageCheck{{perm: "storage.objects.get", bucket: "bk", object: "a/b.txt"}}},
		{"DELETE", "/storage/v1/b/bk/o/x", []storageCheck{{perm: "storage.objects.delete", bucket: "bk", object: "x"}}},
		{"PATCH", "/storage/v1/b/bk/o/x", []storageCheck{{perm: "storage.objects.update", bucket: "bk", object: "x"}}},
		{"POST", "/upload/storage/v1/b/bk/o?uploadType=media&name=x", []storageCheck{{perm: "storage.objects.create", bucket: "bk", object: "x"}}},
		{"POST", "/storage/v1/b/a/o/x/rewriteTo/b/z/o/y", []storageCheck{{perm: "storage.objects.get", bucket: "a", object: "x"}, {perm: "storage.objects.create", bucket: "z", object: "y"}}},
		{"GET", "/bk/dir/file.txt", []storageCheck{{perm: "storage.objects.get", bucket: "bk", object: "dir/file.txt"}}},
		{"PUT", "/bk/file.txt", []storageCheck{{perm: "storage.objects.create", bucket: "bk", object: "file.txt"}}},
		{"GET", "/bk/file.txt?X-Goog-Signature=abc", nil},
		{"PUT", "/upload/storage/v1/b/bk/o?uploadType=resumable&upload_id=u1", nil},
		{"GET", "/_gcp-local/health", nil},
		{"POST", "/storage/v1/b/bk/restore?generation=1", []storageCheck{{perm: "storage.buckets.restore", bucket: "bk"}}},
		{"POST", "/storage/v1/b/bk/o/bulkRestore", []storageCheck{{perm: "storage.objects.restore", bucket: "bk"}}},
		{"GET", "/storage/v1/b/bk/operations", []storageCheck{{perm: "storage.bucketOperations.list", bucket: "bk"}}},
		{"GET", "/storage/v1/b/bk/operations/op1", []storageCheck{{perm: "storage.bucketOperations.get", bucket: "bk"}}},
		{"POST", "/storage/v1/b/bk/operations/op1/cancel", []storageCheck{{perm: "storage.bucketOperations.cancel", bucket: "bk"}}},
		{"GET", "/storage/v1/b/bk/folders", []storageCheck{{perm: "storage.folders.list", bucket: "bk"}}},
		{"POST", "/storage/v1/b/bk/folders", []storageCheck{{perm: "storage.folders.create", bucket: "bk"}}},
		{"GET", "/storage/v1/b/bk/folders/a%2F", []storageCheck{{perm: "storage.folders.get", bucket: "bk"}}},
		{"DELETE", "/storage/v1/b/bk/folders/a%2F", []storageCheck{{perm: "storage.folders.delete", bucket: "bk"}}},
		{"POST", "/storage/v1/b/bk/folders/a%2F/renameTo/folders/b%2F", []storageCheck{{perm: "storage.folders.rename", bucket: "bk"}}},
		{"POST", "/storage/v1/b/bk/anywhereCaches", []storageCheck{{perm: "storage.anywhereCaches.create", bucket: "bk"}}},
		{"GET", "/storage/v1/b/bk/anywhereCaches/c1", []storageCheck{{perm: "storage.anywhereCaches.get", bucket: "bk"}}},
		{"POST", "/storage/v1/b/bk/anywhereCaches/c1/pause", []storageCheck{{perm: "storage.anywhereCaches.pause", bucket: "bk"}}},
	} {
		r := httptest.NewRequest(c.method, c.url, nil)
		got, covered := storageRoute(r)
		if covered != (c.want != nil) || (covered && !sameChecks(got, c.want)) {
			t.Errorf("%s %s = %v (covered %v), want %v", c.method, c.url, got, covered, c.want)
		}
	}
}

func sameChecks(a, b []storageCheck) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestBearerToken(t *testing.T) {
	r, _ := http.NewRequest("GET", "/", nil)
	r.Header.Set("Authorization", "Bearer gcp-local:admin")
	if BearerToken(r) != "gcp-local:admin" {
		t.Error("bearer not read")
	}
	r.Header.Set("Authorization", "Basic abc")
	if BearerToken(r) != "" {
		t.Error("basic auth isn't a bearer token")
	}
}

// The roles come from Google's reference (roles.json); these facts were
// read off its pages.
func TestRolesFromGooglesReference(t *testing.T) {
	for _, c := range []struct {
		role, perm string
		want       bool
	}{
		{"roles/pubsub.subscriber", "pubsub.subscriptions.consume", true},
		{"roles/pubsub.subscriber", "pubsub.topics.attachSubscription", true},
		{"roles/pubsub.subscriber", "pubsub.topics.publish", false},
		{"roles/cloudtasks.taskRunner", "cloudtasks.tasks.run", true},
		{"roles/cloudtasks.taskRunner", "cloudtasks.tasks.list", false},
		{"roles/cloudtasks.queueAdmin", "cloudtasks.queues.setIamPolicy", true},
		{"roles/cloudkms.viewer", "cloudkms.keyRings.getIamPolicy", true},
		{"roles/cloudkms.cryptoKeyEncrypter", "cloudkms.cryptoKeyVersions.useToEncrypt", true},
		{"roles/cloudkms.cryptoKeyEncrypter", "cloudkms.cryptoKeyVersions.useToDecrypt", false},
		{"roles/iam.serviceAccountAdmin", "iam.serviceAccounts.actAs", false},
		{"roles/iam.serviceAccountUser", "iam.serviceAccounts.actAs", true},
		{"roles/secretmanager.secretAccessor", "secretmanager.versions.access", true},
		{"roles/storage.objectViewer", "storage.objects.get", true},
		{"roles/storage.objectViewer", "storage.objects.create", false},
		{"roles/storage.objectAdmin", "storage.objects.restore", true},
	} {
		if got := roleHas(c.role, c.perm); got != c.want {
			t.Errorf("%s has %s: %v, want %v", c.role, c.perm, got, c.want)
		}
	}
	if len(rolePermissions) < 100 {
		t.Errorf("only %d roles in roles.json", len(rolePermissions))
	}
}

// roles/viewer reads metadata and the project, never data.
func TestBasicRoles(t *testing.T) {
	for _, p := range []string{"resourcemanager.projects.get", "resourcemanager.projects.getIamPolicy", "secretmanager.secrets.list",
		"pubsub.topics.get", "cloudkms.keyRings.list", "cloudtasks.queues.get", "iam.serviceAccounts.get", "storage.buckets.get"} {
		if !roleHas("roles/viewer", p) {
			t.Errorf("viewer lacks %s", p)
		}
	}
	for _, p := range []string{"secretmanager.versions.access", "storage.objects.get", "cloudkms.cryptoKeyVersions.useToDecrypt",
		"pubsub.subscriptions.consume", "pubsub.topics.publish", "secretmanager.secrets.delete"} {
		if roleHas("roles/viewer", p) {
			t.Errorf("viewer has %s", p)
		}
	}
	if !roleHas("roles/editor", "resourcemanager.projects.get") || !roleHas("roles/editor", "secretmanager.versions.access") ||
		roleHas("roles/editor", "secretmanager.secrets.setIamPolicy") || roleHas("roles/editor", "resourcemanager.projects.setIamPolicy") {
		t.Error("editor")
	}
}

// Cloud Tasks and Cloud Scheduler send delivery.AccessToken for a task's
// OAuth service account; the guard takes it as that account.
func TestDeliveryAccessTokenIsTheServiceAccount(t *testing.T) {
	p, err := NewTokens(nil, nil).Resolve(delivery.AccessToken("cron@my-project.iam.gserviceaccount.com"))
	if err != nil || p.Member != "serviceAccount:cron@my-project.iam.gserviceaccount.com" || p.Admin {
		t.Errorf("%+v %v", p, err)
	}
}

// firebase-tools and the Firebase Admin SDK send the emulators' "owner"
// token to local addresses; it's gcp-local:admin.
func TestOwnerTokenIsAdmin(t *testing.T) {
	p, err := NewTokens(nil, nil).Resolve(OwnerToken)
	if err != nil || !p.Admin {
		t.Errorf("%+v %v", p, err)
	}
	if _, err := NewTokens(nil, nil).Resolve("Owner"); err == nil {
		t.Error("only the exact token is admin")
	}
}
