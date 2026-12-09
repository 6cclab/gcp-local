package iamcheck_test

// Each checked service against Google's client library, with two identities:
// one the policies allow, one they don't. Every service runs in-process on
// its own port behind the Guard, as `stackyard gcp start` runs them.

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	cloudtasks "cloud.google.com/go/cloudtasks/apiv2"
	"cloud.google.com/go/cloudtasks/apiv2/cloudtaskspb"
	iamadmin "cloud.google.com/go/iam/admin/apiv1"
	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	"cloud.google.com/go/iam/apiv1/iampb"
	kms "cloud.google.com/go/kms/apiv1"
	"cloud.google.com/go/kms/apiv1/kmspb"
	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	gcs "cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/hierarchy"
	"github.com/6cclab/stackyard/pkg/gcp/iam"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
	kmssvc "github.com/6cclab/stackyard/pkg/gcp/kms"
	pssvc "github.com/6cclab/stackyard/pkg/gcp/pubsub"
	smsvc "github.com/6cclab/stackyard/pkg/gcp/secretmanager"
	"github.com/6cclab/stackyard/pkg/gcp/storage"
	"github.com/6cclab/stackyard/pkg/gcp/tasks"
	"github.com/6cclab/stackyard/pkg/local"
)

const (
	devProject  = "shop-dev"
	prodProject = "shop-prod"
	orgID       = "123456789012"
	allowed     = "gcp-local:user:allowed@example.com"
	denied      = "gcp-local:user:denied@example.com"
)

type stack struct {
	dir    string
	guard  *iamcheck.Guard
	tokens *iamcheck.Tokens
	iam    *iam.Service
	addr   map[string]string
	now    time.Time
	ps     *pssvc.Service
	hier   *hierarchy.Store
}

func serve(t *testing.T, h http.Handler) string {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == gcplocal.HealthPath {
			json.NewEncoder(w).Encode(local.Health{Status: "ok", PID: os.Getpid()})
			return
		}
		h.ServeHTTP(w, r)
	}))
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

func newStack(t *testing.T) *stack {
	t.Helper()
	dir := t.TempDir()
	s := &stack{dir: dir, addr: map[string]string{}, now: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	store, err := storage.Open(dir, nil)
	must(err)
	t.Cleanup(func() { store.Close() })
	accounts, err := iam.Open(dir, func() time.Time { return s.now })
	must(err)
	t.Cleanup(func() { accounts.Close() })
	s.iam = accounts
	s.hier = hierarchy.Open(hierarchy.Options{StateDir: dir, Organization: gcplocal.OrganizationConfig{ID: orgID, DisplayName: "example.com"},
		Now: func() time.Time { return s.now }})
	t.Cleanup(func() { s.hier.Close() })
	accounts.SetHierarchy(s.hier)
	s.tokens = iamcheck.NewTokens(func() time.Time { return s.now }, nil)
	s.tokens.VerifyJWT = accounts.VerifyJWT
	s.guard = iamcheck.New(iamcheck.Options{StateDir: dir, Tokens: s.tokens, Account: accounts.Account, Bucket: store.BucketPolicy,
		Now: func() time.Time { return s.now }, CustomRoleHas: accounts.CustomRoleHas, DenyPolicies: accounts.DenyPolicies, Hierarchy: s.hier})
	t.Cleanup(func() { s.guard.Close() })

	s.addr["storage"] = serve(t, s.guard.WrapStorage(store.Handler()))

	ps, err := pssvc.Open(dir, nil)
	must(err)
	t.Cleanup(func() { ps.Close() })
	h, err := ps.Handler()
	must(err)
	s.addr["pubsub"] = serve(t, s.guard.Wrap(h))
	s.ps = ps
	ps.PullWait = time.Millisecond // notifications are published before the write returns
	// Bucket notifications, published as the bucket project's Storage agent,
	// as stackyard gcp start wires them.
	store.SetNotifier(ps, "http://"+s.addr["storage"])
	store.SetPublishCheck(func(member, topic string) bool { return s.guard.Allowed(member, "pubsub.topics.publish", topic) })

	sm, err := smsvc.Open(dir, nil)
	must(err)
	t.Cleanup(func() { sm.Close() })
	if h, err = sm.Handler(); err != nil {
		t.Fatal(err)
	}
	s.addr["secretmanager"] = serve(t, s.guard.Wrap(h))

	keys, err := kmssvc.Open(dir, nil)
	must(err)
	t.Cleanup(func() { keys.Close() })
	if h, err = keys.Handler(); err != nil {
		t.Fatal(err)
	}
	s.addr["kms"] = serve(t, s.guard.Wrap(h))

	queues, err := tasks.Open(dir, tasks.Options{})
	must(err)
	t.Cleanup(func() { queues.Close() })
	if h, err = queues.Handler(); err != nil {
		t.Fatal(err)
	}
	s.addr["tasks"] = serve(t, s.guard.Wrap(h))

	if h, err = accounts.Handler(); err != nil {
		t.Fatal(err)
	}
	s.addr["iam"] = serve(t, s.guard.Wrap(h))
	gw := http.NewServeMux()
	gw.Handle("/token", accounts.TokenHandler(s.tokens))
	gw.Handle("/v1/", accounts.CredentialsHandler(s.tokens, s.guard))
	s.addr["gateway"] = serve(t, gw)
	accounts.SetTokenURL("http://" + s.addr["gateway"] + "/token")
	return s
}

// grant puts a binding on a resource's policy (a project's, a secret's...).
func (s *stack) grant(t *testing.T, project, resource, role, member string) {
	t.Helper()
	db, err := gcplocal.OpenProjectDB(s.dir, project)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := iampolicy.Migrate(db); err != nil {
		t.Fatal(err)
	}
	cur, err := iampolicy.Get(db, resource, nil)
	if err != nil {
		t.Fatal(err)
	}
	cur.Bindings = append(cur.Bindings, &iampb.Binding{Role: role, Members: []string{member}})
	cur.Etag = nil
	if _, err := iampolicy.Set(db, resource, cur, nil, nil); err != nil {
		t.Fatal(err)
	}
}

type bearer string

func (b bearer) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	if b == "" {
		return nil, nil
	}
	return map[string]string{"authorization": "Bearer " + string(b)}, nil
}
func (bearer) RequireTransportSecurity() bool { return false }

// opts connects a gRPC client to a service, as the identity (token "" sends
// none).
func (s *stack) opts(service, token string) []option.ClientOption {
	return []option.ClientOption{option.WithEndpoint(s.addr[service]), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
		option.WithGRPCDialOption(grpc.WithPerRPCCredentials(bearer(token)))}
}

func wantCode(t *testing.T, err error, code codes.Code, contains string) {
	t.Helper()
	if status.Code(err) != code || !strings.Contains(err.Error(), contains) {
		t.Fatalf("got %v, want %v containing %q", err, code, contains)
	}
}

func TestSecretManager(t *testing.T) {
	ctx := context.Background()
	s := newStack(t)
	secret := "projects/" + devProject + "/secrets/api-key"
	s.grant(t, devProject, "projects/"+devProject, "roles/secretmanager.admin", "user:admin@example.com")
	admin, err := secretmanager.NewClient(ctx, s.opts("secretmanager", "gcp-local:user:admin@example.com")...)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: "projects/" + devProject, SecretId: "api-key",
		Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: secret, Payload: &secretmanagerpb.SecretPayload{Data: []byte("hunter2")}}); err != nil {
		t.Fatal(err)
	}
	// The accessor role is on the secret itself, not the project.
	s.grant(t, devProject, secret, "roles/secretmanager.secretAccessor", "user:allowed@example.com")

	access := func(token string) error {
		c, err := secretmanager.NewClient(ctx, s.opts("secretmanager", token)...)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_, err = c.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: secret + "/versions/latest"})
		return err
	}
	if err := access(allowed); err != nil {
		t.Fatalf("allowed identity: %v", err)
	}
	wantCode(t, access(denied), codes.PermissionDenied,
		"Permission 'secretmanager.versions.access' denied for resource 'projects/shop-dev/secrets/api-key/versions/latest'")
	wantCode(t, access(""), codes.Unauthenticated, "Bearer gcp-local:user:EMAIL")
	wantCode(t, access("not-a-token"), codes.Unauthenticated, "invalid authentication credentials")
	if err := access(iamcheck.AdminToken); err != nil {
		t.Fatalf("admin token: %v", err)
	}
	// The accessor can read the value but not manage the secret.
	c, _ := secretmanager.NewClient(ctx, s.opts("secretmanager", allowed)...)
	defer c.Close()
	err = c.DeleteSecret(ctx, &secretmanagerpb.DeleteSecretRequest{Name: secret})
	wantCode(t, err, codes.PermissionDenied, "secretmanager.secrets.delete")
}

func TestStorage(t *testing.T) {
	ctx := context.Background()
	s := newStack(t)
	s.grant(t, devProject, "projects/"+devProject, "roles/storage.admin", "user:admin@example.com")

	client := func(token string) *gcs.Client {
		hc := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			if token != "" {
				r.Header.Set("Authorization", "Bearer "+token)
			}
			return http.DefaultTransport.RoundTrip(r)
		})}
		c, err := gcs.NewClient(ctx, option.WithEndpoint("http://"+s.addr["storage"]+"/storage/v1/"), option.WithHTTPClient(hc))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	admin := client("gcp-local:user:admin@example.com")
	if err := admin.Bucket("reports").Create(ctx, devProject, nil); err != nil {
		t.Fatal(err)
	}
	w := admin.Bucket("reports").Object("q4.txt").NewWriter(ctx)
	io.WriteString(w, "numbers")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	// Only the viewer role, only on the bucket.
	s.grant(t, devProject, "projects/_/buckets/reports", "roles/storage.objectViewer", "user:allowed@example.com")

	read := func(token string) error {
		r, err := client(token).Bucket("reports").Object("q4.txt").NewReader(ctx)
		if err == nil {
			defer r.Close()
			_, err = io.ReadAll(r)
		}
		return err
	}
	if err := read(allowed); err != nil {
		t.Fatalf("allowed identity: %v", err)
	}
	err := read(denied)
	if err == nil || !strings.Contains(err.Error(), "does not have storage.objects.get access to the Google Cloud Storage object") {
		t.Fatalf("denied identity: %v", err)
	}
	if err := read(""); err == nil || !strings.Contains(err.Error(), "Anonymous caller does not have storage.objects.get access") {
		t.Fatalf("anonymous: %v", err)
	}
	// The viewer can't write.
	w = client(allowed).Bucket("reports").Object("new.txt").NewWriter(ctx)
	io.WriteString(w, "x")
	if err := w.Close(); err == nil || !strings.Contains(err.Error(), "storage.objects.create") {
		t.Fatalf("viewer upload: %v", err)
	}
	// Making the bucket public lets an anonymous caller read.
	s.grant(t, devProject, "projects/_/buckets/reports", "roles/storage.objectViewer", "allUsers")
	if err := read(""); err != nil {
		t.Fatalf("anonymous read of a public bucket: %v", err)
	}
	// Listing buckets needs storage.buckets.list on the project.
	if _, err := client(denied).Bucket("reports").Attrs(ctx); err == nil || !strings.Contains(err.Error(), "storage.buckets.get") {
		t.Fatalf("bucket get as denied: %v", err)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestKMSAndTasks(t *testing.T) {
	ctx := context.Background()
	s := newStack(t)
	s.grant(t, devProject, "projects/"+devProject, "roles/cloudkms.admin", "user:admin@example.com")
	s.grant(t, devProject, "projects/"+devProject, "roles/cloudtasks.admin", "user:admin@example.com")
	ring := "projects/" + devProject + "/locations/global/keyRings/ring"
	key := ring + "/cryptoKeys/key"
	admin, err := kms.NewKeyManagementClient(ctx, s.opts("kms", "gcp-local:user:admin@example.com")...)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.CreateKeyRing(ctx, &kmspb.CreateKeyRingRequest{Parent: "projects/" + devProject + "/locations/global", KeyRingId: "ring"}); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.CreateCryptoKey(ctx, &kmspb.CreateCryptoKeyRequest{Parent: ring, CryptoKeyId: "key",
		CryptoKey: &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT}}); err != nil {
		t.Fatal(err)
	}
	// The grant is on the key ring: it reaches the key below it.
	s.grant(t, devProject, ring, "roles/cloudkms.cryptoKeyEncrypter", "user:allowed@example.com")
	enc := func(token string) error {
		c, err := kms.NewKeyManagementClient(ctx, s.opts("kms", token)...)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_, err = c.Encrypt(ctx, &kmspb.EncryptRequest{Name: key, Plaintext: []byte("x")})
		return err
	}
	if err := enc(allowed); err != nil {
		t.Fatalf("encrypter: %v", err)
	}
	wantCode(t, enc(denied), codes.PermissionDenied, "Permission 'cloudkms.cryptoKeyVersions.useToEncrypt' denied on resource")
	// An encrypter can't decrypt.
	c, _ := kms.NewKeyManagementClient(ctx, s.opts("kms", allowed)...)
	defer c.Close()
	_, err = c.Decrypt(ctx, &kmspb.DecryptRequest{Name: key, Ciphertext: []byte("x")})
	wantCode(t, err, codes.PermissionDenied, "useToDecrypt")

	// Cloud Tasks: the enqueuer role on the queue.
	queue := "projects/" + devProject + "/locations/europe-west1/queues/jobs"
	tadmin, err := cloudtasks.NewClient(ctx, s.opts("tasks", "gcp-local:user:admin@example.com")...)
	if err != nil {
		t.Fatal(err)
	}
	defer tadmin.Close()
	if _, err := tadmin.CreateQueue(ctx, &cloudtaskspb.CreateQueueRequest{Parent: "projects/" + devProject + "/locations/europe-west1",
		Queue: &cloudtaskspb.Queue{Name: queue}}); err != nil {
		t.Fatal(err)
	}
	s.grant(t, devProject, queue, "roles/cloudtasks.enqueuer", "user:allowed@example.com")
	enqueue := func(token string) error {
		c, err := cloudtasks.NewClient(ctx, s.opts("tasks", token)...)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_, err = c.CreateTask(ctx, &cloudtaskspb.CreateTaskRequest{Parent: queue, Task: &cloudtaskspb.Task{
			MessageType: &cloudtaskspb.Task_HttpRequest{HttpRequest: &cloudtaskspb.HttpRequest{Url: "http://localhost:1/x"}}}})
		return err
	}
	if err := enqueue(allowed); err != nil {
		t.Fatalf("enqueuer: %v", err)
	}
	wantCode(t, enqueue(denied), codes.PermissionDenied, `lacks IAM permission "cloudtasks.tasks.create"`)
}

// TestPubSubAcrossProjects: the topic is in shop-dev, the worker's service
// account and its subscription in shop-prod.
func TestPubSubAcrossProjects(t *testing.T) {
	ctx := context.Background()
	s := newStack(t)
	const worker = "gcp-local:serviceAccount:worker@shop-prod.iam.gserviceaccount.com"
	s.grant(t, devProject, "projects/"+devProject, "roles/pubsub.admin", "user:admin@example.com")
	s.grant(t, prodProject, "projects/"+prodProject, "roles/pubsub.admin", "user:admin@example.com")
	topic := "projects/" + devProject + "/topics/orders"
	other := "projects/" + devProject + "/topics/audit"

	pub := s.pubsub(t, "gcp-local:user:admin@example.com")
	defer pub.Close()
	for _, n := range []string{topic, other} {
		if _, err := pub.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: n}); err != nil {
			t.Fatal(err)
		}
	}
	// The worker may publish to orders only, and attach a subscription to it.
	s.grant(t, devProject, topic, "roles/pubsub.publisher", "serviceAccount:worker@shop-prod.iam.gserviceaccount.com")
	s.grant(t, devProject, topic, "roles/pubsub.subscriber", "serviceAccount:worker@shop-prod.iam.gserviceaccount.com")
	// In its own project the worker may create and consume subscriptions.
	s.grant(t, prodProject, "projects/"+prodProject, "roles/pubsub.editor", "serviceAccount:worker@shop-prod.iam.gserviceaccount.com")

	wp := s.pubsub(t, worker)
	defer wp.Close()
	ws := s.pubsub(t, worker)
	defer ws.Close()

	var err error
	msg := []*pubsubpb.PubsubMessage{{Data: []byte("hi")}}
	if _, err := wp.TopicAdminClient.Publish(ctx, &pubsubpb.PublishRequest{Topic: topic, Messages: msg}); err != nil {
		t.Fatalf("publish to the granted topic: %v", err)
	}
	_, err = wp.TopicAdminClient.Publish(ctx, &pubsubpb.PublishRequest{Topic: other, Messages: msg})
	wantCode(t, err, codes.PermissionDenied, "User not authorized to perform this action")

	sub := "projects/" + prodProject + "/subscriptions/orders-worker"
	if _, err := ws.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{Name: sub, Topic: topic}); err != nil {
		t.Fatalf("subscription in shop-prod on the shop-dev topic: %v", err)
	}
	if _, err := ws.SubscriptionAdminClient.Pull(ctx, &pubsubpb.PullRequest{Subscription: sub, MaxMessages: 1}); err != nil {
		t.Fatalf("pull: %v", err)
	}
	// No right to attach to the other topic, though the project lets it create subscriptions.
	_, err = ws.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{Name: "projects/" + prodProject + "/subscriptions/audit-worker", Topic: other})
	wantCode(t, err, codes.PermissionDenied, "not authorized")
	// A stranger can't consume it.
	st := s.pubsub(t, denied)
	defer st.Close()
	_, err = st.SubscriptionAdminClient.Pull(ctx, &pubsubpb.PullRequest{Subscription: sub, MaxMessages: 1})
	wantCode(t, err, codes.PermissionDenied, "not authorized")

	// Streaming pull, which Receive uses: the worker gets the message, the
	// stranger is refused.
	if _, err := wp.TopicAdminClient.Publish(ctx, &pubsubpb.PublishRequest{Topic: topic, Messages: []*pubsubpb.PubsubMessage{{Data: []byte("streamed")}}}); err != nil {
		t.Fatal(err)
	}
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second) // backstop
	var got string
	err = ws.Subscriber(sub).Receive(rctx, func(_ context.Context, m *pubsub.Message) {
		got = string(m.Data)
		m.Ack()
		cancel()
	})
	cancel()
	if err != nil || got != "streamed" {
		t.Fatalf("the worker's streaming pull: %q %v", got, err)
	}
	rctx, cancel = context.WithTimeout(ctx, 30*time.Second) // backstop
	defer cancel()
	err = st.Subscriber(sub).Receive(rctx, func(context.Context, *pubsub.Message) { t.Error("the stranger received a message") })
	wantCode(t, err, codes.PermissionDenied, "not authorized")
}

// TestServiceAccountTokens: the identity of a service account reaches the
// services through generateAccessToken and through a key file.
func TestServiceAccountTokens(t *testing.T) {
	ctx := context.Background()
	s := newStack(t)
	s.grant(t, devProject, "projects/"+devProject, "roles/iam.serviceAccountAdmin", "user:admin@example.com")
	s.grant(t, devProject, "projects/"+devProject, "roles/iam.serviceAccountKeyAdmin", "user:admin@example.com")
	adm, err := iamadmin.NewIamClient(ctx, s.opts("iam", "gcp-local:user:admin@example.com")...)
	if err != nil {
		t.Fatal(err)
	}
	defer adm.Close()
	sa, err := adm.CreateServiceAccount(ctx, &adminpb.CreateServiceAccountRequest{Name: "projects/" + devProject, AccountId: "reader"})
	if err != nil {
		t.Fatal(err)
	}
	// A caller without a binding can't create accounts.
	nobody, _ := iamadmin.NewIamClient(ctx, s.opts("iam", denied)...)
	defer nobody.Close()
	_, err = nobody.CreateServiceAccount(ctx, &adminpb.CreateServiceAccountRequest{Name: "projects/" + devProject, AccountId: "intruder"})
	wantCode(t, err, codes.PermissionDenied, "Permission 'iam.serviceAccounts.create' denied on resource (or it may not exist).")

	s.grant(t, devProject, "projects/"+devProject, "roles/pubsub.viewer", "serviceAccount:"+sa.Email)

	// generateAccessToken needs the Token Creator role on the account.
	gen := func(token string) (int, string) {
		req, _ := http.NewRequest("POST", "http://"+s.addr["gateway"]+"/v1/projects/-/serviceAccounts/"+url.PathEscape(sa.Email)+":generateAccessToken", strings.NewReader(`{"scope":["x"]}`))
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	if code, body := gen(denied); code != 403 || !strings.Contains(body, "iam.serviceAccounts.getAccessToken") {
		t.Fatalf("without the role: %d %s", code, body)
	}
	s.grant(t, devProject, "projects/"+devProject+"/serviceAccounts/"+sa.Email, "roles/iam.serviceAccountTokenCreator", "user:allowed@example.com")
	code, body := gen(allowed)
	if code != 200 {
		t.Fatalf("with the role: %d %s", code, body)
	}
	var tok struct{ AccessToken string }
	json.Unmarshal([]byte(body), &tok)
	// The token is the account's identity: it can list topics (viewer), not publish.
	pc := s.pubsub(t, tok.AccessToken)
	defer pc.Close()
	if _, err := pc.TopicAdminClient.GetTopic(ctx, &pubsubpb.GetTopicRequest{Topic: "projects/" + devProject + "/topics/none"}); status.Code(err) == codes.PermissionDenied || status.Code(err) == codes.Unauthenticated {
		t.Fatalf("a viewer's get was refused: %v", err)
	}
	_, err = pc.TopicAdminClient.Publish(ctx, &pubsubpb.PublishRequest{Topic: "projects/" + devProject + "/topics/none", Messages: []*pubsubpb.PubsubMessage{{Data: []byte("x")}}})
	wantCode(t, err, codes.PermissionDenied, "not authorized")
	// Past its lifetime the token stops working.
	s.now = s.now.Add(2 * time.Hour)
	_, err = pc.TopicAdminClient.Publish(ctx, &pubsubpb.PublishRequest{Topic: "projects/" + devProject + "/topics/none", Messages: []*pubsubpb.PubsubMessage{{Data: []byte("x")}}})
	wantCode(t, err, codes.Unauthenticated, "invalid authentication credentials")
	s.now = s.now.Add(-2 * time.Hour)

	// A key file: its token_uri is gcp-local's, and a signed JWT is exchanged for a token.
	key, err := adm.CreateServiceAccountKey(ctx, &adminpb.CreateServiceAccountKeyRequest{Name: sa.Name})
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		PrivateKeyID string `json:"private_key_id"`
		PrivateKey   string `json:"private_key"`
		ClientEmail  string `json:"client_email"`
		TokenURI     string `json:"token_uri"`
	}
	if err := json.Unmarshal(key.PrivateKeyData, &file); err != nil {
		t.Fatal(err)
	}
	if want := "http://" + s.addr["gateway"] + "/token"; file.TokenURI != want {
		t.Fatalf("token_uri = %q, want %q", file.TokenURI, want)
	}
	assertion := signJWT(t, file.PrivateKey, file.PrivateKeyID, file.ClientEmail, s.now.Add(time.Hour))
	res, err := http.PostForm(file.TokenURI, url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {assertion}})
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	if res.StatusCode != 200 || out.AccessToken == "" || out.ExpiresIn != 3600 {
		t.Fatalf("token exchange: %d %+v", res.StatusCode, out)
	}
	if p, err := s.tokens.Resolve(out.AccessToken); err != nil || p.Member != "serviceAccount:"+sa.Email {
		t.Fatalf("the exchanged token is %v, %v", p, err)
	}
	// The same JWT works as a bearer token (the self-signed form).
	if p, err := s.tokens.Resolve(assertion); err != nil || p.Member != "serviceAccount:"+sa.Email {
		t.Fatalf("the self-signed JWT is %v, %v", p, err)
	}
	// A JWT for the wrong key, or past its expiry, is refused; so is a disabled key.
	if _, err := s.tokens.Resolve(signJWT(t, file.PrivateKey, file.PrivateKeyID, file.ClientEmail, s.now.Add(-time.Minute))); err == nil {
		t.Error("an expired JWT was accepted")
	}
	tampered := assertion[:len(assertion)-4] + "AAAA"
	if _, err := s.tokens.Resolve(tampered); err == nil {
		t.Error("a JWT with a bad signature was accepted")
	}
	if err := adm.DisableServiceAccountKey(ctx, &adminpb.DisableServiceAccountKeyRequest{Name: key.Name}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.tokens.Resolve(assertion); err == nil {
		t.Error("a JWT signed with a disabled key was accepted")
	}
}

func signJWT(t *testing.T, privatePEM, kid, email string, exp time.Time) string {
	t.Helper()
	block, _ := pem.Decode([]byte(privatePEM))
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	signing := enc(map[string]string{"alg": "RS256", "typ": "JWT", "kid": kid}) + "." +
		enc(map[string]any{"iss": email, "sub": email, "aud": "https://example", "exp": exp.Unix()})
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(nil, k.(*rsa.PrivateKey), crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// pubsub connects a Pub/Sub client as the identity.
func (s *stack) pubsub(t *testing.T, token string) *pubsub.Client {
	t.Helper()
	c, err := pubsub.NewClient(context.Background(), devProject, s.opts("pubsub", token)...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// testIamPermissions answers with what the caller holds, checked as the
// requests needing those permissions are.
func TestTestIamPermissions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute) // backstop: a lock held across the check would hang
	defer cancel()
	s := newStack(t)
	const admin = "gcp-local:user:admin@example.com"
	for _, role := range []string{"roles/secretmanager.admin", "roles/storage.admin", "roles/iam.serviceAccountAdmin"} {
		s.grant(t, devProject, "projects/"+devProject, role, "user:admin@example.com")
	}
	same := func(got []string, want ...string) bool { return strings.Join(got, ",") == strings.Join(want, ",") }

	// Secret Manager, over gRPC.
	secret := "projects/" + devProject + "/secrets/api-key"
	sm := func(token string) *secretmanager.Client {
		c, err := secretmanager.NewClient(ctx, s.opts("secretmanager", token)...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	if _, err := sm(admin).CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: "projects/" + devProject, SecretId: "api-key",
		Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}}}}}); err != nil {
		t.Fatal(err)
	}
	s.grant(t, devProject, secret, "roles/secretmanager.secretAccessor", "user:allowed@example.com")
	asked := []string{"secretmanager.versions.access", "secretmanager.secrets.delete"}
	for token, want := range map[string][]string{allowed: {"secretmanager.versions.access"}, denied: nil, iamcheck.AdminToken: asked, admin: asked} {
		res, err := sm(token).TestIamPermissions(ctx, &iampb.TestIamPermissionsRequest{Resource: secret, Permissions: asked})
		if err != nil || !same(res.GetPermissions(), want...) {
			t.Errorf("secret, as %s: %v %v, want %v", token, res.GetPermissions(), err, want)
		}
	}

	// Cloud Storage, over its JSON API.
	gs := func(token string) *gcs.Client {
		hc := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			r.Header.Set("Authorization", "Bearer "+token)
			return http.DefaultTransport.RoundTrip(r)
		})}
		c, err := gcs.NewClient(ctx, option.WithEndpoint("http://"+s.addr["storage"]+"/storage/v1/"), option.WithHTTPClient(hc))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	if err := gs(admin).Bucket("reports").Create(ctx, devProject, nil); err != nil {
		t.Fatal(err)
	}
	s.grant(t, devProject, "projects/_/buckets/reports", "roles/storage.objectViewer", "user:allowed@example.com")
	got, err := gs(allowed).Bucket("reports").IAM().TestPermissions(ctx, []string{"storage.objects.get", "storage.objects.delete"})
	if err != nil || !same(got, "storage.objects.get") {
		t.Errorf("bucket, as the viewer: %v %v", got, err)
	}

	// IAM: a service account (the guard looks accounts up in the IAM
	// service while answering).
	adm, err := iamadmin.NewIamClient(ctx, s.opts("iam", admin)...)
	if err != nil {
		t.Fatal(err)
	}
	defer adm.Close()
	sa, err := adm.CreateServiceAccount(ctx, &adminpb.CreateServiceAccountRequest{Name: "projects/" + devProject, AccountId: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	saName := "projects/" + devProject + "/serviceAccounts/" + sa.Email
	s.grant(t, devProject, saName, "roles/iam.serviceAccountTokenCreator", "user:allowed@example.com")
	ia, err := iamadmin.NewIamClient(ctx, s.opts("iam", allowed)...)
	if err != nil {
		t.Fatal(err)
	}
	defer ia.Close()
	tr, err := ia.TestIamPermissions(ctx, &iampb.TestIamPermissionsRequest{Resource: saName, Permissions: []string{"iam.serviceAccounts.getAccessToken", "iam.serviceAccounts.delete"}})
	if err != nil || !same(tr.GetPermissions(), "iam.serviceAccounts.getAccessToken") {
		t.Errorf("service account, as the token creator: %v %v", tr.GetPermissions(), err)
	}
}

// A bucket in one project notifies a topic in another: Cloud Storage refuses
// the notification until the bucket project's Storage agent may publish to
// the topic, and drops notifications once that grant is gone.
func TestBucketNotificationAcrossProjects(t *testing.T) {
	ctx := context.Background()
	s := newStack(t)
	const admin = "gcp-local:admin"
	topic := "projects/" + prodProject + "/topics/media"
	sub := "projects/" + prodProject + "/subscriptions/media-reader"
	agent := "serviceAccount:service-" + gcplocal.ProjectNumber(devProject) + "@gs-project-accounts.iam.gserviceaccount.com"

	pub := s.pubsub(t, admin)
	defer pub.Close()
	if _, err := pub.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: topic}); err != nil {
		t.Fatal(err)
	}
	if _, err := pub.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{Name: sub, Topic: topic}); err != nil {
		t.Fatal(err)
	}
	hc := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		r.Header.Set("Authorization", "Bearer "+admin)
		return http.DefaultTransport.RoundTrip(r)
	})}
	gc, err := gcs.NewClient(ctx, option.WithEndpoint("http://"+s.addr["storage"]+"/storage/v1/"), option.WithHTTPClient(hc))
	if err != nil {
		t.Fatal(err)
	}
	defer gc.Close()
	bucket := gc.Bucket("cms-media")
	if err := bucket.Create(ctx, devProject, nil); err != nil {
		t.Fatal(err)
	}
	notify := func() error {
		_, err := bucket.AddNotification(ctx, &gcs.Notification{TopicProjectID: prodProject, TopicID: "media", PayloadFormat: gcs.JSONPayload})
		return err
	}
	upload := func(name string) {
		t.Helper()
		w := bucket.Object(name).NewWriter(ctx)
		w.Write([]byte("x"))
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	received := func() []string {
		t.Helper()
		res, err := s.ps.Pull(ctx, &pubsubpb.PullRequest{Subscription: sub, MaxMessages: 10})
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, m := range res.ReceivedMessages {
			names = append(names, m.Message.Attributes["objectId"])
			s.ps.Acknowledge(ctx, &pubsubpb.AcknowledgeRequest{Subscription: sub, AckIds: []string{m.AckId}})
		}
		return names
	}

	// Even an admin can't add it while the agent can't publish.
	var gerr *googleapi.Error
	if err := notify(); !errors.As(err, &gerr) || gerr.Code != 403 || !strings.Contains(gerr.Message, strings.TrimPrefix(agent, "serviceAccount:")) {
		t.Fatalf("without the grant: %v", err)
	}
	s.grant(t, prodProject, topic, "roles/pubsub.publisher", agent)
	if err := notify(); err != nil {
		t.Fatalf("with the grant: %v", err)
	}
	upload("a.jpg")
	if got := received(); len(got) != 1 || got[0] != "a.jpg" {
		t.Errorf("delivered: %v", got)
	}

	// The grant removed: notifications are dropped.
	db, err := gcplocal.OpenProjectDB(s.dir, prodProject)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := iampolicy.Set(db, topic, &iampb.Policy{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	db.Close()
	upload("b.jpg")
	if got := received(); len(got) != 0 {
		t.Errorf("delivered without the grant: %v", got)
	}
}
