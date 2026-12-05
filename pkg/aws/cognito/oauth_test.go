package cognito_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	cidp "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	"github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"
)

// postToken sends a form to a pool's token endpoint.
func (e *env) postToken(t *testing.T, poolID string, form url.Values, user, secret string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.st.URL+"/"+poolID+"/oauth2/token", strings.NewReader(form.Encode()))
	ok(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if user != "" {
		req.SetBasicAuth(user, secret)
	}
	res, err := http.DefaultClient.Do(req)
	ok(t, err)
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("token endpoint answered %d %q", res.StatusCode, body)
	}
	return res.StatusCode, out
}

func TestClientCredentialsAtTheTokenEndpoint(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "api", nil)
	_, err := e.idp.CreateResourceServer(e.ctx, &cidp.CreateResourceServerInput{UserPoolId: aws.String(poolID), Identifier: aws.String("orders"), Name: aws.String("Orders API"),
		Scopes: []types.ResourceServerScopeType{{ScopeName: aws.String("read"), ScopeDescription: aws.String("Read orders")}, {ScopeName: aws.String("write"), ScopeDescription: aws.String("Write orders")}}})
	ok(t, err)
	machine := e.client(t, poolID, func(in *cidp.CreateUserPoolClientInput) {
		in.ClientName = aws.String("machine")
		in.GenerateSecret = true
		in.AllowedOAuthFlowsUserPoolClient = true
		in.AllowedOAuthFlows = []types.OAuthFlowType{types.OAuthFlowTypeClientCredentials}
		in.AllowedOAuthScopes = []string{"orders/read"}
		in.ExplicitAuthFlows = nil
	})
	id, secret := aws.ToString(machine.ClientId), aws.ToString(machine.ClientSecret)

	status, out := e.postToken(t, poolID, url.Values{"grant_type": {"client_credentials"}, "scope": {"orders/read"}}, id, secret)
	if status != 200 || out["token_type"] != "Bearer" || out["expires_in"] != float64(3600) || out["id_token"] != nil || out["refresh_token"] != nil {
		t.Fatalf("token response = %d %v", status, out)
	}
	claims := e.verify(t, poolID, out["access_token"].(string))
	if claims["token_use"] != "access" || claims["client_id"] != id || claims["sub"] != id || claims["scope"] != "orders/read" || claims["username"] != nil {
		t.Errorf("claims = %v", claims)
	}
	// The secret can come in the body, and no scope means every scope the client may have.
	status, out = e.postToken(t, poolID, url.Values{"grant_type": {"client_credentials"}, "client_id": {id}, "client_secret": {secret}}, "", "")
	if status != 200 {
		t.Fatalf("body credentials = %d %v", status, out)
	}
	if claims := e.verify(t, poolID, out["access_token"].(string)); claims["scope"] != "orders/read" {
		t.Errorf("default scope = %v", claims["scope"])
	}

	for _, c := range []struct {
		name         string
		form         url.Values
		user, secret string
		status       int
		errCode      string
	}{
		{"wrong secret", url.Values{"grant_type": {"client_credentials"}}, id, "nope", 400, "invalid_client"},
		{"unknown client", url.Values{"grant_type": {"client_credentials"}}, "nope", secret, 400, "invalid_client"},
		{"scope the client lacks", url.Values{"grant_type": {"client_credentials"}, "scope": {"orders/write"}}, id, secret, 400, "invalid_scope"},
		{"scope that doesn't exist", url.Values{"grant_type": {"client_credentials"}, "scope": {"orders/delete"}}, id, secret, 400, "invalid_scope"},
		{"openid isn't for machines", url.Values{"grant_type": {"client_credentials"}, "scope": {"openid"}}, id, secret, 400, "invalid_scope"},
		{"no grant", url.Values{}, id, secret, 400, "invalid_request"},
		{"other grant", url.Values{"grant_type": {"password"}}, id, secret, 400, "unsupported_grant_type"},
		{"code requires a code-enabled client", url.Values{"grant_type": {"authorization_code"}, "code": {"x"}}, id, secret, 400, "unsupported_grant_type"},
	} {
		status, out := e.postToken(t, poolID, c.form, c.user, c.secret)
		if status != c.status || out["error"] != c.errCode {
			t.Errorf("%s: %d %v, want %d %s", c.name, status, out, c.status, c.errCode)
		}
	}

	// A client that isn't allowed the flow, or has no secret.
	noFlow := e.client(t, poolID, func(in *cidp.CreateUserPoolClientInput) { in.GenerateSecret = true })
	status, out = e.postToken(t, poolID, url.Values{"grant_type": {"client_credentials"}}, aws.ToString(noFlow.ClientId), aws.ToString(noFlow.ClientSecret))
	if status != 400 || out["error"] != "unauthorized_client" {
		t.Errorf("a client without the flow: %d %v", status, out)
	}
	// The token endpoint takes forms only.
	res, err := http.Post(e.st.URL+"/"+poolID+"/oauth2/token", "application/json", strings.NewReader(`{}`))
	ok(t, err)
	res.Body.Close()
	if res.StatusCode != 400 {
		t.Errorf("JSON body status = %d", res.StatusCode)
	}
}

func TestRefreshTokenGrantAndUserInfo(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "users", nil)
	c := e.client(t, poolID, func(in *cidp.CreateUserPoolClientInput) { in.GenerateSecret = true })
	id, secret := aws.ToString(c.ClientId), aws.ToString(c.ClientSecret)
	_, err := e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: c.ClientId, Username: aws.String("u@example.test"), Password: aws.String(strong), SecretHash: aws.String(secretHash(c, "u@example.test")),
		UserAttributes: []types.AttributeType{{Name: aws.String("email"), Value: aws.String("u@example.test")}}})
	ok(t, err)
	_, err = e.idp.AdminConfirmSignUp(e.ctx, &cidp.AdminConfirmSignUpInput{UserPoolId: aws.String(poolID), Username: aws.String("u@example.test")})
	ok(t, err)
	auth := must[*cidp.InitiateAuthOutput](t)(e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": "u@example.test", "PASSWORD": strong, "SECRET_HASH": secretHash(c, "u@example.test")}}))
	res := auth.AuthenticationResult

	status, out := e.postToken(t, poolID, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {aws.ToString(res.RefreshToken)}}, id, secret)
	if status != 200 || out["access_token"] == nil || out["id_token"] == nil || out["refresh_token"] != nil {
		t.Fatalf("refresh grant = %d %v", status, out)
	}
	status, out = e.postToken(t, poolID, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"junk"}}, id, secret)
	if status != 400 || out["error"] != "invalid_grant" {
		t.Errorf("bad refresh token = %d %v", status, out)
	}

	userInfo := func(token string) (int, map[string]any) {
		req, _ := http.NewRequest(http.MethodGet, e.st.URL+"/"+poolID+"/oauth2/userInfo", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := http.DefaultClient.Do(req)
		ok(t, err)
		defer res.Body.Close()
		var m map[string]any
		json.NewDecoder(res.Body).Decode(&m)
		return res.StatusCode, m
	}
	status, info := userInfo(aws.ToString(res.AccessToken))
	if status != 200 || info["email"] != "u@example.test" || info["username"] != "u@example.test" || info["email_verified"] != "false" && info["email_verified"] != false || info["sub"] == nil {
		t.Errorf("userInfo = %d %v", status, info)
	}
	if status, info := userInfo(""); status != 401 || info["error"] != "invalid_token" {
		t.Errorf("no token: %d %v", status, info)
	}
	if status, _ := userInfo(aws.ToString(res.IdToken)); status != 401 {
		t.Errorf("an ID token was accepted: %d", status)
	}
}

func TestDiscoveryDocuments(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "users", nil)
	get := func(path string) (int, map[string]any) {
		res, err := http.Get(e.st.URL + path)
		ok(t, err)
		defer res.Body.Close()
		var m map[string]any
		json.NewDecoder(res.Body).Decode(&m)
		return res.StatusCode, m
	}
	status, doc := get("/" + poolID + "/.well-known/openid-configuration")
	iss := e.st.URL + "/" + poolID
	if status != 200 || doc["issuer"] != iss || doc["jwks_uri"] != iss+"/.well-known/jwks.json" || doc["token_endpoint"] != iss+"/oauth2/token" || doc["userinfo_endpoint"] != iss+"/oauth2/userInfo" {
		t.Errorf("openid-configuration = %d %v", status, doc)
	}
	if algs, _ := doc["id_token_signing_alg_values_supported"].([]any); len(algs) != 1 || algs[0] != "RS256" {
		t.Errorf("algorithms = %v", algs)
	}
	status, jwks := get("/" + poolID + "/.well-known/jwks.json")
	if keys, _ := jwks["keys"].([]any); status != 200 || len(keys) != 1 {
		t.Errorf("jwks = %d %v", status, jwks)
	}
	// A pool-shaped path with no such pool, and paths that aren't pools', are not Cognito's.
	if status, _ := get("/us-east-1_Zzzzzzzzz/.well-known/jwks.json"); status != 404 {
		t.Errorf("unknown pool status = %d", status)
	}
	if status, _ := get("/" + poolID + "/login"); status != 400 {
		t.Errorf("hosted UI status = %d", status)
	}
	// Deleting the pool takes its keys away.
	_, err := e.idp.DeleteUserPool(e.ctx, &cidp.DeleteUserPoolInput{UserPoolId: aws.String(poolID)})
	ok(t, err)
	if status, _ := get("/" + poolID + "/.well-known/jwks.json"); status != 404 {
		t.Errorf("deleted pool status = %d", status)
	}
}
