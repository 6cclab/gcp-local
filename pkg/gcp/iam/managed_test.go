package iam

// Google-managed keys, signBlob, signJwt, uploaded keys, public key
// endpoints and undelete, with the real admin client and a stepped clock.

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
)

// steppedEmulator is startEmulator with a clock the test moves.
type steppedEmulator struct {
	*emulator
	now    time.Time
	cred   *httptest.Server
	tokens *iamcheck.Tokens
}

func startStepped(t *testing.T) *steppedEmulator {
	t.Helper()
	e := &steppedEmulator{now: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	svc, err := Open(t.TempDir(), func() time.Time { return e.now })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	e.emulator = startEmulatorWith(t, svc)
	tokens := iamcheck.NewTokens(func() time.Time { return e.now }, nil)
	e.tokens = tokens
	mux := http.NewServeMux()
	mux.Handle("/v1/", svc.CredentialsHandler(tokens, nil))
	mux.Handle("/service_accounts/", http.StripPrefix("/service_accounts", svc.CertsHandler()))
	mux.Handle("/robot/", http.StripPrefix("/robot", svc.CertsHandler()))
	mux.Handle("/sts/", http.StripPrefix("/sts", svc.STSHandler(tokens)))
	e.cred = httptest.NewServer(mux)
	t.Cleanup(e.cred.Close)
	return e
}

func (e *steppedEmulator) post(t *testing.T, path, body string) (int, map[string]any) {
	t.Helper()
	res, err := http.Post(e.cred.URL+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func (e *steppedEmulator) account(t *testing.T, id string) *adminpb.ServiceAccount {
	t.Helper()
	sa, err := e.client.CreateServiceAccount(context.Background(), &adminpb.CreateServiceAccountRequest{Name: project, AccountId: id})
	if err != nil {
		t.Fatal(err)
	}
	return sa
}

func TestSystemManagedKeys(t *testing.T) {
	ctx := context.Background()
	e := startStepped(t)
	sa := e.account(t, "signer-one")
	list, err := e.client.ListServiceAccountKeys(ctx, &adminpb.ListServiceAccountKeysRequest{Name: sa.Name,
		KeyTypes: []adminpb.ListServiceAccountKeysRequest_KeyType{adminpb.ListServiceAccountKeysRequest_SYSTEM_MANAGED}})
	if err != nil || len(list.Keys) != 1 || list.Keys[0].KeyType != adminpb.ListServiceAccountKeysRequest_SYSTEM_MANAGED {
		t.Fatalf("system keys: %v %v", list, err)
	}
	key := list.Keys[0]
	// Listing again finds the same key: it is made once and kept.
	again, _ := e.client.ListServiceAccountKeys(ctx, &adminpb.ListServiceAccountKeysRequest{Name: sa.Name})
	if len(again.Keys) != 1 || again.Keys[0].Name != key.Name {
		t.Errorf("second list: %v", again)
	}
	err = e.client.DeleteServiceAccountKey(ctx, &adminpb.DeleteServiceAccountKeyRequest{Name: key.Name})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("deleting a Google-managed key: %v", err)
	}
	if err := e.client.DisableServiceAccountKey(ctx, &adminpb.DisableServiceAccountKeyRequest{Name: key.Name}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("disabling a Google-managed key: %v", err)
	}
}

// publicKeys reads a service account's JWKS from the endpoint Google serves it at.
func (e *steppedEmulator) jwks(t *testing.T, email string) jose.JSONWebKeySet {
	t.Helper()
	res, err := http.Get(e.cred.URL + "/service_accounts/v1/jwk/" + email)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var set jose.JSONWebKeySet
	if err := json.NewDecoder(res.Body).Decode(&set); err != nil || res.StatusCode != 200 {
		t.Fatalf("jwk: %d %v", res.StatusCode, err)
	}
	return set
}

func TestSignJwtAndSignBlob(t *testing.T) {
	e := startStepped(t)
	sa := e.account(t, "signer-two")
	path := "/v1/projects/-/serviceAccounts/" + sa.Email

	claims := `{"iss":"` + sa.Email + `","sub":"` + sa.Email + `","aud":"https://example.test","exp":1796302800}`
	code, out := e.post(t, path+":signJwt", `{"payload":`+quote(claims)+`}`)
	if code != 200 {
		t.Fatalf("signJwt: %d %v", code, out)
	}
	signed, kid := out["signedJwt"].(string), out["keyId"].(string)
	// It verifies against the key set served for the account, by its kid.
	set := e.jwks(t, sa.Email)
	tok, err := jwt.ParseSigned(signed, []jose.SignatureAlgorithm{jose.RS256})
	if err != nil {
		t.Fatal(err)
	}
	keys := set.Key(kid)
	if len(keys) != 1 || tok.Headers[0].KeyID != kid {
		t.Fatalf("kid %s not in the key set %v", kid, set)
	}
	var got jwt.Claims
	if err := tok.Claims(keys[0], &got); err != nil || got.Issuer != sa.Email {
		t.Fatalf("verify: %v %+v", err, got)
	}
	// The key is the account's listed system-managed key, and the x509 endpoint serves it too.
	listed, _ := e.client.ListServiceAccountKeys(context.Background(), &adminpb.ListServiceAccountKeysRequest{Name: sa.Name})
	if len(listed.Keys) != 1 || !strings.HasSuffix(listed.Keys[0].Name, "/keys/"+kid) {
		t.Errorf("keys.list %v, signing key %s", listed, kid)
	}
	res, _ := http.Get(e.cred.URL + "/robot/v1/metadata/x509/" + sa.Email)
	var certs map[string]string
	json.NewDecoder(res.Body).Decode(&certs)
	res.Body.Close()
	if !strings.HasPrefix(certs[kid], "-----BEGIN CERTIFICATE-----") {
		t.Errorf("x509 endpoint: %v", certs)
	}

	// signBlob signs the bytes; the signature verifies as RS256 over them.
	blob := []byte("sign these bytes")
	code, out = e.post(t, path+":signBlob", `{"payload":"`+base64.StdEncoding.EncodeToString(blob)+`"}`)
	if code != 200 || out["keyId"] != kid {
		t.Fatalf("signBlob: %d %v", code, out)
	}
	sig, _ := base64.StdEncoding.DecodeString(out["signedBlob"].(string))
	sum := sha256.Sum256(blob)
	if err := rsa.VerifyPKCS1v15(keys[0].Key.(*rsa.PublicKey), crypto.SHA256, sum[:], sig); err != nil {
		t.Errorf("signBlob signature: %v", err)
	}

	for name, tc := range map[string]struct{ path, body string }{
		"jwt payload isn't an object": {path + ":signJwt", `{"payload":"[1]"}`},
		"blob isn't base64":           {path + ":signBlob", `{"payload":"%%%"}`},
		"delegates":                   {path + ":signBlob", `{"payload":"eA==","delegates":["x"]}`},
	} {
		if code, _ := e.post(t, tc.path, tc.body); code < 400 {
			t.Errorf("%s: status %d", name, code)
		}
	}
	if code, _ := e.post(t, "/v1/projects/-/serviceAccounts/nobody@my-project.iam.gserviceaccount.com:signBlob", `{"payload":"eA=="}`); code != 404 {
		t.Errorf("unknown account: %d", code)
	}
	// A disabled account can't sign.
	e.client.DisableServiceAccount(context.Background(), &adminpb.DisableServiceAccountRequest{Name: sa.Name})
	if code, _ := e.post(t, path+":signBlob", `{"payload":"eA=="}`); code != 400 {
		t.Errorf("disabled account: %d", code)
	}
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestUploadServiceAccountKey(t *testing.T) {
	ctx := context.Background()
	e := startStepped(t)
	sa := e.account(t, "uploader-sa")
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "uploaded"},
		NotBefore: e.now.Add(-time.Hour), NotAfter: e.now.Add(24 * time.Hour)}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})

	key, err := e.client.UploadServiceAccountKey(ctx, &adminpb.UploadServiceAccountKeyRequest{Name: sa.Name, PublicKeyData: certPEM})
	if err != nil {
		t.Fatal(err)
	}
	if key.KeyOrigin != adminpb.ServiceAccountKeyOrigin_USER_PROVIDED || key.KeyType != adminpb.ListServiceAccountKeysRequest_USER_MANAGED ||
		!key.ValidBeforeTime.AsTime().Equal(tmpl.NotAfter.Truncate(time.Second)) {
		t.Errorf("uploaded key: %v", key)
	}
	if _, err := e.client.UploadServiceAccountKey(ctx, &adminpb.UploadServiceAccountKeyRequest{Name: sa.Name, PublicKeyData: certPEM}); status.Code(err) != codes.AlreadyExists {
		t.Errorf("the same key again: %v", err)
	}
	for name, data := range map[string][]byte{"not PEM": []byte("hello"), "a bare public key": pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})} {
		if _, err := e.client.UploadServiceAccountKey(ctx, &adminpb.UploadServiceAccountKeyRequest{Name: sa.Name, PublicKeyData: data}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}

	// A JWT signed with the private half verifies as the account.
	kid := key.Name[strings.LastIndex(key.Name, "/")+1:]
	signer, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: priv}, (&jose.SignerOptions{}).WithHeader("kid", kid).WithType("JWT"))
	token, err := jwt.Signed(signer).Claims(jwt.Claims{Issuer: sa.Email, Expiry: jwt.NewNumericDate(e.now.Add(time.Hour))}).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	if email, err := e.svc.VerifyJWT(token); err != nil || email != sa.Email {
		t.Errorf("VerifyJWT: %q %v", email, err)
	}
	if set := e.jwks(t, sa.Email); len(set.Key(kid)) != 1 {
		t.Errorf("the uploaded key isn't served: %v", set)
	}
	// Disabling the key stops serving it.
	e.client.DisableServiceAccountKey(ctx, &adminpb.DisableServiceAccountKeyRequest{Name: key.Name})
	if set := e.jwks(t, sa.Email); len(set.Key(kid)) != 0 {
		t.Errorf("a disabled key is served")
	}
}

func TestUndeleteServiceAccount(t *testing.T) {
	ctx := context.Background()
	e := startStepped(t)
	sa := e.account(t, "short-lived")
	if _, err := e.client.CreateServiceAccountKey(ctx, &adminpb.CreateServiceAccountKeyRequest{Name: sa.Name}); err != nil {
		t.Fatal(err)
	}
	if err := e.client.DeleteServiceAccount(ctx, &adminpb.DeleteServiceAccountRequest{Name: sa.Name}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.GetServiceAccount(ctx, &adminpb.GetServiceAccountRequest{Name: sa.Name}); status.Code(err) != codes.NotFound {
		t.Fatalf("after delete: %v", err)
	}
	// Undelete takes the unique ID, not the email.
	if _, err := e.client.UndeleteServiceAccount(ctx, &adminpb.UndeleteServiceAccountRequest{Name: sa.Name}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("by email: %v", err)
	}
	e.now = e.now.Add(29 * 24 * time.Hour)
	res, err := e.client.UndeleteServiceAccount(ctx, &adminpb.UndeleteServiceAccountRequest{Name: "projects/-/serviceAccounts/" + sa.UniqueId})
	if err != nil {
		t.Fatalf("undelete after 29 days: %v", err)
	}
	if got := res.RestoredAccount; got.Email != sa.Email || got.UniqueId != sa.UniqueId {
		t.Errorf("restored %v, want the account back with its email and ID", got)
	}
	if _, err := e.client.GetServiceAccount(ctx, &adminpb.GetServiceAccountRequest{Name: sa.Name}); err != nil {
		t.Errorf("get after undelete: %v", err)
	}
	// Its keys didn't come back (the Google-managed one is made again).
	keys, _ := e.client.ListServiceAccountKeys(ctx, &adminpb.ListServiceAccountKeysRequest{Name: sa.Name,
		KeyTypes: []adminpb.ListServiceAccountKeysRequest_KeyType{adminpb.ListServiceAccountKeysRequest_USER_MANAGED}})
	if len(keys.Keys) != 0 {
		t.Errorf("user keys after undelete: %v", keys.Keys)
	}
	// Restoring an account that's back is an error; so is one that never was.
	if _, err := e.client.UndeleteServiceAccount(ctx, &adminpb.UndeleteServiceAccountRequest{Name: "projects/-/serviceAccounts/" + sa.UniqueId}); status.Code(err) != codes.NotFound {
		t.Errorf("undelete twice: %v", err)
	}

	// After 30 days it's gone for good.
	other := e.account(t, "gone-for-good")
	e.client.DeleteServiceAccount(ctx, &adminpb.DeleteServiceAccountRequest{Name: other.Name})
	e.now = e.now.Add(30*24*time.Hour + time.Minute)
	if _, err := e.client.UndeleteServiceAccount(ctx, &adminpb.UndeleteServiceAccountRequest{Name: "projects/-/serviceAccounts/" + other.UniqueId}); status.Code(err) != codes.NotFound {
		t.Errorf("undelete after 30 days: %v", err)
	}
	// The email can be used again while the old account is recoverable; then undelete conflicts.
	third := e.account(t, "reused-name")
	e.client.DeleteServiceAccount(ctx, &adminpb.DeleteServiceAccountRequest{Name: third.Name})
	e.account(t, "reused-name")
	if _, err := e.client.UndeleteServiceAccount(ctx, &adminpb.UndeleteServiceAccountRequest{Name: "projects/-/serviceAccounts/" + third.UniqueId}); status.Code(err) != codes.AlreadyExists {
		t.Errorf("undelete over a new account with the email: %v", err)
	}
}

func TestCertsHandlerPaths(t *testing.T) {
	e := startStepped(t)
	for _, path := range []string{"/service_accounts/v1/jwk/nobody@my-project.iam.gserviceaccount.com", "/robot/v1/metadata/x509/nobody@my-project.iam.gserviceaccount.com", "/robot/v1/metadata/other/x"} {
		res, err := http.Get(e.cred.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if res.StatusCode != 404 {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}

}
