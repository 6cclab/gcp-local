package iam

// These tests drive the emulator with the real Go admin client (gRPC) and
// with REST calls shaped like Terraform's, against one server.

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	admin "cloud.google.com/go/iam/admin/apiv1"
	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

const project = "projects/my-project"

type emulator struct {
	svc    *Service
	srv    *httptest.Server
	client *admin.IamClient
}

func startEmulator(t *testing.T, dir string) *emulator {
	t.Helper()
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	svc, err := Open(dir, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	return startEmulatorWith(t, svc)
}

// startEmulatorWith serves a service and connects a client to it.
func startEmulatorWith(t *testing.T, svc *Service) *emulator {
	t.Helper()
	h, err := svc.Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	c, err := admin.NewIamClient(context.Background(),
		option.WithEndpoint(srv.Listener.Addr().String()),
		option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c.Close()
		srv.Close()
		svc.Close()
	})
	return &emulator{svc, srv, c}
}

func (e *emulator) rest(t *testing.T, method, path, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	var out map[string]any
	json.Unmarshal(data, &out)
	return res.StatusCode, out
}

func TestServiceAccounts(t *testing.T) {
	ctx := context.Background()
	e := startEmulator(t, t.TempDir())
	sa, err := e.client.CreateServiceAccount(ctx, &adminpb.CreateServiceAccountRequest{
		Name: project, AccountId: "app-runner",
		ServiceAccount: &adminpb.ServiceAccount{DisplayName: "App runner"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sa.Email != "app-runner@my-project.iam.gserviceaccount.com" || len(sa.UniqueId) != 21 || sa.Name != project+"/serviceAccounts/"+sa.Email {
		t.Errorf("created %v", sa)
	}
	if _, err := e.client.CreateServiceAccount(ctx, &adminpb.CreateServiceAccountRequest{Name: project, AccountId: "app-runner"}); status.Code(err) != codes.AlreadyExists {
		t.Errorf("duplicate: %v", err)
	}
	if _, err := e.client.CreateServiceAccount(ctx, &adminpb.CreateServiceAccountRequest{Name: project, AccountId: "x"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("short ID: %v", err)
	}

	// Found by email in any project ("-") and by unique ID.
	for _, name := range []string{"projects/-/serviceAccounts/" + sa.Email, project + "/serviceAccounts/" + sa.UniqueId} {
		got, err := e.client.GetServiceAccount(ctx, &adminpb.GetServiceAccountRequest{Name: name})
		if err != nil || got.Email != sa.Email {
			t.Errorf("get %s: %v %v", name, got, err)
		}
	}

	upd, err := e.client.PatchServiceAccount(ctx, &adminpb.PatchServiceAccountRequest{
		ServiceAccount: &adminpb.ServiceAccount{Name: sa.Name, Description: "Runs the app"},
		UpdateMask:     &fieldmaskpb.FieldMask{Paths: []string{"description"}},
	})
	if err != nil || upd.Description != "Runs the app" || upd.DisplayName != "App runner" || string(upd.Etag) == string(sa.Etag) {
		t.Errorf("patch: %v %v", upd, err)
	}

	var emails []string
	it := e.client.ListServiceAccounts(ctx, &adminpb.ListServiceAccountsRequest{Name: project})
	for {
		a, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		emails = append(emails, a.Email)
	}
	if len(emails) != 1 {
		t.Errorf("list %v", emails)
	}

	// The IAM policy on the account, over REST as Terraform reads it.
	code, p := e.rest(t, "POST", "/v1/"+sa.Name+":setIamPolicy", `{"policy":{"bindings":[{"role":"roles/iam.serviceAccountUser","members":["user:dev@example.com"]}]}}`)
	if code != 200 || len(p["bindings"].([]any)) != 1 {
		t.Fatalf("setIamPolicy: %d %v", code, p)
	}
	code, p = e.rest(t, "POST", "/v1/projects/-/serviceAccounts/"+sa.UniqueId+":getIamPolicy", ``)
	if code != 200 || len(p["bindings"].([]any)) != 1 {
		t.Errorf("getIamPolicy by unique ID: %d %v", code, p)
	}

	if err := e.client.DeleteServiceAccount(ctx, &adminpb.DeleteServiceAccountRequest{Name: sa.Name}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.GetServiceAccount(ctx, &adminpb.GetServiceAccountRequest{Name: sa.Name}); status.Code(err) != codes.NotFound {
		t.Errorf("after delete: %v", err)
	}
	// Recreated, it starts with no policy.
	e.client.CreateServiceAccount(ctx, &adminpb.CreateServiceAccountRequest{Name: project, AccountId: "app-runner"})
	if _, p := e.rest(t, "POST", "/v1/"+sa.Name+":getIamPolicy", ``); p["bindings"] != nil {
		t.Errorf("recreated account kept its policy: %v", p)
	}
}

func TestServiceAccountKeys(t *testing.T) {
	ctx := context.Background()
	e := startEmulator(t, t.TempDir())
	sa, err := e.client.CreateServiceAccount(ctx, &adminpb.CreateServiceAccountRequest{Name: project, AccountId: "key-holder"})
	if err != nil {
		t.Fatal(err)
	}
	key, err := e.client.CreateServiceAccountKey(ctx, &adminpb.CreateServiceAccountKeyRequest{Name: sa.Name})
	if err != nil {
		t.Fatal(err)
	}

	// The key file is what client libraries read, and its private key matches
	// the public key IAM serves.
	var file struct {
		Type, ProjectID, PrivateKeyID, PrivateKey, ClientEmail string
	}
	var raw map[string]string
	json.Unmarshal(key.PrivateKeyData, &raw)
	file.Type, file.PrivateKeyID, file.PrivateKey, file.ClientEmail = raw["type"], raw["private_key_id"], raw["private_key"], raw["client_email"]
	if file.Type != "service_account" || file.ClientEmail != sa.Email || !strings.HasSuffix(key.Name, "/keys/"+file.PrivateKeyID) {
		t.Fatalf("key file %v", raw)
	}
	block, _ := pem.Decode([]byte(file.PrivateKey))
	priv, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}

	pub, err := e.client.GetServiceAccountKey(ctx, &adminpb.GetServiceAccountKeyRequest{Name: key.Name, PublicKeyType: adminpb.ServiceAccountPublicKeyType_TYPE_X509_PEM_FILE})
	if err != nil {
		t.Fatal(err)
	}
	if len(pub.PrivateKeyData) != 0 {
		t.Error("private key returned after creation")
	}
	cblock, _ := pem.Decode(pub.PublicKeyData)
	cert, err := x509.ParseCertificate(cblock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if !cert.PublicKey.(*rsa.PublicKey).Equal(&priv.(*rsa.PrivateKey).PublicKey) {
		t.Error("public key doesn't match the private key")
	}
	if noPub, _ := e.client.GetServiceAccountKey(ctx, &adminpb.GetServiceAccountKeyRequest{Name: key.Name}); len(noPub.PublicKeyData) != 0 {
		t.Error("public key returned without asking")
	}

	list, err := e.client.ListServiceAccountKeys(ctx, &adminpb.ListServiceAccountKeysRequest{Name: sa.Name,
		KeyTypes: []adminpb.ListServiceAccountKeysRequest_KeyType{adminpb.ListServiceAccountKeysRequest_USER_MANAGED}})
	if err != nil || len(list.Keys) != 1 {
		t.Fatalf("list: %v %v", list, err)
	}
	// Without key types the account's Google-managed key is listed too.
	if all, err := e.client.ListServiceAccountKeys(ctx, &adminpb.ListServiceAccountKeysRequest{Name: sa.Name}); err != nil || len(all.Keys) != 2 {
		t.Fatalf("list all: %v %v", all, err)
	}
	if err := e.client.DeleteServiceAccountKey(ctx, &adminpb.DeleteServiceAccountKeyRequest{Name: key.Name}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.GetServiceAccountKey(ctx, &adminpb.GetServiceAccountKeyRequest{Name: key.Name}); status.Code(err) != codes.NotFound {
		t.Errorf("after delete: %v", err)
	}
}

func TestStateSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	e := startEmulator(t, dir)
	sa, _ := e.client.CreateServiceAccount(ctx, &adminpb.CreateServiceAccountRequest{Name: project, AccountId: "durable-sa"})
	e2 := startEmulator(t, dir)
	if got, err := e2.client.GetServiceAccount(ctx, &adminpb.GetServiceAccountRequest{Name: "projects/-/serviceAccounts/" + sa.UniqueId}); err != nil || got.Email != sa.Email {
		t.Errorf("after restart: %v %v", got, err)
	}
}

// Google's default service accounts exist without being created, and keep
// their unique ID once read.
func TestDefaultAccounts(t *testing.T) {
	ctx := context.Background()
	e := startEmulator(t, t.TempDir())
	number := gcplocal.ProjectNumber("my-project")
	// The project has state, so its number resolves.
	if _, err := e.client.CreateServiceAccount(ctx, &adminpb.CreateServiceAccountRequest{Name: project, AccountId: "app-runner"}); err != nil {
		t.Fatal(err)
	}
	compute := number + "-compute@developer.gserviceaccount.com"
	sa, err := e.client.GetServiceAccount(ctx, &adminpb.GetServiceAccountRequest{Name: "projects/-/serviceAccounts/" + compute})
	if err != nil || sa.ProjectId != "my-project" || sa.DisplayName != "Compute Engine default service account" {
		t.Fatalf("compute default: %v %v", sa, err)
	}
	again, err := e.client.GetServiceAccount(ctx, &adminpb.GetServiceAccountRequest{Name: "projects/my-project/serviceAccounts/" + compute})
	if err != nil || again.UniqueId != sa.UniqueId {
		t.Errorf("read again: %v %v", again, err)
	}
	ae, err := e.client.GetServiceAccount(ctx, &adminpb.GetServiceAccountRequest{Name: "projects/-/serviceAccounts/my-project@appspot.gserviceaccount.com"})
	if err != nil || ae.ProjectId != "my-project" {
		t.Errorf("App Engine default: %v %v", ae, err)
	}
	if _, err := e.client.GetServiceAccount(ctx, &adminpb.GetServiceAccountRequest{Name: "projects/-/serviceAccounts/999-compute@developer.gserviceaccount.com"}); status.Code(err) != codes.NotFound {
		t.Errorf("an unknown project number: %v", err)
	}
}

// A config that sets a project's real number: the compute default account
// named by that number exists, even in a project with no state yet, as in
// a grant on it from Terraform (BUGS.md).
func TestDefaultAccountWithConfiguredNumber(t *testing.T) {
	ctx := context.Background()
	e := startEmulator(t, t.TempDir())
	cfg := &gcplocal.Config{Projects: map[string]gcplocal.ProjectConfig{"shop-dev": {Number: "371272199218"}}}
	cfg.UseProjectNumbers()
	t.Cleanup(func() { (&gcplocal.Config{}).UseProjectNumbers() })

	name := "projects/shop-dev/serviceAccounts/371272199218-compute@developer.gserviceaccount.com"
	policy, err := e.client.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: name})
	if err != nil {
		t.Fatalf("policy of the compute default account: %v", err)
	}
	policy.Add("serviceAccount:371272199218-compute@developer.gserviceaccount.com", "roles/iam.serviceAccountUser")
	if _, err := e.client.SetIamPolicy(ctx, &admin.SetIamPolicyRequest{Resource: name, Policy: policy}); err != nil {
		t.Fatalf("grant on it: %v", err)
	}
	sa, err := e.client.GetServiceAccount(ctx, &adminpb.GetServiceAccountRequest{Name: name})
	if err != nil || sa.ProjectId != "shop-dev" {
		t.Errorf("get: %v %v", sa, err)
	}
}
