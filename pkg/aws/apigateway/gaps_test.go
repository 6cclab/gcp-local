package apigateway_test

import (
	"archive/zip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	apigw "github.com/aws/aws-sdk-go-v2/service/apigateway"
	"github.com/aws/aws-sdk-go-v2/service/apigateway/types"
	apigwv2 "github.com/aws/aws-sdk-go-v2/service/apigatewayv2"
	v2types "github.com/aws/aws-sdk-go-v2/service/apigatewayv2/types"

	"github.com/6cclab/stackyard/pkg/aws/apigateway"
	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/edge"
)

// stageVarMock makes GET /hello on a new API answer with the stage's name
// variable, from a MOCK integration.
func (e *env) helloAPI(name string) (api, res string) {
	e.t.Helper()
	api, root := e.newAPI(name)
	res = e.resource(api, root, "hello")
	e.mock(api, res, "GET", "", nil)
	e.integrationResponse(api, res, "GET", "200", "", nil, map[string]string{"application/json": `{"name":"$stageVariables.name","domain":"$context.domainName"}`})
	return api, res
}

func TestCustomDomainMapsStagesByBasePath(t *testing.T) {
	e := start(t)
	ctx := e.ctx()
	api, _ := e.helloAPI("shop")
	e.deploy(api, "blue", map[string]string{"name": "blue"})
	e.deploy(api, "green", map[string]string{"name": "green"})
	domain, err := e.c.CreateDomainName(ctx, &apigw.CreateDomainNameInput{DomainName: aws.String("Shop.Example.com"), RegionalCertificateArn: aws.String("arn:aws:acm:us-east-1:000000000000:certificate/x"),
		EndpointConfiguration: &types.EndpointConfiguration{Types: []types.EndpointType{types.EndpointTypeRegional}}})
	e.must(err)
	if !strings.HasPrefix(aws.ToString(domain.RegionalDomainName), "d-") {
		t.Fatalf("domain = %+v", domain)
	}
	for path, stage := range map[string]string{"v1": "blue", "v2": "green"} {
		_, err := e.c.CreateBasePathMapping(ctx, &apigw.CreateBasePathMappingInput{DomainName: aws.String("shop.example.com"), BasePath: aws.String(path), RestApiId: &api, Stage: aws.String(stage)})
		e.must(err)
	}

	for host, wants := range map[string][2]string{"shop.example.com": {"/v1/hello", "blue"}, "SHOP.example.com:8443": {"/v2/hello", "green"}, "shop.example.com.localhost": {"/v2/hello", "green"}} {
		r := e.send("GET", e.st.URL+wants[0], host, "", nil)
		if r.status != 200 || !strings.Contains(r.body, `"name":"`+wants[1]+`"`) || !strings.Contains(r.body, `"domain":"shop.example.com`) {
			t.Errorf("%s%s = %d %s", host, wants[0], r.status, r.body)
		}
	}
	for _, path := range []string{"/hello", "/v3/hello", "/v1/nothing"} {
		if r := e.send("GET", e.st.URL+path, "shop.example.com", "", nil); r.status != 403 {
			t.Errorf("%s = %d %s, want 403 (no mapping, or no such resource)", path, r.status, r.body)
		}
	}

	// A mapping with no stage takes the stage from the path, and a mapping with no base path catches the rest.
	_, err = e.c.CreateBasePathMapping(ctx, &apigw.CreateBasePathMappingInput{DomainName: aws.String("shop.example.com"), RestApiId: &api})
	e.must(err)
	if r := e.send("GET", e.st.URL+"/green/hello", "shop.example.com", "", nil); r.status != 200 || !strings.Contains(r.body, `"green"`) {
		t.Errorf("root mapping = %d %s", r.status, r.body)
	}

	// Deleting the domain stops serving it.
	_, err = e.c.DeleteDomainName(ctx, &apigw.DeleteDomainNameInput{DomainName: aws.String("shop.example.com")})
	e.must(err)
	if r := e.send("GET", e.st.URL+"/v1/hello", "shop.example.com", "", nil); r.status == 200 {
		t.Errorf("a deleted domain answered %d %s", r.status, r.body)
	}
}

func TestDisableExecuteAPIEndpointStillServesTheDomain(t *testing.T) {
	e := start(t)
	ctx := e.ctx()
	out, err := e.c.CreateRestApi(ctx, &apigw.CreateRestApiInput{Name: aws.String("only-domain"), DisableExecuteApiEndpoint: true})
	e.must(err)
	api := aws.ToString(out.Id)
	res := e.resource(api, aws.ToString(out.RootResourceId), "hello")
	e.mock(api, res, "GET", "", nil)
	e.integrationResponse(api, res, "GET", "200", "", nil, map[string]string{"application/json": `{"name":"$stageVariables.name"}`})
	e.deploy(api, "prod", map[string]string{"name": "x"})
	_, err = e.c.CreateDomainName(ctx, &apigw.CreateDomainNameInput{DomainName: aws.String("only.example.com")})
	e.must(err)
	_, err = e.c.CreateBasePathMapping(ctx, &apigw.CreateBasePathMappingInput{DomainName: aws.String("only.example.com"), RestApiId: &api, Stage: aws.String("prod")})
	e.must(err)
	if r := e.get(api, "prod", "/hello"); r.status != 403 {
		t.Errorf("default endpoint = %d %s, want 403", r.status, r.body)
	}
	if r := e.callHost("GET", api, "prod", "/hello", "", nil); r.status != 403 {
		t.Errorf("host form = %d %s, want 403", r.status, r.body)
	}
	if r := e.send("GET", e.st.URL+"/hello", "only.example.com", "", nil); r.status != 200 {
		t.Errorf("domain = %d %s", r.status, r.body)
	}
}

func TestHTTPAPIMappingsServeHTTPAndWebSocketAPIs(t *testing.T) {
	e := start(t)
	ctx := e.ctx()
	arn := e.lambda.on("echo", func(payload []byte) (string, string) {
		var ev map[string]any
		json.Unmarshal(payload, &ev)
		return `{"statusCode":200,"body":"` + ev["rawPath"].(string) + " on " + context_(ev)["domainName"].(string) + `"}`, ""
	})
	api, err := e.v2.CreateApi(ctx, &apigwv2.CreateApiInput{Name: aws.String("http"), ProtocolType: v2types.ProtocolTypeHttp, Target: aws.String(arn)})
	e.must(err)
	_, err = e.v2.CreateDomainName(ctx, &apigwv2.CreateDomainNameInput{DomainName: aws.String("api.example.com")})
	e.must(err)
	_, err = e.v2.CreateApiMapping(ctx, &apigwv2.CreateApiMappingInput{DomainName: aws.String("api.example.com"), ApiId: api.ApiId, Stage: aws.String("$default"), ApiMappingKey: aws.String("orders/v1")})
	e.must(err)
	r := e.send("GET", e.st.URL+"/orders/v1/ping", "api.example.com", "", nil)
	if r.status != 200 || r.body != "/ping on api.example.com" {
		t.Errorf("HTTP API through its mapping = %d %q", r.status, r.body)
	}
	if r := e.send("GET", e.st.URL+"/orders/ping", "api.example.com", "", nil); r.status != 403 {
		t.Errorf("a path outside the mapping = %d %q", r.status, r.body)
	}

	// A WebSocket API on the same domain, under another key, takes connections.
	calls := newLambdaCalls()
	wsArn := e.lambda.on("chat", func(payload []byte) (string, string) { calls.record(payload); return `{"statusCode":200}`, "" })
	ws := e.newWebSocketAPI("chat", wsArn, "$connect", "$default")
	_, err = e.v2.CreateApiMapping(ctx, &apigwv2.CreateApiMappingInput{DomainName: aws.String("api.example.com"), ApiId: aws.String(ws.id), Stage: aws.String("prod"), ApiMappingKey: aws.String("chat")})
	e.must(err)
	d := websocketDialer(e)
	conn, _, err := d.Dial("ws://api.example.com/chat", nil)
	if err != nil {
		t.Fatalf("connect through the mapping: %v", err)
	}
	defer conn.Close()
	if rc := context_(calls.next(t)); rc["domainName"] != "api.example.com" || rc["stage"] != "prod" {
		t.Errorf("$connect context = %v", rc)
	}
}

// backend counts the calls a Lambda function gets, and answers with the call number.
func (e *env) countingFunction(name string) (arn string, calls *atomic.Int32) {
	calls = &atomic.Int32{}
	arn = e.lambda.on(name, func(payload []byte) (string, string) {
		var ev map[string]any
		json.Unmarshal(payload, &ev)
		q, _ := ev["queryStringParameters"].(map[string]any)
		n := calls.Add(1)
		out, _ := json.Marshal(map[string]any{"statusCode": 200, "body": strings.TrimSpace(strings.Join([]string{"call", itoa(int(n)), "q=" + str(q["q"])}, " "))})
		return string(out), ""
	})
	return arn, calls
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func str(v any) string { s, _ := v.(string); return s }

func TestStageCache(t *testing.T) {
	e := start(t)
	ctx := e.ctx()
	api, root := e.newAPI("cached")
	items := e.resource(api, root, "items")
	arn, calls := e.countingFunction("items")
	e.route(api, items, "GET", &apigw.PutMethodInput{RequestParameters: map[string]bool{"method.request.querystring.q": false}},
		&apigw.PutIntegrationInput{Type: types.IntegrationTypeAwsProxy, IntegrationHttpMethod: aws.String("POST"), Uri: aws.String(lambdaURI(arn)),
			CacheKeyParameters: []string{"method.request.querystring.q"}})
	e.route(api, items, "POST", nil, &apigw.PutIntegrationInput{Type: types.IntegrationTypeAwsProxy, IntegrationHttpMethod: aws.String("POST"), Uri: aws.String(lambdaURI(arn))})
	_, err := e.c.CreateDeployment(ctx, &apigw.CreateDeploymentInput{RestApiId: &api, StageName: aws.String("prod"), CacheClusterEnabled: aws.Bool(true), CacheClusterSize: types.CacheClusterSizeSize0Point5Gb})
	e.must(err)
	patch := func(ops ...types.PatchOperation) {
		t.Helper()
		_, err := e.c.UpdateStage(ctx, &apigw.UpdateStageInput{RestApiId: &api, StageName: aws.String("prod"), PatchOperations: ops})
		e.must(err)
	}
	replace := func(path, value string) types.PatchOperation {
		return types.PatchOperation{Op: types.OpReplace, Path: aws.String(path), Value: aws.String(value)}
	}

	// Caching is off until a method setting turns it on.
	e.get(api, "prod", "/items?q=a")
	e.get(api, "prod", "/items?q=a")
	if n := calls.Load(); n != 2 {
		t.Fatalf("calls with caching off = %d, want 2", n)
	}
	calls.Store(0)
	patch(replace("/*/*/caching/enabled", "true"), replace("/*/*/caching/ttlInSeconds", "60"))

	first := e.get(api, "prod", "/items?q=a")
	again := e.get(api, "prod", "/items?q=a&ignored=1") // the query string that isn't a cache key doesn't matter
	other := e.get(api, "prod", "/items?q=b")
	if first.body != "call 1 q=a" || again.body != "call 1 q=a" || other.body != "call 2 q=b" || calls.Load() != 2 {
		t.Fatalf("bodies %q %q %q after %d calls", first.body, again.body, other.body, calls.Load())
	}
	// Only GET is cached.
	e.call("POST", api, "prod", "/items", "", nil)
	e.call("POST", api, "prod", "/items", "", nil)
	if n := calls.Load(); n != 4 {
		t.Fatalf("calls after two POSTs = %d, want 4", n)
	}

	// The TTL runs on the service clock.
	e.clock.Advance(59 * time.Second)
	if r := e.get(api, "prod", "/items?q=a"); r.body != "call 1 q=a" {
		t.Errorf("before the TTL: %q", r.body)
	}
	e.clock.Advance(time.Second)
	if r := e.get(api, "prod", "/items?q=a"); r.body != "call 5 q=a" {
		t.Errorf("after the TTL: %q", r.body)
	}

	// FlushStageCache empties it.
	_, err = e.c.FlushStageCache(ctx, &apigw.FlushStageCacheInput{RestApiId: &api, StageName: aws.String("prod")})
	e.must(err)
	if r := e.get(api, "prod", "/items?q=a"); r.body != "call 6 q=a" {
		t.Errorf("after FlushStageCache: %q", r.body)
	}
	if r := e.get(api, "prod", "/items?q=a"); r.body != "call 6 q=a" {
		t.Errorf("served again from the cache: %q", r.body)
	}

	// An unsigned Cache-Control: max-age=0 is ignored, with a warning, by default.
	r := e.get(api, "prod", "/items?q=a", "Cache-Control", "max-age=0")
	if r.body != "call 6 q=a" || !strings.Contains(r.header.Get("Warning"), "199") {
		t.Errorf("unsigned invalidation: %q, Warning %q", r.body, r.header.Get("Warning"))
	}
	// A signed one refreshes the entry.
	signed := e.get(api, "prod", "/items?q=a", "Cache-Control", "max-age=0", "Authorization", "AWS4-HMAC-SHA256 Credential=test/20261204/us-east-1/execute-api/aws4_request, SignedHeaders=host, Signature=00")
	if signed.body != "call 7 q=a" || signed.header.Get("Warning") != "" {
		t.Errorf("signed invalidation: %q, Warning %q", signed.body, signed.header.Get("Warning"))
	}
	if r := e.get(api, "prod", "/items?q=a"); r.body != "call 7 q=a" {
		t.Errorf("after the refresh: %q", r.body)
	}
	// The strategy for callers who may not invalidate.
	patch(replace("/*/*/caching/unauthorizedCacheControlHeaderStrategy", "FAIL_WITH_403"))
	if r := e.get(api, "prod", "/items?q=a", "Cache-Control", "max-age=0"); r.status != 403 {
		t.Errorf("FAIL_WITH_403: %d %s", r.status, r.body)
	}
	patch(replace("/*/*/caching/requireAuthorizationForCacheControl", "false"))
	if r := e.get(api, "prod", "/items?q=a", "Cache-Control", "max-age=0"); r.body != "call 8 q=a" {
		t.Errorf("no authorization required: %q", r.body)
	}

	// Turning the cluster off drops what it held and stops caching.
	patch(replace("/cacheClusterEnabled", "false"))
	e.get(api, "prod", "/items?q=a")
	e.get(api, "prod", "/items?q=a")
	if n := calls.Load(); n != 10 {
		t.Errorf("calls with the cache cluster off = %d, want 10", n)
	}
}

func TestStageCanary(t *testing.T) {
	e := start(t)
	ctx := e.ctx()
	api, res := e.helloAPI("canary")
	e.deploy(api, "prod", map[string]string{"name": "stable"})
	// The canary deployment answers differently.
	_, err := e.c.UpdateIntegrationResponse(ctx, &apigw.UpdateIntegrationResponseInput{RestApiId: &api, ResourceId: &res, HttpMethod: aws.String("GET"), StatusCode: aws.String("200"),
		PatchOperations: []types.PatchOperation{{Op: types.OpReplace, Path: aws.String("/responseTemplates/application~1json"), Value: aws.String(`{"name":"$stageVariables.name","release":"canary"}`)}}})
	e.must(err)
	deployment, err := e.c.CreateDeployment(ctx, &apigw.CreateDeploymentInput{RestApiId: &api, StageName: aws.String("prod"),
		CanarySettings: &types.DeploymentCanarySettings{PercentTraffic: 50, StageVariableOverrides: map[string]string{"name": "preview"}}})
	e.must(err)
	stage, err := e.c.GetStage(ctx, &apigw.GetStageInput{RestApiId: &api, StageName: aws.String("prod")})
	e.must(err)
	if cs := stage.CanarySettings; cs == nil || aws.ToString(cs.DeploymentId) != aws.ToString(deployment.Id) || cs.PercentTraffic != 50 || cs.StageVariableOverrides["name"] != "preview" {
		t.Fatalf("canary settings = %+v", stage.CanarySettings)
	}
	if aws.ToString(stage.DeploymentId) == aws.ToString(deployment.Id) {
		t.Fatal("the canary deployment replaced the stage's")
	}

	roll := func(v float64) response {
		e.rolls.Store(func() float64 { return v })
		return e.get(api, "prod", "/hello")
	}
	if r := roll(0.49); !strings.Contains(r.body, `"release":"canary"`) || !strings.Contains(r.body, `"name":"preview"`) {
		t.Errorf("a roll inside the canary's share: %s", r.body)
	}
	if r := roll(0.5); strings.Contains(r.body, "canary") || !strings.Contains(r.body, `"name":"stable"`) {
		t.Errorf("a roll outside the canary's share: %s", r.body)
	}

	// Raising the share to 100% sends everything to the canary; removing it ends the split.
	_, err = e.c.UpdateStage(ctx, &apigw.UpdateStageInput{RestApiId: &api, StageName: aws.String("prod"), PatchOperations: []types.PatchOperation{
		{Op: types.OpReplace, Path: aws.String("/canarySettings/percentTraffic"), Value: aws.String("100")}}})
	e.must(err)
	if r := roll(0.999); !strings.Contains(r.body, "canary") {
		t.Errorf("at 100%%: %s", r.body)
	}
	_, err = e.c.UpdateStage(ctx, &apigw.UpdateStageInput{RestApiId: &api, StageName: aws.String("prod"), PatchOperations: []types.PatchOperation{
		{Op: types.OpRemove, Path: aws.String("/canarySettings")}}})
	e.must(err)
	if r := roll(0); strings.Contains(r.body, "canary") {
		t.Errorf("after removing the canary: %s", r.body)
	}
	if _, err := e.c.CreateDeployment(ctx, &apigw.CreateDeploymentInput{RestApiId: &api, StageName: aws.String("missing"),
		CanarySettings: &types.DeploymentCanarySettings{PercentTraffic: 10}}); code(err) != "BadRequestException" {
		t.Errorf("a canary on a stage that doesn't exist: %v", err)
	}
}

func TestCanaryUsesTheStageCacheOnlyWhenAsked(t *testing.T) {
	e := start(t)
	ctx := e.ctx()
	api, root := e.newAPI("canary-cache")
	res := e.resource(api, root, "hello")
	arn, calls := e.countingFunction("hello")
	e.proxy(api, res, "GET", arn)
	_, err := e.c.CreateDeployment(ctx, &apigw.CreateDeploymentInput{RestApiId: &api, StageName: aws.String("prod"), CacheClusterEnabled: aws.Bool(true)})
	e.must(err)
	_, err = e.c.UpdateStage(ctx, &apigw.UpdateStageInput{RestApiId: &api, StageName: aws.String("prod"), PatchOperations: []types.PatchOperation{
		{Op: types.OpReplace, Path: aws.String("/*/*/caching/enabled"), Value: aws.String("true")}}})
	e.must(err)
	_, err = e.c.CreateDeployment(ctx, &apigw.CreateDeploymentInput{RestApiId: &api, StageName: aws.String("prod"), CanarySettings: &types.DeploymentCanarySettings{PercentTraffic: 100}})
	e.must(err)
	e.get(api, "prod", "/hello")
	e.get(api, "prod", "/hello")
	if n := calls.Load(); n != 2 {
		t.Fatalf("calls with canary requests that don't use the stage cache = %d, want 2", n)
	}
	_, err = e.c.UpdateStage(ctx, &apigw.UpdateStageInput{RestApiId: &api, StageName: aws.String("prod"), PatchOperations: []types.PatchOperation{
		{Op: types.OpReplace, Path: aws.String("/canarySettings/useStageCache"), Value: aws.String("true")}}})
	e.must(err)
	e.get(api, "prod", "/hello")
	e.get(api, "prod", "/hello")
	if n := calls.Load(); n != 3 {
		t.Fatalf("calls with useStageCache = %d, want 3", n)
	}
}

func TestHTTPAPIThrottling(t *testing.T) {
	e := start(t)
	ctx := e.ctx()
	arn, calls := e.countingFunction("ping")
	api, err := e.v2.CreateApi(ctx, &apigwv2.CreateApiInput{Name: aws.String("throttled"), ProtocolType: v2types.ProtocolTypeHttp, Target: aws.String(arn), RouteKey: aws.String("GET /ping")})
	e.must(err)
	_, err = e.v2.CreateRoute(ctx, &apigwv2.CreateRouteInput{ApiId: api.ApiId, RouteKey: aws.String("GET /free"), Target: aws.String("integrations/" + e.firstIntegration(aws.ToString(api.ApiId)))})
	e.must(err)
	_, err = e.v2.UpdateStage(ctx, &apigwv2.UpdateStageInput{ApiId: api.ApiId, StageName: aws.String("$default"),
		DefaultRouteSettings: &v2types.RouteSettings{ThrottlingBurstLimit: aws.Int32(5), ThrottlingRateLimit: aws.Float64(5)},
		RouteSettings:        map[string]v2types.RouteSettings{"GET /ping": {ThrottlingBurstLimit: aws.Int32(2), ThrottlingRateLimit: aws.Float64(1)}}})
	e.must(err)
	ping := func() int {
		return e.send("GET", e.st.URL+"/ping", aws.ToString(api.ApiId)+".execute-api.us-east-1.localhost", "", nil).status
	}
	free := func() int {
		return e.send("GET", e.st.URL+"/free", aws.ToString(api.ApiId)+".execute-api.us-east-1.localhost", "", nil).status
	}
	if a, b, c := ping(), ping(), ping(); a != 200 || b != 200 || c != 429 {
		t.Fatalf("burst of 2 on the route: %d %d %d", a, b, c)
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("function calls = %d, want 2: a throttled request doesn't reach it", n)
	}
	// The stage's default limit covers the other routes, with its own bucket.
	var got []int
	for i := 0; i < 6; i++ {
		got = append(got, free())
	}
	if got[0] != 200 || got[4] != 200 || got[5] != 429 {
		t.Errorf("burst of 5 on the default: %v", got)
	}
	e.clock.Advance(time.Second)
	if ping() != 200 || ping() != 429 {
		t.Error("the route's bucket should have one token a second later")
	}
	if r := e.send("GET", e.st.URL+"/ping", aws.ToString(api.ApiId)+".execute-api.us-east-1.localhost", "", nil); r.status != 429 || !strings.Contains(r.body, "Too Many Requests") {
		t.Errorf("throttled response = %d %q", r.status, r.body)
	}
}

func (e *env) firstIntegration(api string) string {
	e.t.Helper()
	out, err := e.v2.GetIntegrations(e.ctx(), &apigwv2.GetIntegrationsInput{ApiId: &api})
	e.must(err)
	return aws.ToString(out.Items[0].IntegrationId)
}

func TestPrivateAPIs(t *testing.T) {
	e := start(t)
	ctx := e.ctx()
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"execute-api:Invoke","Resource":"execute-api:/*",
		"Condition":{"StringEquals":{"aws:SourceVpce":"vpce-abc"}}}]}`
	out, err := e.c.CreateRestApi(ctx, &apigw.CreateRestApiInput{Name: aws.String("internal"), Policy: aws.String(policy),
		EndpointConfiguration: &types.EndpointConfiguration{Types: []types.EndpointType{types.EndpointTypePrivate}, VpcEndpointIds: []string{"vpce-abc"}}})
	e.must(err)
	api := aws.ToString(out.Id)
	res := e.resource(api, aws.ToString(out.RootResourceId), "hello")
	e.mock(api, res, "GET", "", nil)
	e.integrationResponse(api, res, "GET", "200", "", nil, map[string]string{"application/json": `{"private":true}`})
	e.deploy(api, "prod", nil)

	if r := e.get(api, "prod", "/hello"); r.status != 403 {
		t.Errorf("the public endpoint = %d %s, want 403", r.status, r.body)
	}
	if r := e.callHost("GET", api, "prod", "/hello", "", nil); r.status != 403 {
		t.Errorf("the public host = %d %s, want 403", r.status, r.body)
	}
	// Through a VPC endpoint: the host form with the endpoint in it.
	if r := e.send("GET", e.st.URL+"/prod/hello", api+"-vpce-abc.execute-api.us-east-1.localhost", "", nil); r.status != 200 || r.body != `{"private":true}` {
		t.Errorf("{api}-{vpce} host = %d %s", r.status, r.body)
	}
	// The endpoint's own name with the x-apigw-api-id header.
	if r := e.send("GET", e.st.URL+"/prod/hello", "vpce-abc.execute-api.us-east-1.vpce.localhost", "", map[string]string{"X-Apigw-Api-Id": api}); r.status != 200 {
		t.Errorf("endpoint DNS name with the API header = %d %s", r.status, r.body)
	}
	if r := e.send("GET", e.st.URL+"/prod/hello", "vpce-abc.execute-api.us-east-1.vpce.localhost", "", nil); r.status == 200 {
		t.Errorf("endpoint DNS name without the API header = %d %s", r.status, r.body)
	}
	// A VPC endpoint that isn't in EC2, or that the policy doesn't allow.
	for _, vpce := range []string{"vpce-zzz", "vpce-other"} {
		if r := e.send("GET", e.st.URL+"/prod/hello", api+"-"+vpce+".execute-api.us-east-1.localhost", "", nil); r.status != 403 {
			t.Errorf("%s = %d %s, want 403", vpce, r.status, r.body)
		}
	}
	// The header alone names no endpoint, so a policy that needs one refuses it.
	if r := e.call("GET", api, "prod", "/hello", "", map[string]string{"X-Apigw-Api-Id": api}); r.status != 403 || !strings.Contains(r.body, "execute-api:Invoke") {
		t.Errorf("header alone = %d %s", r.status, r.body)
	}
	// A policy that allows everyone doesn't make a private API public: the request still has to come through an endpoint.
	everyone := `{"Statement":[{"Effect":"Allow","Principal":"*","Action":"execute-api:Invoke","Resource":"*"}]}`
	_, err = e.c.UpdateRestApi(ctx, &apigw.UpdateRestApiInput{RestApiId: &api, PatchOperations: []types.PatchOperation{{Op: types.OpReplace, Path: aws.String("/policy"), Value: aws.String(everyone)}}})
	e.must(err)
	e.deploy(api, "prod", nil)
	if r := e.get(api, "prod", "/hello"); r.status != 403 {
		t.Errorf("a permissive policy, through the public endpoint = %d %s, want 403", r.status, r.body)
	}
	if r := e.send("GET", e.st.URL+"/prod/hello", api+"-vpce-other.execute-api.us-east-1.localhost", "", nil); r.status != 200 {
		t.Errorf("a permissive policy, through an endpoint = %d %s", r.status, r.body)
	}
}

func TestUsageSurvivesARestart(t *testing.T) {
	e := start(t)
	ctx := e.ctx()
	api, _ := e.helloAPI("metered")
	e.deploy(api, "prod", map[string]string{"name": "x"})
	// Make the method need a key.
	resources, err := e.c.GetResources(ctx, &apigw.GetResourcesInput{RestApiId: &api})
	e.must(err)
	for _, r := range resources.Items {
		if aws.ToString(r.Path) == "/hello" {
			_, err := e.c.UpdateMethod(ctx, &apigw.UpdateMethodInput{RestApiId: &api, ResourceId: r.Id, HttpMethod: aws.String("GET"),
				PatchOperations: []types.PatchOperation{{Op: types.OpReplace, Path: aws.String("/apiKeyRequired"), Value: aws.String("true")}}})
			e.must(err)
		}
	}
	e.deploy(api, "prod", map[string]string{"name": "x"})
	key, err := e.c.CreateApiKey(ctx, &apigw.CreateApiKeyInput{Name: aws.String("k"), Enabled: true})
	e.must(err)
	plan, err := e.c.CreateUsagePlan(ctx, &apigw.CreateUsagePlanInput{Name: aws.String("small"), Quota: &types.QuotaSettings{Limit: 5, Period: types.QuotaPeriodTypeDay},
		ApiStages: []types.ApiStage{{ApiId: &api, Stage: aws.String("prod")}}})
	e.must(err)
	_, err = e.c.CreateUsagePlanKey(ctx, &apigw.CreateUsagePlanKeyInput{UsagePlanId: plan.Id, KeyId: key.Id, KeyType: aws.String("API_KEY")})
	e.must(err)
	call := func(e *env) int {
		return e.get(api, "prod", "/hello", "X-Api-Key", aws.ToString(key.Value)).status
	}
	for i := 0; i < 3; i++ {
		if s := call(e); s != 200 {
			t.Fatalf("call %d = %d", i, s)
		}
	}
	day := e.clock.Now().Format("2006-01-02")
	usage := func(e *env) [][]int64 {
		out, err := e.c.GetUsage(ctx, &apigw.GetUsageInput{UsagePlanId: plan.Id, StartDate: aws.String(day), EndDate: aws.String(day)})
		e.must(err)
		return out.Items[aws.ToString(key.Id)]
	}
	if got := usage(e); len(got) != 1 || got[0][0] != 3 || got[0][1] != 2 {
		t.Fatalf("usage = %v, want [[3 2]]", got)
	}

	e2 := e.restart()
	if got := usage(e2); len(got) != 1 || got[0][0] != 3 || got[0][1] != 2 {
		t.Fatalf("usage after a restart = %v, want [[3 2]]", got)
	}
	if call(e2) != 200 || call(e2) != 200 || call(e2) != 429 {
		t.Fatal("the quota should have two requests left after the restart, and then refuse")
	}
	if got := usage(e2); got[0][0] != 5 || got[0][1] != 0 {
		t.Errorf("usage at the limit = %v", got)
	}
}

// restart closes the service and opens it again on the same state, behind a
// new edge, as stopping and starting aws-local does.
func (e *env) restart() *env {
	e.t.Helper()
	e.must(e.svc.Close())
	ed := edge.New(e.st.Creds, awslocal.DefaultRegion)
	srv := httptest.NewServer(ed)
	e.t.Cleanup(srv.Close)
	st := &awstest.Stack{URL: srv.URL, StateDir: e.st.StateDir, Edge: ed, Creds: e.st.Creds}
	n := *e
	n.st = st
	n.svc = apigateway.Open(st.StateDir, apigateway.Options{Now: e.clock.Now, Endpoint: func() string { return st.URL },
		Lambda: func() apigateway.Lambda { return e.lambda }, Edge: func() http.Handler { return ed }})
	e.t.Cleanup(func() { n.svc.Close() })
	ed.Handle("apigateway", n.svc.Handler())
	ed.Handle("apigatewayv2", n.svc.HTTPHandler())
	n.svc.RegisterGateways(ed, true, true)
	n.c = apigw.NewFromConfig(st.Config())
	n.v2 = apigwv2.NewFromConfig(st.Config())
	return &n
}

func TestVPCLinkAndClientCertificate(t *testing.T) {
	e := start(t)
	ctx := e.ctx()
	var seen atomic.Value
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Header.Clone())
		io.WriteString(w, "from the private backend")
	}))
	defer backend.Close()

	link, err := e.c.CreateVpcLink(ctx, &apigw.CreateVpcLinkInput{Name: aws.String("nlb"), TargetArns: []string{"arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/net/app/abc"}})
	e.must(err)
	if link.Status != types.VpcLinkStatusAvailable {
		t.Fatalf("VPC link = %+v", link)
	}
	cert, err := e.c.GenerateClientCertificate(ctx, &apigw.GenerateClientCertificateInput{Description: aws.String("backend")})
	e.must(err)
	if !strings.HasPrefix(aws.ToString(cert.PemEncodedCertificate), "-----BEGIN CERTIFICATE-----") || cert.ExpirationDate == nil {
		t.Fatalf("certificate = %+v", cert)
	}

	api, root := e.newAPI("private-backend")
	res := e.resource(api, root, "data")
	// A VPC link that doesn't exist is refused when the integration is made.
	e.route(api, res, "GET", nil, nil)
	if _, err := e.c.PutIntegration(ctx, &apigw.PutIntegrationInput{RestApiId: &api, ResourceId: &res, HttpMethod: aws.String("GET"), Type: types.IntegrationTypeHttpProxy,
		IntegrationHttpMethod: aws.String("GET"), Uri: aws.String(backend.URL), ConnectionType: types.ConnectionTypeVpcLink, ConnectionId: aws.String("nosuchlink")}); code(err) != "BadRequestException" {
		t.Fatalf("an integration with an unknown VPC link: %v", err)
	}
	_, err = e.c.PutIntegration(ctx, &apigw.PutIntegrationInput{RestApiId: &api, ResourceId: &res, HttpMethod: aws.String("GET"), Type: types.IntegrationTypeHttpProxy,
		IntegrationHttpMethod: aws.String("GET"), Uri: aws.String(backend.URL), ConnectionType: types.ConnectionTypeVpcLink, ConnectionId: link.Id})
	e.must(err)
	_, err = e.c.CreateDeployment(ctx, &apigw.CreateDeploymentInput{RestApiId: &api, StageName: aws.String("prod")})
	e.must(err)
	_, err = e.c.UpdateStage(ctx, &apigw.UpdateStageInput{RestApiId: &api, StageName: aws.String("prod"), PatchOperations: []types.PatchOperation{
		{Op: types.OpReplace, Path: aws.String("/clientCertificateId"), Value: cert.ClientCertificateId}}})
	e.must(err)
	if r := e.get(api, "prod", "/data"); r.status != 200 || r.body != "from the private backend" {
		t.Fatalf("through the VPC link = %d %s", r.status, r.body)
	}
	got, _ := seen.Load().(http.Header)
	if h := got.Get("X-Aws-Local-Client-Certificate"); !strings.HasPrefix(h, "-----BEGIN CERTIFICATE----- ") || strings.Contains(h, "\n") {
		t.Errorf("client certificate header = %q", h)
	}
	// Deleting the link makes the integration fail, as a missing connection does.
	_, err = e.c.DeleteVpcLink(ctx, &apigw.DeleteVpcLinkInput{VpcLinkId: link.Id})
	e.must(err)
	if r := e.get(api, "prod", "/data"); r.status < 500 {
		t.Errorf("after the link is deleted = %d %s", r.status, r.body)
	}
}

func TestHTTPAPIPrivateIntegrationThroughVPCLink(t *testing.T) {
	e := start(t)
	ctx := e.ctx()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "private:"+r.URL.Path) }))
	defer backend.Close()
	link, err := e.v2.CreateVpcLink(ctx, &apigwv2.CreateVpcLinkInput{Name: aws.String("link"), SubnetIds: []string{"subnet-1"}})
	e.must(err)
	api, err := e.v2.CreateApi(ctx, &apigwv2.CreateApiInput{Name: aws.String("private-http"), ProtocolType: v2types.ProtocolTypeHttp})
	e.must(err)
	integrate := func(uri string) string {
		out, err := e.v2.CreateIntegration(ctx, &apigwv2.CreateIntegrationInput{ApiId: api.ApiId, IntegrationType: v2types.IntegrationTypeHttpProxy, IntegrationMethod: aws.String("ANY"),
			IntegrationUri: aws.String(uri), ConnectionType: v2types.ConnectionTypeVpcLink, ConnectionId: link.VpcLinkId, PayloadFormatVersion: aws.String("1.0")})
		e.must(err)
		return aws.ToString(out.IntegrationId)
	}
	byURL, byARN := integrate(backend.URL), integrate("arn:aws:elasticloadbalancing:us-east-1:000000000000:listener/net/app/abc/def")
	for key, id := range map[string]string{"GET /url": byURL, "GET /arn": byARN} {
		_, err := e.v2.CreateRoute(ctx, &apigwv2.CreateRouteInput{ApiId: api.ApiId, RouteKey: aws.String(key), Target: aws.String("integrations/" + id)})
		e.must(err)
	}
	_, err = e.v2.CreateStage(ctx, &apigwv2.CreateStageInput{ApiId: api.ApiId, StageName: aws.String("$default"), AutoDeploy: aws.Bool(true)})
	e.must(err)
	host := aws.ToString(api.ApiId) + ".execute-api.us-east-1.localhost"
	if r := e.send("GET", e.st.URL+"/url", host, "", nil); r.status != 200 || r.body != "private:/" {
		t.Errorf("private integration by URL = %d %q", r.status, r.body)
	}
	if r := e.send("GET", e.st.URL+"/arn", host, "", nil); r.status != 500 {
		t.Errorf("private integration by load balancer ARN = %d %q, want 500: no load balancer has the listener", r.status, r.body)
	}
	_, err = e.v2.DeleteVpcLink(ctx, &apigwv2.DeleteVpcLinkInput{VpcLinkId: link.VpcLinkId})
	e.must(err)
	if r := e.send("GET", e.st.URL+"/url", host, "", nil); r.status != 500 {
		t.Errorf("after the VPC link is deleted = %d %q", r.status, r.body)
	}
}

func TestSDKGenerationAndDocumentationExport(t *testing.T) {
	e := start(t)
	ctx := e.ctx()
	api, root := e.newAPI("Pet Store")
	pets := e.resource(api, root, "pets")
	pet := e.resource(api, pets, "{petId}")
	e.mock(api, pets, "GET", "", nil)
	e.mock(api, pet, "GET", "", &apigw.PutMethodInput{RequestParameters: map[string]bool{"method.request.path.petId": true, "method.request.querystring.verbose": false}})
	e.deploy(api, "prod", nil)

	sdk, err := e.c.GetSdk(ctx, &apigw.GetSdkInput{RestApiId: &api, StageName: aws.String("prod"), SdkType: aws.String("javascript")})
	e.must(err)
	if aws.ToString(sdk.ContentType) != "application/octet-stream" || !strings.Contains(aws.ToString(sdk.ContentDisposition), "javascript_sdk.zip") {
		t.Errorf("SDK headers: %q %q", aws.ToString(sdk.ContentType), aws.ToString(sdk.ContentDisposition))
	}
	zr, err := zip.NewReader(strings.NewReader(string(sdk.Body)), int64(len(sdk.Body)))
	e.must(err)
	files := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		e.must(err)
		data, _ := io.ReadAll(rc)
		rc.Close()
		files[f.Name] = string(data)
	}
	js := files["apigClient.js"]
	for _, want := range []string{"apigClient.petsGet = function", "apigClient.petsPetIdGet = function", `"/pets/{petId}"`, `"name":"verbose"`, `"in":"query"`, ".execute-api.us-east-1.localhost"} {
		if !strings.Contains(js, want) {
			t.Errorf("apigClient.js lacks %q:\n%s", want, js)
		}
	}
	if files["package.json"] == "" || files["README.md"] == "" {
		t.Errorf("files = %v", len(files))
	}
	if node, err := exec.LookPath("node"); err == nil {
		dir := t.TempDir()
		path := filepath.Join(dir, "apigClient.js")
		e.must(os.WriteFile(path, []byte(js), 0o644))
		if out, err := exec.Command(node, "--check", path).CombinedOutput(); err != nil {
			t.Errorf("node --check: %v\n%s", err, out)
		}
	}
	for _, kind := range []string{"android", "java", "objectivec", "ruby", "swift"} {
		if _, err := e.c.GetSdk(ctx, &apigw.GetSdkInput{RestApiId: &api, StageName: aws.String("prod"), SdkType: aws.String(kind)}); code(err) != "NotFoundException" {
			t.Errorf("%s SDK: %v", kind, err)
		}
	}
	if _, err := e.c.GetSdk(ctx, &apigw.GetSdkInput{RestApiId: &api, StageName: aws.String("prod"), SdkType: aws.String("cobol")}); code(err) != "BadRequestException" {
		t.Errorf("unknown SDK type: %v", err)
	}

	// Documentation parts and versions export with extensions=documentation.
	_, err = e.c.CreateDocumentationPart(ctx, &apigw.CreateDocumentationPartInput{RestApiId: &api,
		Location:   &types.DocumentationPartLocation{Type: types.DocumentationPartTypeMethod, Path: aws.String("/pets"), Method: aws.String("GET")},
		Properties: aws.String(`{"summary":"List pets","description":"Every pet in the store."}`)})
	e.must(err)
	_, err = e.c.CreateDocumentationVersion(ctx, &apigw.CreateDocumentationVersionInput{RestApiId: &api, DocumentationVersion: aws.String("v1"), StageName: aws.String("prod")})
	e.must(err)
	// A part added after the version isn't in the export.
	_, err = e.c.CreateDocumentationPart(ctx, &apigw.CreateDocumentationPartInput{RestApiId: &api,
		Location:   &types.DocumentationPartLocation{Type: types.DocumentationPartTypeApi},
		Properties: aws.String(`{"info":{"description":"later"}}`)})
	e.must(err)
	export := func(params map[string]string) map[string]any {
		out, err := e.c.GetExport(ctx, &apigw.GetExportInput{RestApiId: &api, StageName: aws.String("prod"), ExportType: aws.String("oas30"), Parameters: params})
		e.must(err)
		var spec map[string]any
		e.must(json.Unmarshal(out.Body, &spec))
		return spec
	}
	if _, ok := export(nil)["x-amazon-apigateway-documentation"]; ok {
		t.Error("the export has documentation without being asked")
	}
	docs, _ := export(map[string]string{"extensions": "documentation"})["x-amazon-apigateway-documentation"].(map[string]any)
	parts, _ := docs["documentationParts"].([]any)
	if docs["version"] != "v1" || len(parts) != 1 {
		t.Fatalf("documentation = %v", docs)
	}
	part := parts[0].(map[string]any)
	if props := part["properties"].(map[string]any); props["summary"] != "List pets" || part["location"].(map[string]any)["path"] != "/pets" {
		t.Errorf("part = %v", part)
	}
}
