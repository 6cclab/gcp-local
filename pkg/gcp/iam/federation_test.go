package iam

// Workload identity federation: pools and providers over REST, and the
// token exchange against an OIDC issuer that runs in the test.

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

const poolsPath = "/v1/projects/my-project/locations/global/workloadIdentityPools"

// issuer is an OIDC issuer: it serves its discovery document and keys, and
// signs tokens.
type issuer struct {
	srv    *httptest.Server
	key    *rsa.PrivateKey
	signer jose.Signer
}

func startIssuer(t *testing.T) *issuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", "k1").WithType("JWT"))
	if err != nil {
		t.Fatal(err)
	}
	is := &issuer{key: key, signer: signer}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"issuer": is.srv.URL, "jwks_uri": is.srv.URL + "/keys"})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	is.srv = httptest.NewServer(mux)
	t.Cleanup(is.srv.Close)
	return is
}

func (is *issuer) token(t *testing.T, aud string, expires time.Time, extra map[string]any) string {
	t.Helper()
	tok, err := jwt.Signed(is.signer).Claims(jwt.Claims{Issuer: is.srv.URL, Subject: "repo:octo/app:ref:main", Audience: jwt.Audience{aud}, Expiry: jwt.NewNumericDate(expires)}).
		Claims(extra).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func (e *steppedEmulator) createPool(t *testing.T, id string) {
	t.Helper()
	if code, out := e.rest(t, "POST", poolsPath+"?workloadIdentityPoolId="+id, `{"displayName":"CI","description":"for CI"}`); code != 200 || out["done"] != true {
		t.Fatalf("create pool: %d %v", code, out)
	}
}

func (e *steppedEmulator) createProvider(t *testing.T, pool, id, body string) map[string]any {
	t.Helper()
	code, out := e.rest(t, "POST", poolsPath+"/"+pool+"/providers?workloadIdentityPoolProviderId="+id, body)
	if code != 200 {
		t.Fatalf("create provider: %d %v", code, out)
	}
	return out
}

func TestWorkloadIdentityPoolsAndProviders(t *testing.T) {
	e := startStepped(t)
	number := gcplocal.ProjectNumber("my-project")

	e.createPool(t, "ci-pool")
	code, pool := e.rest(t, "GET", poolsPath+"/ci-pool", "")
	if want := "projects/" + number + "/locations/global/workloadIdentityPools/ci-pool"; code != 200 || pool["name"] != want || pool["state"] != "ACTIVE" {
		t.Fatalf("get pool: %d %v, want name %s", code, pool, want)
	}
	if code, out := e.rest(t, "POST", poolsPath+"?workloadIdentityPoolId=ci-pool", `{}`); code != 409 {
		t.Errorf("duplicate pool: %d %v", code, out)
	}
	for _, bad := range []string{"ab", "gcp-reserved", "UPPER-case"} {
		if code, _ := e.rest(t, "POST", poolsPath+"?workloadIdentityPoolId="+bad, `{}`); code != 400 {
			t.Errorf("pool ID %q: %d", bad, code)
		}
	}

	// The operation is done and can be read back by name, with the number in it.
	op := e.createProvider(t, "ci-pool", "github", `{"displayName":"GitHub","attributeMapping":{"google.subject":"assertion.sub","attribute.repo":"assertion.repository"},
		"attributeCondition":"assertion.repository == 'octo/app'","oidc":{"issuerUri":"https://token.actions.example.test","allowedAudiences":["api://ci"]}}`)
	name := op["name"].(string)
	if !strings.HasPrefix(name, "projects/"+number+"/locations/global/workloadIdentityPools/ci-pool/providers/github/operations/") {
		t.Fatalf("operation name %s", name)
	}
	if code, got := e.rest(t, "GET", "/v1/"+name, ""); code != 200 || got["done"] != true {
		t.Errorf("get operation: %d %v", code, got)
	}
	code, prov := e.rest(t, "GET", poolsPath+"/ci-pool/providers/github", "")
	if code != 200 || prov["state"] != "ACTIVE" || prov["attributeCondition"] != "assertion.repository == 'octo/app'" ||
		prov["oidc"].(map[string]any)["issuerUri"] != "https://token.actions.example.test" {
		t.Fatalf("get provider: %d %v", code, prov)
	}

	for name, body := range map[string]string{
		"no kind":               `{}`,
		"two kinds":             `{"oidc":{"issuerUri":"https://x.test"},"aws":{"accountId":"123456789012"}}`,
		"issuer isn't a URL":    `{"oidc":{"issuerUri":"not a url"}}`,
		"bad aws account":       `{"aws":{"accountId":"12"}}`,
		"mapping w/o subject":   `{"oidc":{"issuerUri":"https://x.test"},"attributeMapping":{"attribute.a":"assertion.a"}}`,
		"mapping doesn't parse": `{"oidc":{"issuerUri":"https://x.test"},"attributeMapping":{"google.subject":"assertion."}}`,
		"condition not CEL":     `{"oidc":{"issuerUri":"https://x.test"},"attributeCondition":"== =="}`,
	} {
		if code, out := e.rest(t, "POST", poolsPath+"/ci-pool/providers?workloadIdentityPoolProviderId=bad-one", body); code != 400 {
			t.Errorf("%s: %d %v", name, code, out)
		}
	}

	// Update with a mask, then list.
	code, _ = e.rest(t, "PATCH", poolsPath+"/ci-pool/providers/github?updateMask=attributeCondition,oidc.allowedAudiences", `{"attributeCondition":"","oidc":{"allowedAudiences":["api://other"]}}`)
	_, prov = e.rest(t, "GET", poolsPath+"/ci-pool/providers/github", "")
	if code != 200 || prov["attributeCondition"] != nil || fmt.Sprint(prov["oidc"].(map[string]any)["allowedAudiences"]) != "[api://other]" ||
		prov["oidc"].(map[string]any)["issuerUri"] != "https://token.actions.example.test" || prov["displayName"] != "GitHub" {
		t.Errorf("after patch: %v", prov)
	}
	if code, out := e.rest(t, "PATCH", poolsPath+"/ci-pool/providers/github?updateMask=state", `{"state":"DELETED"}`); code != 400 {
		t.Errorf("patching state: %d %v", code, out)
	}
	_, list := e.rest(t, "GET", poolsPath+"/ci-pool/providers", "")
	if got := list["workloadIdentityPoolProviders"].([]any); len(got) != 1 {
		t.Errorf("list providers: %v", list)
	}

	// Delete keeps the pool for 30 days, and undelete brings it back.
	e.rest(t, "DELETE", poolsPath+"/ci-pool", "")
	_, pool = e.rest(t, "GET", poolsPath+"/ci-pool", "")
	if pool["state"] != "DELETED" || pool["expireTime"] == nil {
		t.Errorf("deleted pool: %v", pool)
	}
	_, list = e.rest(t, "GET", poolsPath, "")
	if got, _ := list["workloadIdentityPools"].([]any); len(got) != 0 {
		t.Errorf("a deleted pool is listed: %v", list)
	}
	if code, _ := e.rest(t, "POST", poolsPath+"/ci-pool:undelete", `{}`); code != 200 {
		t.Errorf("undelete: %d", code)
	}
	e.rest(t, "DELETE", poolsPath+"/ci-pool", "")
	e.now = e.now.Add(31 * 24 * time.Hour)
	if code, _ := e.rest(t, "GET", poolsPath+"/ci-pool", ""); code != 404 {
		t.Errorf("a pool deleted 31 days ago: %d", code)
	}
	if code, _ := e.rest(t, "POST", poolsPath+"?workloadIdentityPoolId=ci-pool", `{}`); code != 200 {
		t.Errorf("the ID is free after 30 days: %d", code)
	}
}

// exchange posts a token exchange request to the STS handler.
func (e *steppedEmulator) exchange(t *testing.T, audience, subject, subjectType string) (int, map[string]any) {
	t.Helper()
	res, err := http.PostForm(e.cred.URL+"/sts/v1/token", url.Values{
		"grant_type":           {grantTokenExchange},
		"audience":             {audience},
		"requested_token_type": {tokenTypeAccess},
		"subject_token_type":   {subjectType},
		"subject_token":        {subject},
		"scope":                {"https://www.googleapis.com/auth/cloud-platform"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func TestSTSExchangesAnOIDCToken(t *testing.T) {
	e := startStepped(t)
	is := startIssuer(t)
	number := gcplocal.ProjectNumber("my-project")
	e.createPool(t, "ci-pool")
	e.createProvider(t, "ci-pool", "oidc-test", fmt.Sprintf(`{"attributeMapping":{"google.subject":"assertion.sub","google.groups":"assertion.teams","attribute.repo":"assertion.repository"},
		"attributeCondition":"assertion.repository.startsWith('octo/')","oidc":{"issuerUri":%q,"allowedAudiences":["api://ci"]}}`, is.srv.URL))
	audience := "//iam.googleapis.com/projects/" + number + "/locations/global/workloadIdentityPools/ci-pool/providers/oidc-test"
	good := is.token(t, "api://ci", e.now.Add(time.Hour), map[string]any{"repository": "octo/app", "teams": []string{"dev"}})

	code, out := e.exchange(t, audience, good, tokenTypeJWT)
	if code != 200 || out["token_type"] != "Bearer" || out["issued_token_type"] != tokenTypeAccess || out["expires_in"] != float64(3600) {
		t.Fatalf("exchange: %d %v", code, out)
	}
	// The token is the federated principal, and in the sets of its pool, group and attribute.
	p, err := e.tokens.Resolve(out["access_token"].(string))
	base := "iam.googleapis.com/projects/" + number + "/locations/global/workloadIdentityPools/ci-pool"
	if err != nil || p.Member != "principal://"+base+"/subject/repo:octo/app:ref:main" {
		t.Fatalf("principal %+v %v", p, err)
	}
	for _, want := range []string{"principalSet://" + base + "/*", "principalSet://" + base + "/group/dev", "principalSet://" + base + "/attribute.repo/octo/app"} {
		found := false
		for _, a := range p.Also {
			found = found || a == want
		}
		if !found {
			t.Errorf("principal is not in %s: %v", want, p.Also)
		}
	}
	// The token lasts an hour.
	e.now = e.now.Add(2 * time.Hour)
	if _, err := e.tokens.Resolve(out["access_token"].(string)); err == nil {
		t.Error("the federated token outlived its hour")
	}
	e.now = e.now.Add(-2 * time.Hour)

	otherKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	otherSigner, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: otherKey}, (&jose.SignerOptions{}).WithHeader("kid", "k1"))
	forged, _ := jwt.Signed(otherSigner).Claims(jwt.Claims{Issuer: is.srv.URL, Subject: "x", Audience: jwt.Audience{"api://ci"}, Expiry: jwt.NewNumericDate(e.now.Add(time.Hour))}).Serialize()
	for name, tc := range map[string]struct {
		audience, token, kind, want string
	}{
		"wrong audience claim": {audience, is.token(t, "api://nope", e.now.Add(time.Hour), map[string]any{"repository": "octo/app"}), tokenTypeJWT, "audience"},
		"expired":              {audience, is.token(t, "api://ci", e.now.Add(-time.Hour), map[string]any{"repository": "octo/app"}), tokenTypeJWT, "expired"},
		"forged signature":     {audience, forged, tokenTypeJWT, "signature"},
		"condition fails":      {audience, is.token(t, "api://ci", e.now.Add(time.Hour), map[string]any{"repository": "other/app"}), tokenTypeJWT, "attribute condition"},
		"no subject claim":     {audience, is.token(t, "api://ci", e.now.Add(time.Hour), nil), tokenTypeJWT, "attribute condition"},
		"unknown provider":     {strings.Replace(audience, "oidc-test", "missing", 1), good, tokenTypeJWT, "doesn't exist"},
		"wrong token type":     {audience, good, tokenTypeAWS, "subject_token_type"},
		"not a JWT":            {audience, "garbage", tokenTypeJWT, "signed JWT"},
	} {
		code, out := e.exchange(t, tc.audience, tc.token, tc.kind)
		if code != 400 || !strings.Contains(fmt.Sprint(out["error_description"]), tc.want) {
			t.Errorf("%s: %d %v, want an error about %q", name, code, out, tc.want)
		}
	}

	// Disabling the provider stops exchanges.
	e.rest(t, "PATCH", poolsPath+"/ci-pool/providers/oidc-test?updateMask=disabled", `{"disabled":true}`)
	if code, out := e.exchange(t, audience, good, tokenTypeJWT); code != 400 || !strings.Contains(fmt.Sprint(out["error_description"]), "disabled") {
		t.Errorf("disabled provider: %d %v", code, out)
	}
}

func TestSTSDefaultAudienceAndMapping(t *testing.T) {
	// With no allowed audiences the provider's own URL is the audience, and with no mapping
	// the subject is the token's sub claim.
	e := startStepped(t)
	is := startIssuer(t)
	number := gcplocal.ProjectNumber("my-project")
	e.createPool(t, "ci-pool")
	e.createProvider(t, "ci-pool", "plain", fmt.Sprintf(`{"oidc":{"issuerUri":%q}}`, is.srv.URL))
	provider := "projects/" + number + "/locations/global/workloadIdentityPools/ci-pool/providers/plain"
	tok := is.token(t, "https://iam.googleapis.com/"+provider, e.now.Add(time.Hour), nil)
	code, out := e.exchange(t, "//iam.googleapis.com/"+provider, tok, tokenTypeJWT)
	if code != 200 {
		t.Fatalf("exchange: %d %v", code, out)
	}
	p, _ := e.tokens.Resolve(out["access_token"].(string))
	if !strings.HasSuffix(p.Member, "/subject/repo:octo/app:ref:main") {
		t.Errorf("principal %s", p.Member)
	}
}

func TestSTSAWSIdentity(t *testing.T) {
	e := startStepped(t)
	number := gcplocal.ProjectNumber("my-project")
	e.createPool(t, "aws-pool")
	e.createProvider(t, "aws-pool", "aws-test", `{"aws":{"accountId":"123456789012"},
		"attributeMapping":{"google.subject":"assertion.arn","attribute.account":"assertion.account"}}`)
	audience := "//iam.googleapis.com/projects/" + number + "/locations/global/workloadIdentityPools/aws-pool/providers/aws-test"

	var seen *http.Request
	awsLocal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r
		w.Write([]byte(`<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult>
			<Arn>arn:aws:sts::123456789012:assumed-role/deployer/s1</Arn><UserId>AROAX:s1</UserId><Account>123456789012</Account>
			</GetCallerIdentityResult></GetCallerIdentityResponse>`))
	}))
	defer awsLocal.Close()
	signed := func(aud string) string {
		b, _ := json.Marshal(map[string]any{"url": "https://sts.us-east-1.amazonaws.com?Action=GetCallerIdentity&Version=2011-06-15", "method": "POST",
			"headers": []map[string]string{{"key": "Authorization", "value": "AWS4-HMAC-SHA256 Credential=AKIATEST/20261203/us-east-1/sts/aws4_request"},
				{"key": "host", "value": "sts.us-east-1.amazonaws.com"}, {"key": "x-goog-cloud-target-resource", "value": aud}}})
		return url.QueryEscape(string(b))
	}

	// With no aws-local address, gcp-local refuses: it never calls AWS.
	if code, out := e.exchange(t, audience, signed(audience), tokenTypeAWS); code != 400 || !strings.Contains(fmt.Sprint(out["error_description"]), "never calls AWS") {
		t.Errorf("no aws-local: %d %v", code, out)
	}
	e.svc.SetAWSEndpoint("https://sts.us-east-1.amazonaws.com")
	if code, out := e.exchange(t, audience, signed(audience), tokenTypeAWS); code != 400 || !strings.Contains(fmt.Sprint(out["error_description"]), "aws-local's, not AWS") {
		t.Errorf("real AWS address: %d %v", code, out)
	}

	e.svc.SetAWSEndpoint(awsLocal.URL)
	code, out := e.exchange(t, audience, signed(audience), tokenTypeAWS)
	if code != 200 {
		t.Fatalf("exchange: %d %v", code, out)
	}
	if seen == nil || seen.Host != "sts.us-east-1.amazonaws.com" || seen.URL.Query().Get("Action") != "GetCallerIdentity" || !strings.HasPrefix(seen.Header.Get("Authorization"), "AWS4-HMAC-SHA256") {
		t.Errorf("the request aws-local saw: %+v", seen)
	}
	p, _ := e.tokens.Resolve(out["access_token"].(string))
	if !strings.HasSuffix(p.Member, "/subject/arn:aws:sts::123456789012:assumed-role/deployer/s1") {
		t.Errorf("principal %s", p.Member)
	}
	found := false
	for _, a := range p.Also {
		found = found || strings.HasSuffix(a, "/attribute.account/123456789012")
	}
	if !found {
		t.Errorf("sets %v", p.Also)
	}
	// A signed request for another audience is refused.
	if code, out := e.exchange(t, audience, signed("//iam.googleapis.com/other"), tokenTypeAWS); code != 400 || !strings.Contains(fmt.Sprint(out["error_description"]), "x-goog-cloud-target-resource") {
		t.Errorf("wrong signed audience: %d %v", code, out)
	}
}
