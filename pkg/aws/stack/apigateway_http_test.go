package stack_test

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	gw "github.com/aws/aws-sdk-go-v2/service/apigatewayv2"
	gwtypes "github.com/aws/aws-sdk-go-v2/service/apigatewayv2/types"
	cidp "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	cognito "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

func httpAPIMust[T any](t *testing.T) func(T, error) T {
	t.Helper()
	return func(value T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

func httpAPIFunction(t *testing.T, edge *awstest.Stack, name string) *string {
	t.Helper()
	var code bytes.Buffer
	z := zip.NewWriter(&code)
	if _, err := z.Create("handler.py"); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	client := lambda.NewFromConfig(edge.Config())
	return httpAPIMust[*lambda.CreateFunctionOutput](t)(client.CreateFunction(t.Context(), &lambda.CreateFunctionInput{
		FunctionName: aws.String(name), Role: aws.String("arn:aws:iam::000000000000:role/function"),
		Runtime: lambdatypes.RuntimePython313, Handler: aws.String("handler.handler"),
		Code: &lambdatypes.FunctionCode{ZipFile: code.Bytes()},
	})).FunctionArn
}

func callHTTPAPI(t *testing.T, address, method, token, body string, status int) string {
	t.Helper()
	req := httpAPIMust[*http.Request](t)(http.NewRequestWithContext(t.Context(), method, address, strings.NewReader(body)))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	resp := httpAPIMust[*http.Response](t)(http.DefaultClient.Do(req))
	defer resp.Body.Close()
	data := httpAPIMust[[]byte](t)(io.ReadAll(resp.Body))
	if resp.StatusCode != status {
		t.Fatalf("%s %s returned %d, want %d: %s", method, address, resp.StatusCode, status, data)
	}
	return strings.TrimSpace(string(data))
}

func TestHTTPAPIQuickCreateAndAutoDeploy(t *testing.T) {
	st, edge, _ := open(t)
	st.SetEndpoint(edge.URL)
	fake := st.Runtime().(*containerstest.Runtime)
	fake.Handler = func(containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var event map[string]any
			if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			path := event["rawPath"]
			if path == "/fail" {
				w.Header().Set("Lambda-Runtime-Function-Error-Type", "Unhandled")
				io.WriteString(w, `{"errorMessage":"private error"}`)
				return
			}
			json.NewEncoder(w).Encode([]any{event["version"], path, event["routeKey"], event["pathParameters"]})
		})
	}
	ctx := t.Context()
	client := gw.NewFromConfig(edge.Config())
	fn := httpAPIFunction(t, edge, "http-quick")
	api := httpAPIMust[*gw.CreateApiOutput](t)(client.CreateApi(ctx, &gw.CreateApiInput{
		Name: aws.String("quick"), ProtocolType: gwtypes.ProtocolTypeHttp, Target: fn,
	}))
	path := edge.URL + "/_aws-local/execute-api/" + *api.ApiId
	if got := callHTTPAPI(t, path+"/items/one", "GET", "", "", 200); got != `["2.0","/items/one","$default",null]` {
		t.Fatal(got)
	}
	resp := callHTTPAPI(t, path+"/fail", "GET", "", "", 500)
	if resp != `{"message":"Internal Server Error"}` {
		t.Fatal(resp)
	}
	integrations := httpAPIMust[*gw.GetIntegrationsOutput](t)(client.GetIntegrations(ctx, &gw.GetIntegrationsInput{ApiId: api.ApiId}))
	route := httpAPIMust[*gw.CreateRouteOutput](t)(client.CreateRoute(ctx, &gw.CreateRouteInput{
		ApiId: api.ApiId, RouteKey: aws.String("GET /items/{id}"), Target: aws.String("integrations/" + *integrations.Items[0].IntegrationId),
	}))
	if got := callHTTPAPI(t, path+"/items/one", "GET", "", "", 200); got != `["2.0","/items/one","GET /items/{id}",{"id":"one"}]` {
		t.Fatal(got)
	}
	httpAPIMust[*gw.UpdateRouteOutput](t)(client.UpdateRoute(ctx, &gw.UpdateRouteInput{
		ApiId: api.ApiId, RouteId: route.RouteId, RouteKey: aws.String("GET /things/{id}"),
	}))
	if got := callHTTPAPI(t, path+"/items/one", "GET", "", "", 200); got != `["2.0","/items/one","$default",null]` {
		t.Fatal(got)
	}
	req := httptest.NewRequest("GET", "/things/a%2Fb", nil)
	req.Host = *api.ApiId + ".execute-api.us-east-1.localhost"
	rec := httptest.NewRecorder()
	st.Edge.ServeHTTP(rec, req)
	if got := strings.TrimSpace(rec.Body.String()); rec.Code != 200 || got != `["2.0","/things/a%2Fb","GET /things/{id}",{"id":"a/b"}]` {
		t.Fatalf("host form returned %d %s", rec.Code, got)
	}
}

func TestHTTPAPIJWTAndSQS(t *testing.T) {
	_, edge, clock := open(t)
	ctx := t.Context()
	idp := cidp.NewFromConfig(edge.Config())
	pool := httpAPIMust[*cidp.CreateUserPoolOutput](t)(idp.CreateUserPool(ctx, &cidp.CreateUserPoolInput{PoolName: aws.String("members")}))
	makeClient := func(name string) *string {
		return httpAPIMust[*cidp.CreateUserPoolClientOutput](t)(idp.CreateUserPoolClient(ctx, &cidp.CreateUserPoolClientInput{
			UserPoolId: pool.UserPool.Id, ClientName: aws.String(name), ExplicitAuthFlows: []cognito.ExplicitAuthFlowsType{"ALLOW_ADMIN_USER_PASSWORD_AUTH"},
		})).UserPoolClient.ClientId
	}
	web, other := makeClient("web"), makeClient("other")
	user := aws.String("ana@example.test")
	httpAPIMust[*cidp.AdminCreateUserOutput](t)(idp.AdminCreateUser(ctx, &cidp.AdminCreateUserInput{
		UserPoolId: pool.UserPool.Id, Username: user, MessageAction: cognito.MessageActionTypeSuppress,
	}))
	httpAPIMust[*cidp.AdminSetUserPasswordOutput](t)(idp.AdminSetUserPassword(ctx, &cidp.AdminSetUserPasswordInput{
		UserPoolId: pool.UserPool.Id, Username: user, Password: aws.String("Passw0rd!"), Permanent: true,
	}))
	token := func(client *string) string {
		return *httpAPIMust[*cidp.AdminInitiateAuthOutput](t)(idp.AdminInitiateAuth(ctx, &cidp.AdminInitiateAuthInput{
			UserPoolId: pool.UserPool.Id, ClientId: client, AuthFlow: cognito.AuthFlowTypeAdminUserPasswordAuth,
			AuthParameters: map[string]string{"USERNAME": *user, "PASSWORD": "Passw0rd!"},
		})).AuthenticationResult.IdToken
	}
	good, wrongAudience := token(web), token(other)
	queueClient := sqs.NewFromConfig(edge.Config())
	queue := httpAPIMust[*sqs.CreateQueueOutput](t)(queueClient.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("http-api")}))
	client := gw.NewFromConfig(edge.Config())
	api := httpAPIMust[*gw.CreateApiOutput](t)(client.CreateApi(ctx, &gw.CreateApiInput{Name: aws.String("jwt"), ProtocolType: gwtypes.ProtocolTypeHttp}))
	auth := httpAPIMust[*gw.CreateAuthorizerOutput](t)(client.CreateAuthorizer(ctx, &gw.CreateAuthorizerInput{
		ApiId: api.ApiId, Name: aws.String("cognito"), AuthorizerType: gwtypes.AuthorizerTypeJwt, IdentitySource: []string{"$request.header.Authorization"},
		JwtConfiguration: &gwtypes.JWTConfiguration{Issuer: aws.String(fmt.Sprintf("http://localhost:%d/%s", awslocal.DefaultPort, *pool.UserPool.Id)), Audience: []string{*web}},
	}))
	integration := httpAPIMust[*gw.CreateIntegrationOutput](t)(client.CreateIntegration(ctx, &gw.CreateIntegrationInput{
		ApiId: api.ApiId, IntegrationType: gwtypes.IntegrationTypeAwsProxy, IntegrationSubtype: aws.String("SQS-SendMessage"),
		PayloadFormatVersion: aws.String("1.0"), RequestParameters: map[string]string{
			"QueueUrl": *queue.QueueUrl, "MessageBody": "$request.body.message",
		},
	}))
	httpAPIMust[*gw.CreateRouteOutput](t)(client.CreateRoute(ctx, &gw.CreateRouteInput{
		ApiId: api.ApiId, RouteKey: aws.String("POST /jobs"), AuthorizationType: gwtypes.AuthorizationTypeJwt,
		AuthorizerId: auth.AuthorizerId, Target: aws.String("integrations/" + *integration.IntegrationId),
	}))
	httpAPIMust[*gw.CreateStageOutput](t)(client.CreateStage(ctx, &gw.CreateStageInput{ApiId: api.ApiId, StageName: aws.String("$default"), AutoDeploy: aws.Bool(true)}))
	path := edge.URL + "/_aws-local/execute-api/" + *api.ApiId + "/jobs"
	const body = `{"message":"queued through API Gateway"}`
	callHTTPAPI(t, path, "POST", wrongAudience, body, 401)
	callHTTPAPI(t, path, "POST", good, body, 200)
	clock.Advance(2 * time.Hour)
	callHTTPAPI(t, path, "POST", good, body, 401)
	messages := httpAPIMust[*sqs.ReceiveMessageOutput](t)(queueClient.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{
		QueueUrl: queue.QueueUrl, MaxNumberOfMessages: 10,
	})).Messages
	if len(messages) != 1 || aws.ToString(messages[0].Body) != "queued through API Gateway" {
		t.Fatalf("queued messages: %v", messages)
	}
}

func TestHTTPAPIRequestAuthorizerCache(t *testing.T) {
	st, edge, clock := open(t)
	st.SetEndpoint(edge.URL)
	var calls atomic.Int32
	fake := st.Runtime().(*containerstest.Runtime)
	fake.Handler = func(containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var event map[string]any
			if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			if event["type"] == "REQUEST" {
				calls.Add(1)
				sources, _ := event["identitySource"].([]any)
				json.NewEncoder(w).Encode(map[string]any{"isAuthorized": len(sources) == 1 && sources[0] == "Bearer yes",
					"context": map[string]any{"name": "ana"}})
				return
			}
			json.NewEncoder(w).Encode(event["requestContext"].(map[string]any)["authorizer"])
		})
	}
	ctx := t.Context()
	fn := httpAPIFunction(t, edge, "http-auth")
	client := gw.NewFromConfig(edge.Config())
	api := httpAPIMust[*gw.CreateApiOutput](t)(client.CreateApi(ctx, &gw.CreateApiInput{
		Name: aws.String("request-auth"), ProtocolType: gwtypes.ProtocolTypeHttp, Target: fn,
	}))
	auth := httpAPIMust[*gw.CreateAuthorizerOutput](t)(client.CreateAuthorizer(ctx, &gw.CreateAuthorizerInput{
		ApiId: api.ApiId, Name: aws.String("request"), AuthorizerType: gwtypes.AuthorizerTypeRequest,
		AuthorizerUri: fn, AuthorizerPayloadFormatVersion: aws.String("2.0"), AuthorizerResultTtlInSeconds: aws.Int32(10),
		EnableSimpleResponses: aws.Bool(true), IdentitySource: []string{"$request.header.Authorization"},
	}))
	integrations := httpAPIMust[*gw.GetIntegrationsOutput](t)(client.GetIntegrations(ctx, &gw.GetIntegrationsInput{ApiId: api.ApiId}))
	httpAPIMust[*gw.CreateRouteOutput](t)(client.CreateRoute(ctx, &gw.CreateRouteInput{
		ApiId: api.ApiId, RouteKey: aws.String("GET /secret"), AuthorizationType: gwtypes.AuthorizationTypeCustom,
		AuthorizerId: auth.AuthorizerId, Target: aws.String("integrations/" + *integrations.Items[0].IntegrationId),
	}))
	path := edge.URL + "/_aws-local/execute-api/" + *api.ApiId + "/secret"
	callHTTPAPI(t, path, "GET", "", "", 401)
	callHTTPAPI(t, path, "GET", "no", "", 403)
	for range 2 {
		if got := callHTTPAPI(t, path, "GET", "yes", "", 200); got != `{"lambda":{"name":"ana"}}` {
			t.Fatal(got)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("authorizer invocations before TTL: %d", calls.Load())
	}
	clock.Advance(11 * time.Second)
	st.Tick(ctx)
	callHTTPAPI(t, path, "GET", "yes", "", 200)
	if calls.Load() != 3 {
		t.Fatalf("authorizer invocations after TTL: %d", calls.Load())
	}
}

func TestHTTPAPIImportAndSnapshots(t *testing.T) {
	st, edge, _ := open(t)
	st.SetEndpoint(edge.URL)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.URL.Path)
	}))
	defer backend.Close()
	spec := func(target string) string {
		return `{"openapi":"3.0.1","info":{"title":"import","version":"1"},"paths":{"/ping":{"get":{"x-amazon-apigateway-integration":{"type":"http_proxy","httpMethod":"GET","payloadFormatVersion":"1.0","uri":"` + backend.URL + target + `"}}}}}`
	}
	ctx := t.Context()
	client := gw.NewFromConfig(edge.Config())
	api := httpAPIMust[*gw.ImportApiOutput](t)(client.ImportApi(ctx, &gw.ImportApiInput{Body: aws.String(spec("/before"))}))
	deployment := httpAPIMust[*gw.CreateDeploymentOutput](t)(client.CreateDeployment(ctx, &gw.CreateDeploymentInput{ApiId: api.ApiId}))
	stage := httpAPIMust[*gw.CreateStageOutput](t)(client.CreateStage(ctx, &gw.CreateStageInput{
		ApiId: api.ApiId, StageName: aws.String("prod"), DeploymentId: deployment.DeploymentId,
	}))
	path := edge.URL + "/_aws-local/execute-api/" + *api.ApiId + "/prod/ping"
	httpAPIMust[*gw.ReimportApiOutput](t)(client.ReimportApi(ctx, &gw.ReimportApiInput{ApiId: api.ApiId, Body: aws.String(spec("/after"))}))
	if got := callHTTPAPI(t, path, "GET", "", "", 200); got != "/before" {
		t.Fatal(got)
	}
	export := httpAPIMust[*gw.ExportApiOutput](t)(client.ExportApi(ctx, &gw.ExportApiInput{
		ApiId: api.ApiId, Specification: aws.String("OAS30"), OutputType: aws.String("JSON"), StageName: stage.StageName,
	}))
	if !bytes.Contains(export.Body, []byte("/before")) || bytes.Contains(export.Body, []byte("/after")) {
		t.Fatalf("exported stage: %s", export.Body)
	}
	httpAPIMust[*gw.CreateDeploymentOutput](t)(client.CreateDeployment(ctx, &gw.CreateDeploymentInput{ApiId: api.ApiId, StageName: stage.StageName}))
	if got := callHTTPAPI(t, path, "GET", "", "", 200); got != "/after" {
		t.Fatal(got)
	}
}

func TestHTTPAPILambdaPayloadV1(t *testing.T) {
	st, edge, _ := open(t)
	st.SetEndpoint(edge.URL)
	events := make(chan map[string]any, 1)
	st.Runtime().(*containerstest.Runtime).Handler = func(containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var event map[string]any
			if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			events <- event
			io.WriteString(w, `{"statusCode":200,"multiValueHeaders":{"X-Result":["one","two"]},"body":"AAE=","isBase64Encoded":true}`)
		})
	}
	ctx := t.Context()
	fn := httpAPIFunction(t, edge, "http-v1")
	client := gw.NewFromConfig(edge.Config())
	api := httpAPIMust[*gw.CreateApiOutput](t)(client.CreateApi(ctx, &gw.CreateApiInput{
		Name: aws.String("v1"), ProtocolType: gwtypes.ProtocolTypeHttp,
	}))
	i := httpAPIMust[*gw.CreateIntegrationOutput](t)(client.CreateIntegration(ctx, &gw.CreateIntegrationInput{
		ApiId: api.ApiId, IntegrationType: gwtypes.IntegrationTypeAwsProxy, PayloadFormatVersion: aws.String("1.0"), IntegrationUri: fn,
		ResponseParameters: map[string]map[string]string{"200": {"overwrite:statuscode": "201"}},
	}))
	httpAPIMust[*gw.CreateRouteOutput](t)(client.CreateRoute(ctx, &gw.CreateRouteInput{
		ApiId: api.ApiId, RouteKey: aws.String("ANY /data/{name}"), Target: aws.String("integrations/" + *i.IntegrationId),
	}))
	httpAPIMust[*gw.CreateStageOutput](t)(client.CreateStage(ctx, &gw.CreateStageInput{
		ApiId: api.ApiId, StageName: aws.String("prod"), AutoDeploy: aws.Bool(true), StageVariables: map[string]string{"mode": "test"},
	}))
	path := edge.URL + "/_aws-local/execute-api/" + *api.ApiId + "/prod/data/sample?k=one&k=two"
	req := httpAPIMust[*http.Request](t)(http.NewRequestWithContext(ctx, "POST", path, bytes.NewReader([]byte{0, 1, 2})))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Add("X-Test", "one")
	req.Header.Add("X-Test", "two")
	res := httpAPIMust[*http.Response](t)(http.DefaultClient.Do(req))
	defer res.Body.Close()
	if body := httpAPIMust[[]byte](t)(io.ReadAll(res.Body)); res.StatusCode != 201 || !bytes.Equal(body, []byte{0, 1}) ||
		strings.Join(res.Header.Values("X-Result"), ",") != "one,two" {
		t.Fatalf("Lambda proxy returned %d %v %v", res.StatusCode, res.Header, body)
	}
	event := <-events
	for member, want := range map[string]any{"version": "1.0", "httpMethod": "POST", "path": "/data/sample", "body": "AAEC", "isBase64Encoded": true} {
		if event[member] != want {
			t.Errorf("event[%q] = %v, want %v", member, event[member], want)
		}
	}
	for member, want := range map[string]string{
		"pathParameters": `{"name":"sample"}`, "stageVariables": `{"mode":"test"}`,
		"multiValueQueryStringParameters": `{"k":["one","two"]}`,
	} {
		if got := string(httpAPIMust[[]byte](t)(json.Marshal(event[member]))); got != want {
			t.Errorf("event[%q] = %s, want %s", member, got, want)
		}
	}
	if got := event["multiValueHeaders"].(map[string]any)["x-test"].([]any); len(got) != 2 || got[0] != "one" || got[1] != "two" {
		t.Errorf("event headers = %v", got)
	}
}
