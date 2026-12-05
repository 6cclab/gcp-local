package stack_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	apigw "github.com/aws/aws-sdk-go-v2/service/apigateway"
	gwtypes "github.com/aws/aws-sdk-go-v2/service/apigateway/types"
	cidp "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	"github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"
)

// A COGNITO_USER_POOLS authorizer verifies tokens from a real local user pool:
// API Gateway finds Cognito through the stack when the request arrives.
func TestAPIGatewayCognitoAuthorizerWithARealPool(t *testing.T) {
	_, edge, _ := open(t)
	ctx := context.Background()
	idp, gw := cidp.NewFromConfig(edge.Config()), apigw.NewFromConfig(edge.Config())

	// signIn makes a pool with one user and returns the pool's ARN and the user's ID token.
	signIn := func(name, email string) (string, string) {
		t.Helper()
		pool, err := idp.CreateUserPool(ctx, &cidp.CreateUserPoolInput{PoolName: aws.String(name)})
		if err != nil {
			t.Fatal(err)
		}
		client, err := idp.CreateUserPoolClient(ctx, &cidp.CreateUserPoolClientInput{UserPoolId: pool.UserPool.Id, ClientName: aws.String("web"),
			ExplicitAuthFlows: []types.ExplicitAuthFlowsType{"ALLOW_ADMIN_USER_PASSWORD_AUTH", "ALLOW_REFRESH_TOKEN_AUTH"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := idp.AdminCreateUser(ctx, &cidp.AdminCreateUserInput{UserPoolId: pool.UserPool.Id, Username: aws.String(email),
			MessageAction:  types.MessageActionTypeSuppress,
			UserAttributes: []types.AttributeType{{Name: aws.String("email"), Value: aws.String(email)}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := idp.AdminSetUserPassword(ctx, &cidp.AdminSetUserPasswordInput{UserPoolId: pool.UserPool.Id, Username: aws.String(email),
			Password: aws.String("Passw0rd!"), Permanent: true}); err != nil {
			t.Fatal(err)
		}
		auth, err := idp.AdminInitiateAuth(ctx, &cidp.AdminInitiateAuthInput{UserPoolId: pool.UserPool.Id, ClientId: client.UserPoolClient.ClientId,
			AuthFlow: types.AuthFlowTypeAdminUserPasswordAuth, AuthParameters: map[string]string{"USERNAME": email, "PASSWORD": "Passw0rd!"}})
		if err != nil {
			t.Fatal(err)
		}
		return aws.ToString(pool.UserPool.Arn), aws.ToString(auth.AuthenticationResult.IdToken)
	}
	poolARN, token := signIn("members", "ana@example.test")
	_, otherToken := signIn("strangers", "eve@example.test")

	api, err := gw.CreateRestApi(ctx, &apigw.CreateRestApiInput{Name: aws.String("members")})
	if err != nil {
		t.Fatal(err)
	}
	authz, err := gw.CreateAuthorizer(ctx, &apigw.CreateAuthorizerInput{RestApiId: api.Id, Name: aws.String("cognito"),
		Type: gwtypes.AuthorizerTypeCognitoUserPools, ProviderARNs: []string{poolARN}, IdentitySource: aws.String("method.request.header.Authorization")})
	if err != nil {
		t.Fatal(err)
	}
	res, err := gw.CreateResource(ctx, &apigw.CreateResourceInput{RestApiId: api.Id, ParentId: api.RootResourceId, PathPart: aws.String("me")})
	if err != nil {
		t.Fatal(err)
	}
	get := aws.String("GET")
	if _, err := gw.PutMethod(ctx, &apigw.PutMethodInput{RestApiId: api.Id, ResourceId: res.Id, HttpMethod: get,
		AuthorizationType: aws.String("COGNITO_USER_POOLS"), AuthorizerId: authz.Id}); err != nil {
		t.Fatal(err)
	}
	if _, err := gw.PutIntegration(ctx, &apigw.PutIntegrationInput{RestApiId: api.Id, ResourceId: res.Id, HttpMethod: get, Type: gwtypes.IntegrationTypeMock,
		RequestTemplates: map[string]string{"application/json": `{"statusCode": 200}`}}); err != nil {
		t.Fatal(err)
	}
	if _, err := gw.PutIntegrationResponse(ctx, &apigw.PutIntegrationResponseInput{RestApiId: api.Id, ResourceId: res.Id, HttpMethod: get, StatusCode: aws.String("200"),
		ResponseTemplates: map[string]string{"application/json": `{"email": "$context.authorizer.claims.email"}`}}); err != nil {
		t.Fatal(err)
	}
	if _, err := gw.CreateDeployment(ctx, &apigw.CreateDeploymentInput{RestApiId: api.Id, StageName: aws.String("dev")}); err != nil {
		t.Fatal(err)
	}

	call := func(token string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", edge.URL+"/_aws-local/execute-api/"+aws.ToString(api.Id)+"/dev/me", nil)
		if token != "" {
			req.Header.Set("Authorization", token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	if code, body := call(token); code != 200 || !strings.Contains(body, `"email": "ana@example.test"`) {
		t.Errorf("with the pool's token: %d %s", code, body)
	}
	for name, tok := range map[string]string{"no token": "", "another pool's token": otherToken, "a tampered token": token[:len(token)-4] + "AAAA"} {
		if code, body := call(tok); code != 401 {
			t.Errorf("%s: %d %s, want 401", name, code, body)
		}
	}
}
