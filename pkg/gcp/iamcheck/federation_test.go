package iamcheck_test

// Workload identity federation under enforcement: an external OIDC token is
// exchanged at the token service for a Google access token, and policies
// that name its principalSet:// decide what it can do.

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	iamadmin "cloud.google.com/go/iam/admin/apiv1"
	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	gcs "cloud.google.com/go/storage"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"google.golang.org/api/option"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
)

func TestWorkloadIdentityFederation(t *testing.T) {
	ctx := context.Background()
	s := newStack(t)
	number := gcplocal.ProjectNumber(devProject)

	// The external identity provider: an OIDC issuer that runs here.
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", "k1"))
	var issuerURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"issuer": issuerURL, "jwks_uri": issuerURL + "/keys"})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	issuer := httptest.NewServer(mux)
	defer issuer.Close()
	issuerURL = issuer.URL
	externalToken := func(repo string) string {
		tok, err := jwt.Signed(signer).Claims(jwt.Claims{Issuer: issuerURL, Subject: "build-" + repo, Audience: jwt.Audience{"api://ci"},
			Expiry: jwt.NewNumericDate(s.now.Add(time.Hour))}).Claims(map[string]any{"repository": repo}).Serialize()
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}

	// A pool and provider, made through the IAM API as the admin.
	sts := serve(t, s.iam.STSHandler(s.tokens))
	call := func(method, url, token, body string) (int, string) {
		req, _ := http.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(data)
	}
	pools := "http://" + s.addr["iam"] + "/v1/projects/" + devProject + "/locations/global/workloadIdentityPools"
	if code, body := call("POST", pools+"?workloadIdentityPoolId=ci-pool", iamcheck.AdminToken, `{}`); code != 200 {
		t.Fatalf("create pool: %d %s", code, body)
	}
	provider := `{"attributeMapping":{"google.subject":"assertion.sub","attribute.repo":"assertion.repository"},
		"oidc":{"issuerUri":"` + issuerURL + `","allowedAudiences":["api://ci"]}}`
	if code, body := call("POST", pools+"/ci-pool/providers?workloadIdentityPoolProviderId=github", iamcheck.AdminToken, provider); code != 200 {
		t.Fatalf("create provider: %d %s", code, body)
	}
	audience := "//iam.googleapis.com/projects/" + number + "/locations/global/workloadIdentityPools/ci-pool/providers/github"
	exchange := func(repo string) string {
		res, err := http.PostForm("http://"+sts+"/v1/token", url.Values{
			"grant_type": {"urn:ietf:params:oauth:grant-type:token-exchange"}, "audience": {audience},
			"requested_token_type": {"urn:ietf:params:oauth:token-type:access_token"},
			"subject_token_type":   {"urn:ietf:params:oauth:token-type:jwt"}, "subject_token": {externalToken(repo)},
			"scope": {"https://www.googleapis.com/auth/cloud-platform"},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out struct {
			AccessToken string `json:"access_token"`
		}
		json.NewDecoder(res.Body).Decode(&out)
		if res.StatusCode != 200 || out.AccessToken == "" {
			t.Fatalf("exchange for %s: %d", repo, res.StatusCode)
		}
		return out.AccessToken
	}
	set := "principalSet://iam.googleapis.com/projects/" + number + "/locations/global/workloadIdentityPools/ci-pool/attribute.repo/octo/app"

	// An object only the pool's octo/app identities may read.
	s.grant(t, devProject, "projects/"+devProject, "roles/storage.admin", "user:admin@example.com")
	storageClient := func(token string) *gcs.Client {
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
	admin := storageClient("gcp-local:user:admin@example.com")
	if err := admin.Bucket("releases").Create(ctx, devProject, nil); err != nil {
		t.Fatal(err)
	}
	w := admin.Bucket("releases").Object("notes.txt").NewWriter(ctx)
	io.WriteString(w, "v1 notes")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	s.grant(t, devProject, "projects/_/buckets/releases", "roles/storage.objectViewer", set)

	read := func(token string) error {
		r, err := storageClient(token).Bucket("releases").Object("notes.txt").NewReader(ctx)
		if err != nil {
			return err
		}
		defer r.Close()
		data, _ := io.ReadAll(r)
		if string(data) != "v1 notes" {
			t.Errorf("read %q", data)
		}
		return nil
	}
	if err := read(exchange("octo/app")); err != nil {
		t.Fatalf("an octo/app identity through the principalSet binding: %v", err)
	}
	if err := read(exchange("octo/other")); err == nil || !strings.Contains(err.Error(), "storage.objects.get") {
		t.Fatalf("an identity outside the set: %v", err)
	}
	// Not an administrator of anything, and not a member by name.
	if err := read(allowed); err == nil {
		t.Fatal("a user the binding doesn't name read the object")
	}

	// Impersonation: workloadIdentityUser on a service account lets the set mint its tokens.
	s.grant(t, devProject, "projects/"+devProject, "roles/iam.serviceAccountAdmin", "user:admin@example.com")
	adm, err := iamadmin.NewIamClient(ctx, s.opts("iam", "gcp-local:user:admin@example.com")...)
	if err != nil {
		t.Fatal(err)
	}
	defer adm.Close()
	sa, err := adm.CreateServiceAccount(ctx, &adminpb.CreateServiceAccountRequest{Name: "projects/" + devProject, AccountId: "deployer"})
	if err != nil {
		t.Fatal(err)
	}
	s.grant(t, devProject, "projects/"+devProject+"/serviceAccounts/"+sa.Email, "roles/iam.workloadIdentityUser", set)
	gen := "http://" + s.addr["gateway"] + "/v1/projects/-/serviceAccounts/" + url.PathEscape(sa.Email) + ":generateAccessToken"
	if code, body := call("POST", gen, exchange("octo/app"), `{"scope":["x"]}`); code != 200 {
		t.Errorf("generateAccessToken through the workload identity user role: %d %s", code, body)
	}
	if code, _ := call("POST", gen, exchange("octo/other"), `{"scope":["x"]}`); code != 403 {
		t.Errorf("an identity outside the set minted a token: %d", code)
	}

	// signBlob and signJwt need their own permission: the workload identity user doesn't have it.
	sign := "http://" + s.addr["gateway"] + "/v1/projects/-/serviceAccounts/" + url.PathEscape(sa.Email) + ":signBlob"
	if code, _ := call("POST", sign, exchange("octo/app"), `{"payload":"eA=="}`); code != 403 {
		t.Errorf("signBlob without the Token Creator role: %d", code)
	}
	s.grant(t, devProject, "projects/"+devProject+"/serviceAccounts/"+sa.Email, "roles/iam.serviceAccountTokenCreator", "user:allowed@example.com")
	if code, body := call("POST", sign, allowed, `{"payload":"eA=="}`); code != 200 || !strings.Contains(body, "signedBlob") {
		t.Errorf("signBlob with the Token Creator role: %d %s", code, body)
	}
	if code, _ := call("POST", strings.Replace(sign, ":signBlob", ":signJwt", 1), allowed, `{"payload":"{\"sub\":\"x\"}"}`); code != 200 {
		t.Errorf("signJwt with the Token Creator role: %d", code)
	}
	if code, _ := call("POST", sign, denied, `{"payload":"eA=="}`); code != 403 {
		t.Errorf("signBlob by a stranger: %d", code)
	}
}
