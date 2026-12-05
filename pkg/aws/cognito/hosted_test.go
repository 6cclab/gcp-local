package cognito_test

import (
	"compress/flate"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"math/big"
	"math/rand/v2"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	cidp "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	"github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"
	"github.com/beevik/etree"
	"github.com/crewjam/saml"
	"github.com/golang-jwt/jwt/v5"
	dsig "github.com/russellhaering/goxmldsig"
)

func hostedClient(t *testing.T, e *env, pool, callback string, providers ...string) *types.UserPoolClientType {
	t.Helper()
	return e.client(t, pool, func(in *cidp.CreateUserPoolClientInput) {
		in.AllowedOAuthFlowsUserPoolClient = true
		in.AllowedOAuthFlows = []types.OAuthFlowType{"code", "implicit"}
		in.AllowedOAuthScopes = []string{"openid", "email"}
		in.CallbackURLs = []string{callback}
		in.LogoutURLs = []string{callback}
		in.SupportedIdentityProviders = providers
	})
}

func browser(t *testing.T) *http.Client {
	t.Helper()
	jar := must[*cookiejar.Jar](t)(cookiejar.New(nil))
	return &http.Client{Jar: jar, Timeout: 10 * time.Second, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) > 8 {
			return fmt.Errorf("too many redirects")
		}
		if r.URL.Path == "/callback" || r.URL.Path == "/sso" {
			return http.ErrUseLastResponse
		}
		return nil
	}}
}

func oauthRequest(c *types.UserPoolClientType, callback, response string) url.Values {
	return url.Values{"client_id": {aws.ToString(c.ClientId)}, "redirect_uri": {callback}, "response_type": {response}, "scope": {"openid email"}, "state": {"test+state /"}, "prompt": {"login"}}
}

func TestHostedOAuth(t *testing.T) {
	e := start(t)
	pre := e.lambda.respond("pre", nil)
	post := e.lambda.respond("post", nil)
	pool := e.pool(t, "web", func(in *cidp.CreateUserPoolInput) {
		in.LambdaConfig = &types.LambdaConfigType{PreAuthentication: aws.String(pre), PostAuthentication: aws.String(post)}
	})
	base := e.st.URL + "/" + pool
	callback := e.st.URL + "/callback"
	c := hostedClient(t, e, pool, callback, "COGNITO")
	e.confirmedUser(t, pool, aws.ToString(c.ClientId), "web@example.test")
	_, err := e.idp.SetUICustomization(e.ctx, &cidp.SetUICustomizationInput{UserPoolId: aws.String(pool), ClientId: c.ClientId, CSS: aws.String(".label-customizable {color: red}")})
	ok(t, err)
	client := browser(t)
	submit := func(q url.Values) *url.URL {
		page := must[*http.Response](t)(client.Get(base + "/oauth2/authorize?" + q.Encode()))
		html := must[[]byte](t)(io.ReadAll(page.Body))
		page.Body.Close()
		if page.StatusCode != 200 || page.Request.URL.Path != "/"+pool+"/login" || !strings.Contains(string(html), `name="username"`) || !strings.Contains(string(html), "branding.css") {
			t.Fatalf("login page %d %s %s", page.StatusCode, page.Request.URL, html)
		}
		res := must[*http.Response](t)(client.PostForm(page.Request.URL.String(), url.Values{"username": {"web@example.test"}, "password": {strong}}))
		defer res.Body.Close()
		if res.StatusCode != 302 {
			body, _ := io.ReadAll(res.Body)
			t.Fatalf("login result %d %s", res.StatusCode, body)
		}
		return must[*url.URL](t)(res.Location())
	}
	verifier := strings.Repeat("x", 43)
	sum := sha256.Sum256([]byte(verifier))
	q := oauthRequest(c, callback, "code")
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(sum[:]))
	q.Set("code_challenge_method", "S256")
	q.Set("nonce", "test-nonce")
	target := submit(q)
	if target.Query().Get("state") != q.Get("state") || target.Query().Get("code") == "" {
		t.Fatal(target)
	}
	form := url.Values{"grant_type": {"authorization_code"}, "client_id": {aws.ToString(c.ClientId)}, "redirect_uri": {callback}, "code": {target.Query().Get("code")}, "code_verifier": {strings.Repeat("y", 43)}}
	if status, out := e.postToken(t, pool, form, "", ""); status != 400 || out["error"] != "invalid_grant" {
		t.Fatalf("wrong verifier: %d %v", status, out)
	}
	form.Set("code_verifier", verifier)
	status, tokens := e.postToken(t, pool, form, "", "")
	if status != 200 || tokens["refresh_token"] == nil {
		t.Fatalf("exchange: %d %v", status, tokens)
	}
	if claims := e.verify(t, pool, tokens["id_token"].(string)); claims["nonce"] != "test-nonce" {
		t.Fatal(claims)
	}
	if claims := e.verify(t, pool, tokens["access_token"].(string)); claims["scope"] != "openid email" {
		t.Fatal(claims)
	}
	if status, out := e.postToken(t, pool, form, "", ""); status != 400 || out["error"] != "invalid_grant" {
		t.Fatalf("reuse: %d %v", status, out)
	}
	target = submit(q)
	form.Set("code", target.Query().Get("code"))
	e.clock.Advance(5 * time.Minute)
	if status, out := e.postToken(t, pool, form, "", ""); status != 400 || out["error"] != "invalid_grant" {
		t.Fatalf("expiry: %d %v", status, out)
	}

	q = oauthRequest(c, callback, "token")
	target = submit(q)
	fragment := must[url.Values](t)(url.ParseQuery(target.Fragment))
	if fragment.Get("state") != q.Get("state") || fragment.Get("refresh_token") != "" || fragment.Get("expires_in") != "3600" {
		t.Fatal(fragment)
	}
	e.verify(t, pool, fragment.Get("id_token"))
	e.verify(t, pool, fragment.Get("access_token"))
	info := must[*http.Request](t)(http.NewRequest(http.MethodGet, base+"/oauth2/userInfo", nil))
	info.Header.Set("Authorization", "Bearer "+fragment.Get("access_token"))
	response := must[*http.Response](t)(client.Do(info))
	defer response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("implicit userInfo: %s", response.Status)
	}
	q.Set("prompt", "none")
	res := must[*http.Response](t)(client.Get(base + "/oauth2/authorize?" + q.Encode()))
	res.Body.Close()
	reused := must[*url.URL](t)(res.Location())
	if !strings.Contains(reused.Fragment, "access_token=") {
		t.Fatalf("hosted session: %s", reused)
	}
	logout := url.Values{"client_id": {aws.ToString(c.ClientId)}, "logout_uri": {callback}}
	res = must[*http.Response](t)(client.Get(base + "/logout?" + logout.Encode()))
	res.Body.Close()
	if res.StatusCode != 302 {
		t.Fatalf("logout: %s", res.Status)
	}
	res = must[*http.Response](t)(client.Get(base + "/oauth2/authorize?" + q.Encode()))
	res.Body.Close()
	signedOut := must[*url.URL](t)(res.Location())
	if signedOut.Query().Get("error") != "login_required" {
		t.Fatalf("signed-out session: %s", signedOut)
	}
	if len(e.lambda.called("PreAuthentication_Authentication")) != 3 || len(e.lambda.called("PostAuthentication_Authentication")) != 3 {
		t.Fatal("authentication triggers did not run")
	}
}

func TestOIDCFederation(t *testing.T) {
	for _, kind := range []types.IdentityProviderTypeType{"OIDC", "Google", "Facebook", "LoginWithAmazon", "SignInWithApple"} {
		t.Run(string(kind), func(t *testing.T) { testOIDCProvider(t, kind) })
	}
}

func testOIDCProvider(t *testing.T, kind types.IdentityProviderTypeType) {
	e := start(t)
	pool := e.pool(t, "oidc", nil)
	callback := e.st.URL + "/callback"
	c := hostedClient(t, e, pool, callback, "Example")
	signingKey := must[*rsa.PrivateKey](t)(key())
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		issuer := "http://" + r.Host
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			json.NewEncoder(w).Encode(map[string]string{"issuer": issuer, "authorization_endpoint": issuer + "/authorize", "token_endpoint": issuer + "/token", "jwks_uri": issuer + "/keys"})
		case "/authorize":
			q := r.URL.Query()
			target, _ := url.Parse(q.Get("redirect_uri"))
			target.RawQuery = url.Values{"state": {q.Get("state")}, "code": {q.Get("nonce")}}.Encode()
			http.Redirect(w, r, target.String(), http.StatusFound)
		case "/token":
			r.ParseForm()
			if r.Form.Get("code_verifier") == "" {
				http.Error(w, "missing PKCE verifier", 400)
				return
			}
			token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": issuer, "aud": "upstream", "sub": "123",
				"nonce": r.Form.Get("code"), "email": "fed@example.test", "email_verified": true, "exp": e.clock.Now().Add(time.Hour).Unix(), "iat": e.clock.Now().Unix()})
			token.Header["kid"] = "test"
			raw, err := token.SignedString(signingKey)
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]string{"access_token": "upstream-token", "token_type": "Bearer", "id_token": raw})
		case "/keys":
			encode := base64.RawURLEncoding.EncodeToString
			json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kty": "RSA", "kid": "test", "alg": "RS256",
				"n": encode(signingKey.N.Bytes()), "e": encode(big.NewInt(int64(signingKey.E)).Bytes())}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer idp.Close()
	_, err := e.idp.CreateIdentityProvider(e.ctx, &cidp.CreateIdentityProviderInput{UserPoolId: aws.String(pool), ProviderName: aws.String("Example"), ProviderType: kind,
		ProviderDetails:  map[string]string{"oidc_issuer": idp.URL, "client_id": "upstream", "client_secret": "upstream-secret", "authorize_scopes": "openid email"},
		AttributeMapping: map[string]string{"email": "email", "email_verified": "email_verified"}})
	ok(t, err)
	q := oauthRequest(c, callback, "code")
	q.Set("identity_provider", "Example")
	res := must[*http.Response](t)(browser(t).Get(e.st.URL + "/" + pool + "/oauth2/authorize?" + q.Encode()))
	defer res.Body.Close()
	target, err := res.Location()
	if err != nil {
		body, _ := io.ReadAll(res.Body)
		t.Fatalf("federation response %d %s", res.StatusCode, body)
	}
	form := url.Values{"grant_type": {"authorization_code"}, "client_id": {aws.ToString(c.ClientId)}, "redirect_uri": {callback}, "code": {target.Query().Get("code")}}
	status, tokens := e.postToken(t, pool, form, "", "")
	if status != 200 {
		t.Fatalf("exchange: %d %v", status, tokens)
	}
	claims := e.verify(t, pool, tokens["id_token"].(string))
	if claims["cognito:username"] != "Example_123" || claims["email"] != "fed@example.test" || claims["identities"] == nil {
		t.Fatal(claims)
	}
}

func TestSAMLFederation(t *testing.T) {
	e := start(t)
	pool := e.pool(t, "saml", nil)
	callback := e.st.URL + "/callback"
	c := hostedClient(t, e, pool, callback, "School")
	now := e.clock.Now()
	signingKey := must[*rsa.PrivateKey](t)(key())
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature}
	der := must[[]byte](t)(x509.CreateCertificate(rand.NewChaCha8([32]byte{5}), cert, cert, &signingKey.PublicKey, signingKey))
	metadata := fmt.Sprintf(`<EntityDescriptor xmlns="urn:oasis:names:tc:SAML:2.0:metadata" entityID="school">
<IDPSSODescriptor protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol"><KeyDescriptor use="signing">
<KeyInfo xmlns="http://www.w3.org/2000/09/xmldsig#"><X509Data><X509Certificate>%s</X509Certificate></X509Data></KeyInfo>
</KeyDescriptor><SingleSignOnService Binding="%s" Location="%s/sso"/></IDPSSODescriptor></EntityDescriptor>`, base64.StdEncoding.EncodeToString(der), saml.HTTPRedirectBinding, e.st.URL)
	_, err := e.idp.CreateIdentityProvider(e.ctx, &cidp.CreateIdentityProviderInput{UserPoolId: aws.String(pool), ProviderName: aws.String("School"), ProviderType: "SAML",
		ProviderDetails: map[string]string{"MetadataFile": metadata}, AttributeMapping: map[string]string{"email": "mail"}})
	ok(t, err)
	client := browser(t)
	q := oauthRequest(c, callback, "token")
	q.Set("identity_provider", "School")
	res := must[*http.Response](t)(client.Get(e.st.URL + "/" + pool + "/oauth2/authorize?" + q.Encode()))
	res.Body.Close()
	location := must[*url.URL](t)(res.Location())
	start := location.Query()
	compressed := must[[]byte](t)(base64.StdEncoding.DecodeString(start.Get("SAMLRequest")))
	inflate := flate.NewReader(strings.NewReader(string(compressed)))
	raw := must[[]byte](t)(io.ReadAll(inflate))
	inflate.Close()
	var request saml.AuthnRequest
	ok(t, xml.Unmarshal(raw, &request))
	acs := e.st.URL + "/" + pool + "/saml2/idpresponse"
	response := saml.Response{ID: "_response", InResponseTo: request.ID, IssueInstant: now, Version: "2.0", Destination: acs,
		Issuer: &saml.Issuer{Value: "school"}, Status: saml.Status{StatusCode: saml.StatusCode{Value: saml.StatusSuccess}},
		Assertion: &saml.Assertion{ID: "_assertion", IssueInstant: now, Version: "2.0", Issuer: saml.Issuer{Value: "school"},
			Subject: &saml.Subject{NameID: &saml.NameID{Value: "student"}, SubjectConfirmations: []saml.SubjectConfirmation{{Method: "urn:oasis:names:tc:SAML:2.0:cm:bearer",
				SubjectConfirmationData: &saml.SubjectConfirmationData{InResponseTo: request.ID, Recipient: acs, NotOnOrAfter: now.Add(time.Minute)}}}},
			Conditions: &saml.Conditions{NotBefore: now.Add(-time.Minute), NotOnOrAfter: now.Add(time.Minute),
				AudienceRestrictions: []saml.AudienceRestriction{{Audience: saml.Audience{Value: "urn:amazon:cognito:sp:" + pool}}}},
			AuthnStatements:     []saml.AuthnStatement{{AuthnInstant: now, AuthnContext: saml.AuthnContext{AuthnContextClassRef: &saml.AuthnContextClassRef{Value: "urn:oasis:names:tc:SAML:2.0:ac:classes:Password"}}}},
			AttributeStatements: []saml.AttributeStatement{{Attributes: []saml.Attribute{{Name: "mail", Values: []saml.AttributeValue{{Value: "student@example.test"}}}}}},
		}}
	signer := must[*dsig.SigningContext](t)(dsig.NewSigningContext(signingKey, [][]byte{der}))
	signer.IdAttribute = "ID"
	signer.Canonicalizer = dsig.MakeC14N10ExclusiveCanonicalizerWithPrefixList("")
	signed := must[*etree.Element](t)(signer.SignEnveloped(response.Element()))
	doc := etree.NewDocument()
	doc.SetRoot(signed)
	payload := must[[]byte](t)(doc.WriteToBytes())
	res = must[*http.Response](t)(client.PostForm(acs, url.Values{"RelayState": {start.Get("RelayState")}, "SAMLResponse": {base64.StdEncoding.EncodeToString(payload)}}))
	defer res.Body.Close()
	if res.StatusCode != 302 {
		body, _ := io.ReadAll(res.Body)
		t.Fatalf("SAML response %d %s", res.StatusCode, body)
	}
	target := must[*url.URL](t)(res.Location())
	fragment := must[url.Values](t)(url.ParseQuery(target.Fragment))
	claims := e.verify(t, pool, fragment.Get("id_token"))
	if claims["cognito:username"] != "School_student" || claims["email"] != "student@example.test" {
		t.Fatal(claims)
	}
}
