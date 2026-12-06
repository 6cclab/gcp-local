package stack_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	apigw "github.com/aws/aws-sdk-go-v2/service/apigateway"
	gwtypes "github.com/aws/aws-sdk-go-v2/service/apigateway/types"
	"github.com/aws/aws-sdk-go-v2/service/apigatewaymanagementapi"
	apigwv2 "github.com/aws/aws-sdk-go-v2/service/apigatewayv2"
	v2types "github.com/aws/aws-sdk-go-v2/service/apigatewayv2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/gorilla/websocket"
)

// Posting to, reading and closing WebSocket connections are execute-api
// calls: IAM checks them as execute-api:ManageConnections on
// API/STAGE/METHOD/@connections/ID.
func TestIAMManageConnections(t *testing.T) {
	ctx := t.Context()
	e := openIAM(t, "enforce", nil)
	admin := apigwv2.NewFromConfig(e.edge.Config(), func(o *apigwv2.Options) { o.HTTPSignerV4 = e.signer })

	api := mustOK[*apigwv2.CreateApiOutput](t)(admin.CreateApi(ctx, &apigwv2.CreateApiInput{Name: aws.String("chat"), ProtocolType: v2types.ProtocolTypeWebsocket,
		RouteSelectionExpression: aws.String("$request.body.action")}))
	integration := mustOK[*apigwv2.CreateIntegrationOutput](t)(admin.CreateIntegration(ctx, &apigwv2.CreateIntegrationInput{ApiId: api.ApiId, IntegrationType: v2types.IntegrationTypeMock,
		RequestTemplates: map[string]string{"$default": `{"statusCode":200}`}}))
	route := mustOK[*apigwv2.CreateRouteOutput](t)(admin.CreateRoute(ctx, &apigwv2.CreateRouteInput{ApiId: api.ApiId, RouteKey: aws.String("$default"),
		Target: aws.String("integrations/" + aws.ToString(integration.IntegrationId)), RouteResponseSelectionExpression: aws.String("$default")}))
	mustOK[*apigwv2.CreateRouteResponseOutput](t)(admin.CreateRouteResponse(ctx, &apigwv2.CreateRouteResponseInput{ApiId: api.ApiId, RouteId: route.RouteId, RouteResponseKey: aws.String("$default")}))
	// The MOCK integration answers with the connection's ID.
	mustOK[*apigwv2.CreateIntegrationResponseOutput](t)(admin.CreateIntegrationResponse(ctx, &apigwv2.CreateIntegrationResponseInput{ApiId: api.ApiId,
		IntegrationId: integration.IntegrationId, IntegrationResponseKey: aws.String("$default"), ResponseTemplates: map[string]string{"$default": "$context.connectionId"}}))
	mustOK[*apigwv2.CreateStageOutput](t)(admin.CreateStage(ctx, &apigwv2.CreateStageInput{ApiId: api.ApiId, StageName: aws.String("prod")}))
	mustOK[*apigwv2.CreateDeploymentOutput](t)(admin.CreateDeployment(ctx, &apigwv2.CreateDeploymentInput{ApiId: api.ApiId, StageName: aws.String("prod")}))

	u, _ := url.Parse(e.edge.URL)
	dialer := websocket.Dialer{NetDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, u.Host)
	}}
	conn, _, err := dialer.Dial("ws://"+aws.ToString(api.ApiId)+".execute-api.us-east-1.localhost/prod", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.WriteMessage(websocket.TextMessage, []byte(`{"action":"whoami"}`))
	conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	_, id, err := conn.ReadMessage()
	if err != nil || len(id) != 16 {
		t.Fatalf("connection ID = %q, %v", id, err)
	}

	endpoint := e.edge.URL + "/_aws-local/execute-api/" + aws.ToString(api.ApiId) + "/prod"
	manage := func(cfg aws.Config) *apigatewaymanagementapi.Client {
		return apigatewaymanagementapi.NewFromConfig(cfg, func(o *apigatewaymanagementapi.Options) {
			o.BaseEndpoint = aws.String(endpoint)
			o.HTTPSignerV4 = e.signer
		})
	}
	connectionID := aws.String(string(id))
	_, cfg := e.user(t, `{"Statement":[{"Effect":"Allow","Action":"execute-api:ManageConnections","Resource":"arn:aws:execute-api:us-east-1:000000000000:`+aws.ToString(api.ApiId)+`/prod/POST/@connections/*"}]}`)
	alice := manage(cfg)
	mustOK[*apigatewaymanagementapi.PostToConnectionOutput](t)(alice.PostToConnection(ctx, &apigatewaymanagementapi.PostToConnectionInput{ConnectionId: connectionID, Data: []byte("from alice")}))
	if _, got, err := conn.ReadMessage(); err != nil || string(got) != "from alice" {
		t.Fatalf("pushed message = %q, %v", got, err)
	}
	_, err = alice.GetConnection(ctx, &apigatewaymanagementapi.GetConnectionInput{ConnectionId: connectionID})
	wantDenied(t, err, "execute-api:ManageConnections")
	_, err = alice.DeleteConnection(ctx, &apigatewaymanagementapi.DeleteConnectionInput{ConnectionId: connectionID})
	wantDenied(t, err, "execute-api:ManageConnections")

	root := manage(e.edge.Config())
	mustOK[*apigatewaymanagementapi.GetConnectionOutput](t)(root.GetConnection(ctx, &apigatewaymanagementapi.GetConnectionInput{ConnectionId: connectionID}))
}

// userNamed makes an IAM user with an inline policy and returns a config that
// signs as it, like user, for a test that needs more than one.
func (e iamTest) userNamed(t *testing.T, name, policyDocument string) (string, aws.Config) {
	t.Helper()
	ctx := t.Context()
	admin := e.iam(e.edge.Config())
	user := mustOK[*iam.CreateUserOutput](t)(admin.CreateUser(ctx, &iam.CreateUserInput{UserName: aws.String(name)})).User
	mustOK[*iam.PutUserPolicyOutput](t)(admin.PutUserPolicy(ctx, &iam.PutUserPolicyInput{UserName: user.UserName, PolicyName: aws.String("access"), PolicyDocument: aws.String(policyDocument)}))
	key := mustOK[*iam.CreateAccessKeyOutput](t)(admin.CreateAccessKey(ctx, &iam.CreateAccessKeyInput{UserName: user.UserName})).AccessKey
	return aws.ToString(user.Arn), e.edge.ConfigAs(aws.ToString(key.AccessKeyId), aws.ToString(key.SecretAccessKey), "")
}

// A signed request with Cache-Control: max-age=0 refreshes a cached response
// when IAM allows execute-api:InvalidateCache on the method.
func TestIAMInvalidateCache(t *testing.T) {
	ctx := t.Context()
	e := openIAM(t, "enforce", nil)
	gw := apigw.NewFromConfig(e.edge.Config(), func(o *apigw.Options) { o.HTTPSignerV4 = e.signer })
	api := mustOK[*apigw.CreateRestApiOutput](t)(gw.CreateRestApi(ctx, &apigw.CreateRestApiInput{Name: aws.String("cached")}))
	res := mustOK[*apigw.CreateResourceOutput](t)(gw.CreateResource(ctx, &apigw.CreateResourceInput{RestApiId: api.Id, ParentId: api.RootResourceId, PathPart: aws.String("hello")}))
	get := aws.String("GET")
	mustOK[*apigw.PutMethodOutput](t)(gw.PutMethod(ctx, &apigw.PutMethodInput{RestApiId: api.Id, ResourceId: res.Id, HttpMethod: get, AuthorizationType: aws.String("NONE")}))
	mustOK[*apigw.PutIntegrationOutput](t)(gw.PutIntegration(ctx, &apigw.PutIntegrationInput{RestApiId: api.Id, ResourceId: res.Id, HttpMethod: get, Type: gwtypes.IntegrationTypeMock,
		RequestTemplates: map[string]string{"application/json": `{"statusCode":200}`}}))
	mustOK[*apigw.PutMethodResponseOutput](t)(gw.PutMethodResponse(ctx, &apigw.PutMethodResponseInput{RestApiId: api.Id, ResourceId: res.Id, HttpMethod: get, StatusCode: aws.String("200")}))
	// The response says when the integration ran, on the stepped clock.
	mustOK[*apigw.PutIntegrationResponseOutput](t)(gw.PutIntegrationResponse(ctx, &apigw.PutIntegrationResponseInput{RestApiId: api.Id, ResourceId: res.Id, HttpMethod: get, StatusCode: aws.String("200"),
		ResponseTemplates: map[string]string{"application/json": "$context.requestTimeEpoch"}}))
	mustOK[*apigw.CreateDeploymentOutput](t)(gw.CreateDeployment(ctx, &apigw.CreateDeploymentInput{RestApiId: api.Id, StageName: aws.String("prod"), CacheClusterEnabled: aws.Bool(true)}))
	mustOK[*apigw.UpdateStageOutput](t)(gw.UpdateStage(ctx, &apigw.UpdateStageInput{RestApiId: api.Id, StageName: aws.String("prod"), PatchOperations: []gwtypes.PatchOperation{
		{Op: gwtypes.OpReplace, Path: aws.String("/*/*/caching/enabled"), Value: aws.String("true")},
		{Op: gwtypes.OpReplace, Path: aws.String("/*/*/caching/unauthorizedCacheControlHeaderStrategy"), Value: aws.String("FAIL_WITH_403")}}}))

	_, alice := e.userNamed(t, "alice", `{"Statement":[{"Effect":"Allow","Action":"execute-api:InvalidateCache","Resource":"arn:aws:execute-api:us-east-1:000000000000:`+aws.ToString(api.Id)+`/prod/GET/hello"}]}`)
	_, bob := e.userNamed(t, "bob", `{"Statement":[{"Effect":"Allow","Action":"execute-api:Invoke","Resource":"*"}]}`)
	call := func(cfg aws.Config, invalidate bool) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, "GET", e.edge.URL+"/_aws-local/execute-api/"+aws.ToString(api.Id)+"/prod/hello", nil)
		if err != nil {
			t.Fatal(err)
		}
		if invalidate {
			req.Header.Set("Cache-Control", "max-age=0")
		}
		creds, err := cfg.Credentials.Retrieve(ctx)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(nil)
		if err := e.signer.SignHTTP(ctx, creds, req, hex.EncodeToString(sum[:]), "execute-api", "us-east-1", time.Time{}); err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, strings.TrimSpace(string(body))
	}
	_, first := call(e.edge.Config(), false)
	e.clock.Advance(5 * time.Second)
	if _, again := call(e.edge.Config(), false); again != first {
		t.Fatalf("not cached: %s then %s", first, again)
	}
	if status, _ := call(bob, true); status != 403 {
		t.Errorf("a caller without execute-api:InvalidateCache got %d", status)
	}
	if status, fresh := call(alice, true); status != 200 || fresh == first {
		t.Errorf("a caller with the permission got %d %s, want a fresh response (was %s)", status, fresh, first)
	}
}
