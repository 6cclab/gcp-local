package apigateway_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	apigw "github.com/aws/aws-sdk-go-v2/service/apigateway"
	"github.com/aws/aws-sdk-go-v2/service/apigateway/types"
)

func TestLambdaProxy(t *testing.T) {
	e := start(t)
	api, root := e.newAPI("proxy")
	items := e.resource(api, root, "items")
	item := e.resource(api, items, "{id}")
	arn := e.lambda.on("items", func(payload []byte) (string, string) {
		return `{"statusCode":201,"headers":{"X-From":"lambda"},"multiValueHeaders":{"X-Multi":["1","2"]},"body":"hello"}`, ""
	})
	e.proxy(api, item, "GET", arn)
	e.deploy(api, "prod", map[string]string{"greeting": "hi"})

	for name, r := range map[string]response{
		"path form": e.get(api, "prod", "/items/42?color=red&color=blue", "X-Test", "1"),
		"host form": e.callHost("GET", api, "prod", "/items/42?color=red&color=blue", "", map[string]string{"X-Test": "1"}),
		"LocalStack form": e.send("GET", e.st.URL+"/restapis/"+api+"/prod/_user_request_/items/42?color=red&color=blue", "", "",
			map[string]string{"X-Test": "1"}),
	} {
		t.Run(name, func(t *testing.T) {
			expect(t, r, 201, "hello")
			if r.header.Get("X-From") != "lambda" || strings.Join(r.header.Values("X-Multi"), ",") != "1,2" {
				t.Errorf("headers = %v", r.header)
			}
			ev := e.lambda.lastPayload(arn)
			if ev["resource"] != "/items/{id}" || ev["path"] != "/items/42" || ev["httpMethod"] != "GET" || ev["body"] != nil || ev["isBase64Encoded"] != false {
				t.Errorf("event = %v", ev)
			}
			if p := ev["pathParameters"].(map[string]any); p["id"] != "42" {
				t.Errorf("pathParameters = %v", p)
			}
			if q := ev["queryStringParameters"].(map[string]any); q["color"] != "blue" {
				t.Errorf("queryStringParameters = %v", q)
			}
			if q := ev["multiValueQueryStringParameters"].(map[string]any)["color"].([]any); len(q) != 2 || q[0] != "red" {
				t.Errorf("multiValueQueryStringParameters = %v", q)
			}
			if s := ev["stageVariables"].(map[string]any); s["greeting"] != "hi" {
				t.Errorf("stageVariables = %v", s)
			}
			if h := ev["headers"].(map[string]any); h["X-Test"] != "1" {
				t.Errorf("headers = %v", h)
			}
			rc := ev["requestContext"].(map[string]any)
			if rc["stage"] != "prod" || rc["apiId"] != api || rc["accountId"] != account || rc["resourcePath"] != "/items/{id}" || rc["httpMethod"] != "GET" ||
				rc["requestId"] == "" || rc["requestTimeEpoch"] != float64(e.clock.Now().UnixMilli()) || rc["path"] != "/prod/items/42" {
				t.Errorf("requestContext = %v", rc)
			}
			if ip := rc["identity"].(map[string]any)["sourceIp"]; ip != "127.0.0.1" {
				t.Errorf("sourceIp = %v", ip)
			}
		})
	}

	t.Run("misses", func(t *testing.T) {
		expect(t, e.get(api, "prod", "/nothing"), 403, `{"message":"Missing Authentication Token"}`)
		expect(t, e.get(api, "prod", "/items"), 403, "Missing Authentication Token") // a resource with no method
		expect(t, e.call("POST", api, "prod", "/items/1", "", nil), 403, "Missing Authentication Token")
		expect(t, e.get(api, "nostage", "/items/1"), 403, "Missing Authentication Token")
		expect(t, e.get("zzzzzzzzzz", "prod", "/items/1"), 403, "Forbidden")
	})
}

func TestLambdaProxyMalformedAndBinary(t *testing.T) {
	e := start(t)
	api, root := e.newAPI("bad")
	res := map[string]string{}
	for name, out := range map[string]string{
		"notjson": `plain text`, "nostatus": `{"body":"x"}`, "badbody": `{"statusCode":200,"body":{"a":1}}`,
		"badbase64": `{"statusCode":200,"isBase64Encoded":true,"body":"!!"}`,
		"image":     `{"statusCode":200,"isBase64Encoded":true,"headers":{"Content-Type":"image/png"},"body":"iVBORw=="}`,
		"text":      `{"statusCode":"202","body":"ok"}`,
	} {
		out := out
		arn := e.lambda.on(name, func([]byte) (string, string) { return out, "" })
		res[name] = e.resource(api, root, name)
		e.proxy(api, res[name], "ANY", arn)
	}
	arn := e.lambda.on("boom", func([]byte) (string, string) { return `{"errorMessage":"x"}`, "Unhandled" })
	e.proxy(api, e.resource(api, root, "boom"), "GET", arn)
	_, err := e.c.UpdateRestApi(e.ctx(), &apigw.UpdateRestApiInput{RestApiId: &api, PatchOperations: []types.PatchOperation{{Op: types.OpAdd, Path: aws.String("/binaryMediaTypes/image~1png")}}})
	e.must(err)
	e.deploy(api, "s", nil)
	for _, name := range []string{"notjson", "nostatus", "badbody", "boom"} {
		expect(t, e.get(api, "s", "/"+name), 502, `{"message": "Internal server error"}`)
	}
	expect(t, e.get(api, "s", "/text"), 202, "ok")
	img := e.get(api, "s", "/image", "Accept", "image/png")
	if img.status != 200 || img.body != "\x89PNG" {
		t.Errorf("a base64 body for a binary type = %d %q", img.status, img.body)
	}
	// Request bodies of a binary type reach the function as base64.
	arn = e.lambda.on("echo", func([]byte) (string, string) { return `{"statusCode":200}`, "" })
	e.proxy(api, e.resource(api, root, "echo"), "POST", arn)
	e.deploy(api, "s", nil)
	e.call("POST", api, "s", "/echo", "\x89PNG", map[string]string{"Content-Type": "image/png"})
	ev := e.lambda.lastPayload(arn)
	if ev["isBase64Encoded"] != true || ev["body"] != "iVBORw==" {
		t.Errorf("binary request = %v %v", ev["isBase64Encoded"], ev["body"])
	}
}

func TestRouteSpecificity(t *testing.T) {
	e := start(t)
	api, root := e.newAPI("routes")
	files := e.resource(api, root, "files")
	proxy := e.resource(api, files, "{proxy+}")
	logs := e.resource(api, files, "logs")
	reply := func(name string) string {
		return e.lambda.on(name, func([]byte) (string, string) { return `{"statusCode":200,"body":"` + name + `"}`, "" })
	}
	e.proxy(api, proxy, "ANY", reply("proxy"))
	e.proxy(api, logs, "GET", reply("logs"))
	e.proxy(api, logs, "ANY", reply("logsAny"))
	e.deploy(api, "s", nil)
	expect(t, e.get(api, "s", "/files/a/b/c"), 200, "proxy")
	expect(t, e.get(api, "s", "/files/logs"), 200, "logs")                        // exact path and exact method
	expect(t, e.call("DELETE", api, "s", "/files/logs", "", nil), 200, "logsAny") // ANY when the method has none
	if ev := e.lambda.lastPayload(e.lambdaARN("proxy")); ev != nil {
		if p := ev["pathParameters"].(map[string]any); p["proxy"] != "a/b/c" {
			t.Errorf("proxy path parameter = %v", p)
		}
	}
}

func (e *env) lambdaARN(name string) string {
	return "arn:aws:lambda:us-east-1:" + account + ":function:" + name
}

func TestCustomLambdaIntegrationWithTemplates(t *testing.T) {
	e := start(t)
	api, root := e.newAPI("custom")
	orders := e.resource(api, root, "orders")
	arn := e.lambda.on("orders", func(p []byte) (string, string) {
		if strings.Contains(string(p), `"order": "fail"`) {
			return `{"errorMessage":"Bad order: fail","errorType":"BadOrder"}`, "Handled"
		}
		return `{"id":123,"echo":` + string(p) + `}`, ""
	})
	e.route(api, orders, "POST", nil, &apigw.PutIntegrationInput{
		Type: types.IntegrationTypeAws, IntegrationHttpMethod: aws.String("POST"), Uri: aws.String(lambdaURI(arn)),
		PassthroughBehavior: aws.String("NEVER"),
		RequestTemplates: map[string]string{"application/json": `#set($root = $input.path('$'))
{"order": $input.json('$.item'), "who": "$input.params('X-User')", "stage": "$stageVariables.greeting", "tags": [#foreach($t in $root.tags)"$t"#if($foreach.hasNext),#end#end]}`},
	})
	e.integrationResponse(api, orders, "POST", "200", "", map[string]string{"method.response.header.X-Order": "'yes'", "method.response.header.X-Id": "integration.response.body.id"},
		map[string]string{"application/json": `{"created": $input.path('$.id'), "who": "$input.path('$.echo.who')"}`})
	e.integrationResponse(api, orders, "POST", "400", "Bad order.*", nil,
		map[string]string{"application/json": `{"error": "$util.escapeJavaScript($input.path('$.errorMessage'))"}`})
	e.deploy(api, "s", map[string]string{"greeting": "hi"})

	ok := e.call("POST", api, "s", "/orders", `{"item":"book","tags":["a","b"]}`, map[string]string{"Content-Type": "application/json", "X-User": "ann"})
	expect(t, ok, 200, `{"created": 123, "who": "ann"}`)
	if ok.header.Get("X-Order") != "yes" || ok.header.Get("X-Id") != "123" {
		t.Errorf("mapped headers = %v", ok.header)
	}
	sent := e.lambda.lastPayload(arn)
	if sent["order"] != "book" || sent["who"] != "ann" || sent["stage"] != "hi" || len(sent["tags"].([]any)) != 2 {
		t.Errorf("the function got %v", sent)
	}
	expect(t, e.call("POST", api, "s", "/orders", `{"item":"fail"}`, map[string]string{"Content-Type": "application/json"}), 400, `{"error": "Bad order: fail"}`)
	// passthroughBehavior NEVER refuses a Content-Type with no template.
	expect(t, e.call("POST", api, "s", "/orders", "x", map[string]string{"Content-Type": "text/plain"}), 415, "Unsupported Media Type")
}

func TestTemplateOutsideTheSubsetIsA500(t *testing.T) {
	e := start(t)
	api, root := e.newAPI("tmpl")
	res := e.resource(api, root, "x")
	e.mock(api, res, "GET", "#macro(m)#end{\"statusCode\": 200}", nil)
	e.integrationResponse(api, res, "GET", "200", "", nil, nil)
	e.deploy(api, "s", nil)
	r := e.get(api, "s", "/x")
	expect(t, r, 500, "#macro")
	if !strings.Contains(r.body, "can't run this mapping template") {
		t.Errorf("body = %s", r.body)
	}
}

func TestMock(t *testing.T) {
	e := start(t)
	api, root := e.newAPI("mock")
	ping := e.resource(api, root, "ping")
	e.mock(api, ping, "GET", `#if($input.params('fail') == 'yes'){"statusCode": 500}#else{"statusCode": 200}#end`, nil)
	e.integrationResponse(api, ping, "GET", "200", "", map[string]string{"method.response.header.X-Mock": "'1'"},
		map[string]string{"application/json": `{"pong": "$input.params('q')", "stage": "$context.stage", "method": "$context.httpMethod"}`})
	e.integrationResponse(api, ping, "GET", "500", "500", nil, map[string]string{"application/json": `{"failed": true}`})
	e.deploy(api, "s", nil)
	r := e.get(api, "s", "/ping?q=hello")
	expect(t, r, 200, `{"pong": "hello", "stage": "s", "method": "GET"}`)
	if r.header.Get("X-Mock") != "1" || r.header.Get("Content-Type") != "application/json" {
		t.Errorf("headers = %v", r.header)
	}
	expect(t, e.get(api, "s", "/ping?fail=yes"), 500, `{"failed": true}`)
}

func TestSnapshotServesTheDeployment(t *testing.T) {
	e := start(t)
	api, root := e.newAPI("snap")
	res := e.resource(api, root, "v")
	e.mock(api, res, "GET", "", nil)
	e.integrationResponse(api, res, "GET", "200", "", nil, map[string]string{"application/json": `{"v": 1}`})
	e.deploy(api, "s", nil)
	expect(t, e.get(api, "s", "/v"), 200, `{"v": 1}`)

	// Edits after the deployment don't reach callers until the next one.
	_, err := e.c.UpdateIntegrationResponse(e.ctx(), &apigw.UpdateIntegrationResponseInput{RestApiId: &api, ResourceId: &res, HttpMethod: aws.String("GET"), StatusCode: aws.String("200"),
		PatchOperations: []types.PatchOperation{{Op: types.OpReplace, Path: aws.String("/responseTemplates/application~1json"), Value: aws.String(`{"v": 2}`)}}})
	e.must(err)
	expect(t, e.get(api, "s", "/v"), 200, `{"v": 1}`)
	e.deploy(api, "s", nil)
	expect(t, e.get(api, "s", "/v"), 200, `{"v": 2}`)

	// The stage can point back at the first deployment.
	deps, err := e.c.GetDeployments(e.ctx(), &apigw.GetDeploymentsInput{RestApiId: &api})
	e.must(err)
	if len(deps.Items) != 2 {
		t.Fatalf("deployments = %d", len(deps.Items))
	}
	_, err = e.c.UpdateStage(e.ctx(), &apigw.UpdateStageInput{RestApiId: &api, StageName: aws.String("s"),
		PatchOperations: []types.PatchOperation{{Op: types.OpReplace, Path: aws.String("/deploymentId"), Value: deps.Items[0].Id}}})
	e.must(err)
	expect(t, e.get(api, "s", "/v"), 200, `{"v": 1}`)
}

func TestLambdaTokenAuthorizer(t *testing.T) {
	e := start(t)
	api, root := e.newAPI("authz")
	auth := e.lambda.on("auth", func(p []byte) (string, string) {
		var ev map[string]any
		_ = jsonUnmarshal(p, &ev)
		effect := "Allow"
		switch ev["authorizationToken"] {
		case "deny":
			effect = "Deny"
		case "nothing":
			return `{"principalId":"u","policyDocument":{"Version":"2012-10-17","Statement":[]}}`, ""
		case "boom":
			return `{"errorMessage":"Unauthorized"}`, "Handled"
		case "crash":
			return `{"errorMessage":"kaput"}`, "Unhandled"
		}
		return `{"principalId":"user-` + ev["authorizationToken"].(string) + `","policyDocument":{"Version":"2012-10-17","Statement":[{"Action":"execute-api:Invoke","Effect":"` + effect +
			`","Resource":"` + ev["methodArn"].(string) + `"}]},"context":{"role":"admin","level":3}}`, ""
	})
	authorizer, err := e.c.CreateAuthorizer(e.ctx(), &apigw.CreateAuthorizerInput{RestApiId: &api, Name: aws.String("token"), Type: types.AuthorizerTypeToken,
		AuthorizerUri: aws.String(lambdaURI(auth)), IdentitySource: aws.String("method.request.header.Authorization"), IdentityValidationExpression: aws.String("^[a-z]+$")})
	e.must(err)
	if aws.ToInt32(authorizer.AuthorizerResultTtlInSeconds) != 300 {
		t.Errorf("default TTL = %v", authorizer.AuthorizerResultTtlInSeconds)
	}
	secure := e.resource(api, root, "secure")
	echo := e.lambda.on("echo", func(p []byte) (string, string) { return `{"statusCode":200,"body":"ok"}`, "" })
	e.route(api, secure, "GET", &apigw.PutMethodInput{AuthorizationType: aws.String("CUSTOM"), AuthorizerId: authorizer.Id},
		&apigw.PutIntegrationInput{Type: types.IntegrationTypeAwsProxy, IntegrationHttpMethod: aws.String("POST"), Uri: aws.String(lambdaURI(echo))})
	e.deploy(api, "s", nil)

	expect(t, e.get(api, "s", "/secure", "Authorization", "allow"), 200, "ok")
	rc := e.lambda.lastPayload(echo)["requestContext"].(map[string]any)["authorizer"].(map[string]any)
	if rc["principalId"] != "user-allow" || rc["role"] != "admin" || rc["level"] != float64(3) {
		t.Errorf("authorizer context = %v", rc)
	}
	expect(t, e.get(api, "s", "/secure", "Authorization", "deny"), 403, "User is not authorized to access this resource with an explicit deny")
	r := e.get(api, "s", "/secure", "Authorization", "nothing")
	expect(t, r, 403, `"User is not authorized to access this resource"`)
	expect(t, e.get(api, "s", "/secure"), 401, `{"message":"Unauthorized"}`)
	expect(t, e.get(api, "s", "/secure", "Authorization", "NOT-VALID-1"), 401, "Unauthorized")
	expect(t, e.get(api, "s", "/secure", "Authorization", "boom"), 401, "Unauthorized")
	expect(t, e.get(api, "s", "/secure", "Authorization", "crash"), 500, "Internal server error")

	// A result is cached by token for the TTL, on the clock.
	before := e.lambda.count(auth)
	for range 3 {
		expect(t, e.get(api, "s", "/secure", "Authorization", "allow"), 200, "ok")
	}
	if got := e.lambda.count(auth); got != before {
		t.Errorf("the authorizer ran %d more times for a cached token", got-before)
	}
	e.clock.Advance(299 * time.Second)
	e.get(api, "s", "/secure", "Authorization", "allow")
	if got := e.lambda.count(auth); got != before {
		t.Errorf("the cache expired early: %d more runs", got-before)
	}
	e.clock.Advance(2 * time.Second)
	e.get(api, "s", "/secure", "Authorization", "allow")
	if got := e.lambda.count(auth); got != before+1 {
		t.Errorf("the cache didn't expire after the TTL: %d more runs", got-before)
	}
}

func TestLambdaRequestAuthorizer(t *testing.T) {
	e := start(t)
	api, root := e.newAPI("reqauth")
	auth := e.lambda.on("rauth", func(p []byte) (string, string) {
		var ev map[string]any
		_ = jsonUnmarshal(p, &ev)
		effect := "Deny"
		if ev["headers"].(map[string]any)["X-Key"] == "letmein" && ev["queryStringParameters"].(map[string]any)["tenant"] == "t1" {
			effect = "Allow"
		}
		return `{"principalId":"p","policyDocument":{"Version":"2012-10-17","Statement":[{"Action":"execute-api:Invoke","Effect":"` + effect + `","Resource":"arn:aws:execute-api:*:*:*/*/GET/*"}]},"usageIdentifierKey":""}`, ""
	})
	authorizer, err := e.c.CreateAuthorizer(e.ctx(), &apigw.CreateAuthorizerInput{RestApiId: &api, Name: aws.String("req"), Type: types.AuthorizerTypeRequest,
		AuthorizerUri: aws.String(lambdaURI(auth)), IdentitySource: aws.String("method.request.header.X-Key,method.request.querystring.tenant"), AuthorizerResultTtlInSeconds: aws.Int32(0)})
	e.must(err)
	res := e.resource(api, root, "r")
	e.mock(api, res, "GET", "", &apigw.PutMethodInput{AuthorizationType: aws.String("CUSTOM"), AuthorizerId: authorizer.Id})
	e.integrationResponse(api, res, "GET", "200", "", nil, map[string]string{"application/json": `{"who": "$context.authorizer.principalId"}`})
	e.deploy(api, "s", nil)
	expect(t, e.get(api, "s", "/r?tenant=t1", "X-Key", "letmein"), 200, `{"who": "p"}`)
	expect(t, e.get(api, "s", "/r?tenant=t1", "X-Key", "wrong"), 403, "explicit deny")
	expect(t, e.get(api, "s", "/r?tenant=t1"), 401, "Unauthorized") // a missing identity source
	ev := e.lambda.lastPayload(auth)
	if ev["type"] != "REQUEST" || !strings.HasSuffix(ev["methodArn"].(string), "/s/GET/r") || ev["httpMethod"] != "GET" {
		t.Errorf("REQUEST event = %v", ev)
	}
	// With a TTL of 0 every call reaches the function.
	before := e.lambda.count(auth)
	e.get(api, "s", "/r?tenant=t1", "X-Key", "letmein")
	e.get(api, "s", "/r?tenant=t1", "X-Key", "letmein")
	if got := e.lambda.count(auth) - before; got != 2 {
		t.Errorf("a TTL of 0 ran the authorizer %d times for 2 calls", got)
	}
}

func TestCognitoAuthorizer(t *testing.T) {
	e := start(t)
	api, root := e.newAPI("cognito")
	authorizer, err := e.c.CreateAuthorizer(e.ctx(), &apigw.CreateAuthorizerInput{RestApiId: &api, Name: aws.String("pool"), Type: types.AuthorizerTypeCognitoUserPools,
		ProviderARNs: []string{poolARN}})
	e.must(err)
	if aws.ToString(authorizer.IdentitySource) != "method.request.header.Authorization" {
		t.Errorf("default identity source = %v", authorizer.IdentitySource)
	}
	me := e.resource(api, root, "me")
	scoped := e.resource(api, root, "scoped")
	for _, res := range []string{me, scoped} {
		m := &apigw.PutMethodInput{AuthorizationType: aws.String("COGNITO_USER_POOLS"), AuthorizerId: authorizer.Id}
		if res == scoped {
			m.AuthorizationScopes = []string{"pets/read"}
		}
		e.mock(api, res, "GET", "", m)
		e.integrationResponse(api, res, "GET", "200", "", nil, map[string]string{"application/json": `{"email": "$context.authorizer.claims.email", "sub": "$context.authorizer.claims.sub"}`})
	}
	e.deploy(api, "s", nil)
	idToken := e.verifier.token(t, map[string]any{"token_use": "id", "aud": "client1", "sub": "u-1", "email": "ann@example.com"})
	accessToken := e.verifier.token(t, map[string]any{"token_use": "access", "client_id": "client1", "sub": "u-1", "scope": "openid pets/read"})
	otherScope := e.verifier.token(t, map[string]any{"token_use": "access", "client_id": "client1", "sub": "u-1", "scope": "pets/write"})
	expired := e.verifier.token(t, map[string]any{"token_use": "id", "aud": "c", "exp": e.clock.Now().Add(-time.Minute).Unix()})
	forged := idToken[:len(idToken)-4] + "AAAA"

	expect(t, e.get(api, "s", "/me", "Authorization", idToken), 200, `{"email": "ann@example.com", "sub": "u-1"}`)
	expect(t, e.get(api, "s", "/me", "Authorization", "Bearer "+idToken), 200, "ann@example.com")
	for name, token := range map[string]string{"none": "", "garbage": "abc", "access token where an ID token is needed": accessToken, "expired": expired, "forged": forged} {
		h := []string{}
		if token != "" {
			h = []string{"Authorization", token}
		}
		if r := e.get(api, "s", "/me", h...); r.status != 401 || !strings.Contains(r.body, "Unauthorized") {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	expect(t, e.get(api, "s", "/scoped", "Authorization", accessToken), 200, `"sub": "u-1"`)
	expect(t, e.get(api, "s", "/scoped", "Authorization", otherScope), 401, "Unauthorized")
	expect(t, e.get(api, "s", "/scoped", "Authorization", idToken), 401, "Unauthorized")

	e.noCog = true
	r := e.get(api, "s", "/me", "Authorization", idToken)
	expect(t, r, 500, "Internal server error")
}

func TestAPIKeysAndUsagePlans(t *testing.T) {
	e := start(t)
	api, root := e.newAPI("keys")
	res := e.resource(api, root, "limited")
	e.mock(api, res, "GET", "", &apigw.PutMethodInput{ApiKeyRequired: true})
	e.integrationResponse(api, res, "GET", "200", "", nil, map[string]string{"application/json": `{"ok": true}`})
	e.deploy(api, "prod", nil)
	e.deploy(api, "beta", nil)

	key, err := e.c.CreateApiKey(e.ctx(), &apigw.CreateApiKeyInput{Name: aws.String("k1"), Enabled: true})
	e.must(err)
	off, err := e.c.CreateApiKey(e.ctx(), &apigw.CreateApiKeyInput{Name: aws.String("off"), Enabled: false})
	e.must(err)
	plan, err := e.c.CreateUsagePlan(e.ctx(), &apigw.CreateUsagePlanInput{Name: aws.String("p"),
		ApiStages: []types.ApiStage{{ApiId: &api, Stage: aws.String("prod")}},
		Quota:     &types.QuotaSettings{Limit: 2, Period: types.QuotaPeriodTypeDay}})
	e.must(err)
	for _, k := range []*apigw.CreateApiKeyOutput{key, off} {
		_, err = e.c.CreateUsagePlanKey(e.ctx(), &apigw.CreateUsagePlanKeyInput{UsagePlanId: plan.Id, KeyId: k.Id, KeyType: aws.String("API_KEY")})
		e.must(err)
	}
	k := map[string]string{"x-api-key": aws.ToString(key.Value)}
	call := func(stage string, h map[string]string) response { return e.call("GET", api, stage, "/limited", "", h) }

	expect(t, call("prod", nil), 403, `{"message":"Forbidden"}`)
	expect(t, call("prod", map[string]string{"x-api-key": "nope"}), 403, "Forbidden")
	expect(t, call("prod", map[string]string{"x-api-key": aws.ToString(off.Value)}), 403, "Forbidden")
	expect(t, call("beta", k), 403, "Forbidden") // a key in no plan for this stage
	expect(t, call("prod", k), 200, `{"ok": true}`)
	expect(t, call("prod", k), 200, `{"ok": true}`)
	expect(t, call("prod", k), 429, `{"message":"Limit Exceeded"}`)
	e.clock.Advance(24 * time.Hour)
	expect(t, call("prod", k), 200, `{"ok": true}`)

	// The key's value isn't listed unless asked for.
	list, err := e.c.GetApiKeys(e.ctx(), &apigw.GetApiKeysInput{NameQuery: aws.String("k")})
	e.must(err)
	if len(list.Items) != 1 || list.Items[0].Value != nil {
		t.Errorf("GetApiKeys = %+v", list.Items)
	}
	got, err := e.c.GetApiKey(e.ctx(), &apigw.GetApiKeyInput{ApiKey: key.Id, IncludeValue: aws.Bool(true)})
	e.must(err)
	if aws.ToString(got.Value) != aws.ToString(key.Value) || len(aws.ToString(got.Value)) < 20 {
		t.Errorf("GetApiKey value = %q", aws.ToString(got.Value))
	}
}

func TestUsagePlanThrottle(t *testing.T) {
	e := start(t)
	api, root := e.newAPI("throttle")
	res := e.resource(api, root, "t")
	e.mock(api, res, "GET", "", &apigw.PutMethodInput{ApiKeyRequired: true})
	e.integrationResponse(api, res, "GET", "200", "", nil, nil)
	e.deploy(api, "s", nil)
	key, err := e.c.CreateApiKey(e.ctx(), &apigw.CreateApiKeyInput{Name: aws.String("k"), Enabled: true})
	e.must(err)
	plan, err := e.c.CreateUsagePlan(e.ctx(), &apigw.CreateUsagePlanInput{Name: aws.String("p"), ApiStages: []types.ApiStage{{ApiId: &api, Stage: aws.String("s")}},
		Throttle: &types.ThrottleSettings{RateLimit: 1, BurstLimit: 1}})
	e.must(err)
	_, err = e.c.CreateUsagePlanKey(e.ctx(), &apigw.CreateUsagePlanKeyInput{UsagePlanId: plan.Id, KeyId: key.Id, KeyType: aws.String("API_KEY")})
	e.must(err)
	h := map[string]string{"x-api-key": aws.ToString(key.Value)}
	expect(t, e.call("GET", api, "s", "/t", "", h), 200, "")
	expect(t, e.call("GET", api, "s", "/t", "", h), 429, `{"message":"Too Many Requests"}`)
	e.clock.Advance(time.Second)
	expect(t, e.call("GET", api, "s", "/t", "", h), 200, "")

	// A stage's method settings throttle too, without any key.
	open := e.resource(api, root, "open")
	e.mock(api, open, "GET", "", nil)
	e.integrationResponse(api, open, "GET", "200", "", nil, nil)
	e.deploy(api, "s", nil)
	_, err = e.c.UpdateStage(e.ctx(), &apigw.UpdateStageInput{RestApiId: &api, StageName: aws.String("s"), PatchOperations: []types.PatchOperation{
		{Op: types.OpReplace, Path: aws.String("/~1open/GET/throttling/rateLimit"), Value: aws.String("1")},
		{Op: types.OpReplace, Path: aws.String("/~1open/GET/throttling/burstLimit"), Value: aws.String("1")}}})
	e.must(err)
	expect(t, e.call("GET", api, "s", "/open", "", nil), 200, "")
	expect(t, e.call("GET", api, "s", "/open", "", nil), 429, "Too Many Requests")
}

func TestRequestValidation(t *testing.T) {
	e := start(t)
	api, root := e.newAPI("validate")
	_, err := e.c.CreateModel(e.ctx(), &apigw.CreateModelInput{RestApiId: &api, Name: aws.String("Pet"), ContentType: aws.String("application/json"),
		Schema: aws.String(`{"$schema":"http://json-schema.org/draft-04/schema#","type":"object","required":["name"],"properties":{"name":{"type":"string"},"age":{"type":"integer","minimum":0}}}`)})
	e.must(err)
	validator, err := e.c.CreateRequestValidator(e.ctx(), &apigw.CreateRequestValidatorInput{RestApiId: &api, Name: aws.String("all"), ValidateRequestBody: true, ValidateRequestParameters: true})
	e.must(err)
	pets := e.resource(api, root, "pets")
	e.mock(api, pets, "POST", "", &apigw.PutMethodInput{RequestValidatorId: validator.Id, RequestModels: map[string]string{"application/json": "Pet"},
		RequestParameters: map[string]bool{"method.request.querystring.limit": true, "method.request.header.X-Opt": false}})
	e.integrationResponse(api, pets, "POST", "200", "", nil, map[string]string{"application/json": `{"stored": true}`})
	e.deploy(api, "s", nil)
	post := func(path, body string) response {
		return e.call("POST", api, "s", path, body, map[string]string{"Content-Type": "application/json"})
	}
	expect(t, post("/pets?limit=1", `{"name":"rex","age":2}`), 200, `{"stored": true}`)
	expect(t, post("/pets?limit=1", `{"age":2}`), 400, `{"message":"Invalid request body"}`)
	expect(t, post("/pets?limit=1", `{"name":"rex","age":-1}`), 400, "Invalid request body")
	expect(t, post("/pets?limit=1", `not json`), 400, "Invalid request body")
	expect(t, post("/pets", `{"name":"rex"}`), 400, `{"message":"Missing required request parameters: [limit]"}`)
}

func TestCustomGatewayResponses(t *testing.T) {
	e := start(t)
	api, root := e.newAPI("gw")
	res := e.resource(api, root, "x")
	e.mock(api, res, "GET", "", &apigw.PutMethodInput{ApiKeyRequired: true})
	e.integrationResponse(api, res, "GET", "200", "", nil, nil)
	_, err := e.c.PutGatewayResponse(e.ctx(), &apigw.PutGatewayResponseInput{RestApiId: &api, ResponseType: types.GatewayResponseTypeMissingAuthenticationToken,
		StatusCode: aws.String("404"), ResponseParameters: map[string]string{"gatewayresponse.header.X-Custom": "'yes'", "gatewayresponse.header.X-Path": "method.request.header.X-Probe"},
		ResponseTemplates: map[string]string{"application/json": `{"error": "no such route", "detail": $context.error.messageString, "type": "$context.error.responseType"}`}})
	e.must(err)
	_, err = e.c.PutGatewayResponse(e.ctx(), &apigw.PutGatewayResponseInput{RestApiId: &api, ResponseType: "DEFAULT_4XX",
		ResponseParameters: map[string]string{"gatewayresponse.header.Access-Control-Allow-Origin": "'*'"}})
	e.must(err)
	e.deploy(api, "s", nil)
	r := e.get(api, "s", "/nowhere", "X-Probe", "p1")
	expect(t, r, 404, `{"error": "no such route", "detail": "Missing Authentication Token", "type": "MISSING_AUTHENTICATION_TOKEN"}`)
	if r.header.Get("X-Custom") != "yes" || r.header.Get("X-Path") != "p1" {
		t.Errorf("headers = %v", r.header)
	}
	// DEFAULT_4XX covers the other 4xx types.
	r = e.get(api, "s", "/x")
	expect(t, r, 403, "Forbidden")
	if r.header.Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("DEFAULT_4XX headers = %v", r.header)
	}
	list, err := e.c.GetGatewayResponses(e.ctx(), &apigw.GetGatewayResponsesInput{RestApiId: &api, Limit: aws.Int32(100)})
	e.must(err)
	if len(list.Items) != 21 {
		t.Errorf("GetGatewayResponses lists %d types, want 21", len(list.Items))
	}
}

func TestAccessAndExecutionLogs(t *testing.T) {
	e := start(t)
	api, root := e.newAPI("logs")
	res := e.resource(api, root, "ping")
	e.mock(api, res, "GET", "", nil)
	e.integrationResponse(api, res, "GET", "200", "", nil, nil)
	e.deploy(api, "s", nil)
	_, err := e.c.UpdateStage(e.ctx(), &apigw.UpdateStageInput{RestApiId: &api, StageName: aws.String("s"), PatchOperations: []types.PatchOperation{
		{Op: types.OpReplace, Path: aws.String("/accessLogSettings/destinationArn"), Value: aws.String("arn:aws:logs:us-east-1:" + account + ":log-group:apigw-access")},
		{Op: types.OpReplace, Path: aws.String("/accessLogSettings/format"), Value: aws.String(`$context.httpMethod $context.resourcePath $context.status $context.identity.sourceIp`)},
		{Op: types.OpReplace, Path: aws.String("/*~1*/logging/loglevel"), Value: aws.String("INFO")},
	}})
	e.must(err)
	e.get(api, "s", "/ping")
	e.get(api, "s", "/missing")
	if got := e.logs.get("apigw-access"); len(got) != 2 || got[0] != "GET /ping 200 127.0.0.1" || got[1] != "GET - 403 127.0.0.1" {
		t.Errorf("access log = %q", got)
	}
	exec := e.logs.get("API-Gateway-Execution-Logs_" + api + "/s")
	if len(exec) == 0 || !strings.Contains(strings.Join(exec, "\n"), "Method completed with status: 200") {
		t.Errorf("execution log = %q", exec)
	}
}

func TestHTTPIntegrations(t *testing.T) {
	e := start(t)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := make([]byte, 100)
		n, _ := r.Body.Read(body)
		switch r.URL.Path {
		case "/json":
			w.Header().Set("X-Back", "b1")
			w.Write([]byte(`{"a":1}`))
		case "/missing":
			http.Error(w, `{"gone":true}`, 404)
		default:
			w.Header().Set("X-Back", "b1")
			w.WriteHeader(202)
			w.Write([]byte(r.Method + " " + r.URL.EscapedPath() + "?" + r.URL.RawQuery + " test=" + r.Header.Get("X-Test") + " body=" + string(body[:n])))
		}
	}))
	t.Cleanup(backend.Close)
	host := strings.TrimPrefix(backend.URL, "http://")

	api, root := e.newAPI("http")
	web := e.resource(api, root, "web")
	proxy := e.resource(api, web, "{proxy+}")
	e.route(api, proxy, "ANY", &apigw.PutMethodInput{RequestParameters: map[string]bool{"method.request.path.proxy": true}},
		&apigw.PutIntegrationInput{Type: types.IntegrationTypeHttpProxy, IntegrationHttpMethod: aws.String("ANY"), Uri: aws.String("http://${stageVariables.backend}/echo/{proxy}"),
			RequestParameters: map[string]string{"integration.request.path.proxy": "method.request.path.proxy"}})
	plain := e.resource(api, root, "plain")
	e.route(api, plain, "GET", nil, &apigw.PutIntegrationInput{Type: types.IntegrationTypeHttp, IntegrationHttpMethod: aws.String("GET"), Uri: aws.String(backend.URL + "/json"),
		RequestParameters: map[string]string{"integration.request.header.X-Test": "'fixed'"}})
	e.integrationResponse(api, plain, "GET", "200", "", map[string]string{"method.response.header.X-Back": "integration.response.header.X-Back"},
		map[string]string{"application/json": `{"wrapped": $input.json('$')}`})
	gone := e.resource(api, root, "gone")
	e.route(api, gone, "GET", nil, &apigw.PutIntegrationInput{Type: types.IntegrationTypeHttp, IntegrationHttpMethod: aws.String("GET"), Uri: aws.String(backend.URL + "/missing")})
	e.integrationResponse(api, gone, "GET", "200", "", nil, nil)
	e.integrationResponse(api, gone, "GET", "404", "404", nil, map[string]string{"application/json": `{"not": "found"}`})
	public := e.resource(api, root, "public")
	e.route(api, public, "GET", nil, &apigw.PutIntegrationInput{Type: types.IntegrationTypeHttpProxy, IntegrationHttpMethod: aws.String("GET"), Uri: aws.String("http://93.184.216.34/")})
	e.deploy(api, "s", map[string]string{"backend": host})

	r := e.call("POST", api, "s", "/web/a/b?x=1&y=2", "payload", map[string]string{"X-Test": "t1"})
	expect(t, r, 202, "POST /echo/a/b?x=1&y=2 test=t1 body=payload")
	if r.header.Get("X-Back") != "b1" {
		t.Errorf("upstream headers = %v", r.header)
	}
	r = e.get(api, "s", "/plain")
	expect(t, r, 200, `{"wrapped": {"a":1}}`)
	if r.header.Get("X-Back") != "b1" {
		t.Errorf("mapped upstream header = %v", r.header)
	}
	expect(t, e.get(api, "s", "/gone"), 404, `{"not": "found"}`)
	r = e.get(api, "s", "/public")
	expect(t, r, 502, "only lets API Gateway integrations call local and private addresses")
	if !strings.Contains(r.body, "93.184.216.34") {
		t.Errorf("the refusal doesn't name the address: %s", r.body)
	}
}

func TestAWSServiceIntegration(t *testing.T) {
	e := start(t)
	// SQS runs on the same edge: an AWS integration reaches it in-process.
	sqsc := newSQS(e)
	queue := sqsc.create("jobs")
	api, root := e.newAPI("svc")
	res := e.resource(api, root, "jobs")
	e.route(api, res, "POST", nil, &apigw.PutIntegrationInput{Type: types.IntegrationTypeAws, IntegrationHttpMethod: aws.String("POST"),
		Uri:               aws.String("arn:aws:apigateway:us-east-1:sqs:path/" + account + "/jobs"),
		RequestParameters: map[string]string{"integration.request.header.Content-Type": "'application/x-www-form-urlencoded'"},
		RequestTemplates:  map[string]string{"application/json": `Action=SendMessage&MessageBody=$util.urlEncode($input.body)`}})
	e.integrationResponse(api, res, "POST", "200", "", nil, map[string]string{"application/json": `{"queued": true}`})
	e.deploy(api, "s", nil)
	expect(t, e.call("POST", api, "s", "/jobs", `{"job":1}`, map[string]string{"Content-Type": "application/json"}), 200, `{"queued": true}`)
	if got := sqsc.receive(queue); got != `{"job":1}` {
		t.Errorf("the queue got %q", got)
	}
}
