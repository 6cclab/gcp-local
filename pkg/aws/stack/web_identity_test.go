package stack_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	cognito "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	cognitotypes "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
)

func registerOIDC(t *testing.T, e iamTest, issuer, audience string) string {
	t.Helper()
	client := e.iam(e.edge.Config())
	out := mustOK[*iam.CreateOpenIDConnectProviderOutput](t)(client.CreateOpenIDConnectProvider(t.Context(),
		&iam.CreateOpenIDConnectProviderInput{Url: aws.String(issuer), ClientIDList: []string{audience}}))
	return aws.ToString(out.OpenIDConnectProviderArn)
}

func webRole(t *testing.T, e iamTest, trust string) string {
	t.Helper()
	role := mustOK[*iam.CreateRoleOutput](t)(e.iam(e.edge.Config()).CreateRole(t.Context(),
		&iam.CreateRoleInput{RoleName: aws.String("federated"), AssumeRolePolicyDocument: &trust})).Role
	return aws.ToString(role.Arn)
}

func webAssume(t *testing.T, e iamTest, role, token string) (*sts.AssumeRoleWithWebIdentityOutput, error) {
	t.Helper()
	return e.sts(e.edge.Config()).AssumeRoleWithWebIdentity(t.Context(), &sts.AssumeRoleWithWebIdentityInput{
		RoleArn: &role, RoleSessionName: aws.String("workflow"), WebIdentityToken: &token,
	})
}

func testOIDCKey(n byte) *ecdsa.PrivateKey {
	curve := elliptic.P256()
	x, y := curve.ScalarBaseMult([]byte{n})
	return &ecdsa.PrivateKey{PublicKey: ecdsa.PublicKey{Curve: curve, X: x, Y: y}, D: big.NewInt(int64(n))}
}

func TestRoleTrustWebIdentityConditions(t *testing.T) {
	e := openIAM(t, "enforce", nil)
	key := testOIDCKey(1)
	var discovery, keyRequests atomic.Int32
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			discovery.Add(1)
			base := "http://" + r.Host
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": base, "jwks_uri": base + "/keys"})
		case "/keys":
			keyRequests.Add(1)
			_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
				{Key: &key.PublicKey, KeyID: "test", Algorithm: "ES256", Use: "sig"},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(issuer.Close)
	const audience = "sts.amazonaws.com"
	provider := registerOIDC(t, e, strings.Replace(issuer.URL, "http://", "https://", 1), audience)
	prefix := strings.TrimPrefix(issuer.URL, "http://")
	trust := fmt.Sprintf(`{"Statement":{"Effect":"Allow","Principal":{"Federated":%q},"Action":"sts:AssumeRoleWithWebIdentity","Condition":{"StringEquals":{%q:%q},"StringLike":{%q:"repo:local/*"}}}}`,
		provider, prefix+":aud", audience, prefix+":sub")
	role := webRole(t, e, trust)
	expiration := e.clock.Now().Add(10 * time.Minute)
	signed := func(iss, aud, azp, subject string, signer *ecdsa.PrivateKey, exp time.Time) string {
		claims := jwt.MapClaims{"iss": iss, "sub": subject, "aud": aud, "exp": exp.Unix()}
		if azp != "" {
			claims["azp"] = azp
		}
		token := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
		token.Header["kid"] = "test"
		return mustOK[string](t)(token.SignedString(signer))
	}
	call := func(iss, aud, azp, sub string, signer *ecdsa.PrivateKey) (*sts.AssumeRoleWithWebIdentityOutput, error) {
		return webAssume(t, e, role, signed(iss, aud, azp, sub, signer, expiration))
	}
	result := mustOK[*sts.AssumeRoleWithWebIdentityOutput](t)(call(issuer.URL, audience, "", "repo:local/build", key))
	if aws.ToString(result.SubjectFromWebIdentityToken) != "repo:local/build" {
		t.Fatalf("web identity output: %+v", result)
	}
	mustOK[*sts.AssumeRoleWithWebIdentityOutput](t)(call(issuer.URL, "other-audience", audience, "repo:local/build", key))

	for _, tc := range []struct {
		name, issuer, audience, subject, code, message string
		key                                            *ecdsa.PrivateKey
	}{
		{"wrong signature", issuer.URL, audience, "repo:local/build", "InvalidIdentityToken", "", testOIDCKey(2)},
		{"wrong audience", issuer.URL, "wrong", "repo:local/build", "InvalidIdentityToken", "Incorrect token audience", key},
		{"missing provider", "https://unregistered.example.test", audience, "repo:local/build", "InvalidIdentityToken", "No OpenIDConnect provider found in your account for https://unregistered.example.test", key},
		{"trust denied", issuer.URL, audience, "repo:other/build", "AccessDenied", denied(provider, "sts:AssumeRoleWithWebIdentity", role, "resource"), key},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := call(tc.issuer, tc.audience, "", tc.subject, tc.key)
			wantAPI(t, err, tc.code, tc.message)
		})
	}
	e.clock.Advance(10 * time.Minute)
	_, err := call(issuer.URL, audience, "", "repo:local/build", key)
	wantAPI(t, err, "ExpiredTokenException", "Token expired: current date/time 2026-12-04T12:10:00Z must be before the expiration date/time 2026-12-04T12:10:00Z")
	if discovery.Load() != 1 || keyRequests.Load() != 1 {
		t.Fatalf("cached discovery and JWKS requests = %d, %d", discovery.Load(), keyRequests.Load())
	}
	e.clock.Advance(50 * time.Minute)
	fresh := signed(issuer.URL, audience, "", "repo:local/build", key, e.clock.Now().Add(time.Minute))
	mustOK[*sts.AssumeRoleWithWebIdentityOutput](t)(webAssume(t, e, role, fresh))
	if discovery.Load() != 2 || keyRequests.Load() != 2 {
		t.Fatalf("refreshed discovery and JWKS requests = %d, %d", discovery.Load(), keyRequests.Load())
	}
}

func TestWebIdentityCognitoUserPool(t *testing.T) {
	e := openIAM(t, "enforce", nil)
	ctx := t.Context()
	root := e.edge.Config()
	idp := cognito.NewFromConfig(root, func(o *cognito.Options) { o.HTTPSignerV4 = e.signer })
	pool := mustOK[*cognito.CreateUserPoolOutput](t)(idp.CreateUserPool(ctx, &cognito.CreateUserPoolInput{PoolName: aws.String("users")})).UserPool.Id
	newClient := func(name string) *string {
		return mustOK[*cognito.CreateUserPoolClientOutput](t)(idp.CreateUserPoolClient(ctx, &cognito.CreateUserPoolClientInput{
			UserPoolId: pool, ClientName: &name, ExplicitAuthFlows: []cognitotypes.ExplicitAuthFlowsType{cognitotypes.ExplicitAuthFlowsTypeAllowAdminUserPasswordAuth},
		})).UserPoolClient.ClientId
	}
	clientID, otherClient := newClient("app"), newClient("other")
	user, password := aws.String("alice"), aws.String("LocalPass1!")
	mustOK[*cognito.AdminCreateUserOutput](t)(idp.AdminCreateUser(ctx, &cognito.AdminCreateUserInput{UserPoolId: pool, Username: user, MessageAction: cognitotypes.MessageActionTypeSuppress}))
	mustOK[*cognito.AdminSetUserPasswordOutput](t)(idp.AdminSetUserPassword(ctx, &cognito.AdminSetUserPasswordInput{UserPoolId: pool, Username: user, Password: password, Permanent: true}))
	tokenFor := func(client *string) string {
		return aws.ToString(mustOK[*cognito.AdminInitiateAuthOutput](t)(idp.AdminInitiateAuth(ctx, &cognito.AdminInitiateAuthInput{
			UserPoolId: pool, ClientId: client, AuthFlow: cognitotypes.AuthFlowTypeAdminUserPasswordAuth,
			AuthParameters: map[string]string{"USERNAME": *user, "PASSWORD": *password},
		})).AuthenticationResult.IdToken)
	}
	token, wrongAudience := tokenFor(clientID), tokenFor(otherClient)
	issuer := "https://cognito-idp." + root.Region + ".amazonaws.com/" + *pool
	provider := registerOIDC(t, e, issuer, *clientID)
	role := webRole(t, e, fmt.Sprintf(`{"Statement":{"Effect":"Allow","Principal":{"Federated":%q},"Action":"sts:AssumeRoleWithWebIdentity"}}`, provider))
	mustOK[*sts.AssumeRoleWithWebIdentityOutput](t)(webAssume(t, e, role, token))
	_, err := webAssume(t, e, role, wrongAudience)
	wantAPI(t, err, "InvalidIdentityToken", "Incorrect token audience")
	parts := strings.Split(token, ".")
	parts[2] = strings.Repeat("A", len(parts[2]))
	_, err = webAssume(t, e, role, strings.Join(parts, "."))
	wantAPI(t, err, "InvalidIdentityToken", "")
	e.clock.Advance(time.Hour)
	_, err = webAssume(t, e, role, token)
	wantAPI(t, err, "ExpiredTokenException", "")
}
