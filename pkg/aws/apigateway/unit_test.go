package apigateway

import (
	"encoding/json"
	"reflect"
	"sort"
	"testing"
	"time"
)

func sp(s string) *string { return &s }

func TestMatchRoutes(t *testing.T) {
	tree := buildRoutes([]resourceRef{
		{"root", "/"}, {"pets", "/pets"}, {"pet", "/pets/{petId}"}, {"petOwners", "/pets/{petId}/owners"},
		{"petsNew", "/pets/new"}, {"files", "/files"}, {"proxy", "/files/{proxy+}"}, {"fileLogs", "/files/logs"},
		{"any", "/{any+}"},
	})
	for _, tc := range []struct {
		path   string
		want   string
		params map[string]string
	}{
		{"/", "root", map[string]string{}},
		{"/pets", "pets", map[string]string{}},
		{"/pets/new", "petsNew", map[string]string{}},
		{"/pets/42", "pet", map[string]string{"petId": "42"}},
		{"/pets/42/owners", "petOwners", map[string]string{"petId": "42"}},
		{"/pets/42/vets", "any", map[string]string{"any": "pets/42/vets"}},
		{"/files/logs", "fileLogs", map[string]string{}},
		{"/files/a/b/c", "proxy", map[string]string{"proxy": "a/b/c"}},
		{"/files", "files", map[string]string{}},
		{"/other/deep/path", "any", map[string]string{"any": "other/deep/path"}},
		{"/pets/", "pets", map[string]string{}},
	} {
		got, params, ok := tree.match(tc.path)
		if !ok || got.ID != tc.want || !reflect.DeepEqual(params, tc.params) {
			t.Errorf("match(%q) = %v %v %v; want %s %v", tc.path, got.ID, params, ok, tc.want, tc.params)
		}
	}
	noGreedy := buildRoutes([]resourceRef{{"root", "/"}, {"pets", "/pets"}})
	if _, _, ok := noGreedy.match("/cats"); ok {
		t.Error("an unknown path matched")
	}
	if _, _, ok := noGreedy.match("/pets/1"); ok {
		t.Error("a path below a leaf matched")
	}
}

func TestApplyPatch(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   doc
		ops  []patchOp
		spec patchSpec
		want string
	}{
		{"replace string", doc{"name": "a"}, []patchOp{{Op: "replace", Path: "/name", Value: sp("b")}}, patchSpec{}, `{"name":"b"}`},
		{"replace typed bool and int", doc{}, []patchOp{{Op: "replace", Path: "/on", Value: sp("true")}, {Op: "replace", Path: "/n", Value: sp("7")}, {Op: "replace", Path: "/r", Value: sp("1.5")}},
			patchSpec{Types: map[string]string{"on": "bool", "n": "int", "r": "float"}}, `{"n":7,"on":true,"r":1.5}`},
		{"add creates nested maps", doc{}, []patchOp{{Op: "add", Path: "/variables/stage", Value: sp("prod")}}, patchSpec{}, `{"variables":{"stage":"prod"}}`},
		{"escaped slash in a key", doc{}, []patchOp{{Op: "add", Path: "/requestTemplates/application~1json", Value: sp("x")}}, patchSpec{}, `{"requestTemplates":{"application/json":"x"}}`},
		{"escaped tilde", doc{}, []patchOp{{Op: "add", Path: "/m/a~0b", Value: sp("1")}}, patchSpec{}, `{"m":{"a~b":"1"}}`},
		{"remove a member", doc{"a": "1", "b": "2"}, []patchOp{{Op: "remove", Path: "/a"}}, patchSpec{}, `{"b":"2"}`},
		{"remove a missing nested member", doc{}, []patchOp{{Op: "remove", Path: "/a/b/c"}}, patchSpec{}, `{}`},
		{"map values typed by their map", doc{}, []patchOp{{Op: "add", Path: "/requestParameters/method.request.querystring.q", Value: sp("true")}},
			patchSpec{MapTypes: map[string]string{"requestParameters": "bool"}}, `{"requestParameters":{"method.request.querystring.q":true}}`},
		{"list item in the path", doc{}, []patchOp{{Op: "add", Path: "/binaryMediaTypes/image~1png"}, {Op: "add", Path: "/binaryMediaTypes/image~1jpeg"}, {Op: "remove", Path: "/binaryMediaTypes/image~1png"}},
			patchSpec{}, `{"binaryMediaTypes":["image/jpeg"]}`},
		{"list value", doc{"providerARNs": []any{"a"}}, []patchOp{{Op: "add", Path: "/providerARNs", Value: sp("b")}, {Op: "add", Path: "/providerARNs", Value: sp("b")}}, patchSpec{}, `{"providerARNs":["a","b"]}`},
		{"replace a list", doc{"types": []any{"EDGE"}}, []patchOp{{Op: "replace", Path: "/endpointConfiguration/types", Value: sp("REGIONAL")}}, patchSpec{},
			`{"endpointConfiguration":{"types":["REGIONAL"]},"types":["EDGE"]}`},
		{"remove from a list by value", doc{"binaryMediaTypes": []any{"a", "b"}}, []patchOp{{Op: "remove", Path: "/binaryMediaTypes", Value: sp("a")}}, patchSpec{}, `{"binaryMediaTypes":["b"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := applyPatch(tc.in, tc.ops, tc.spec); err != nil {
				t.Fatal(err)
			}
			got, _ := json.Marshal(tc.in)
			if string(got) != tc.want {
				t.Errorf("got %s want %s", got, tc.want)
			}
		})
	}
}

func TestApplyPatchRejects(t *testing.T) {
	spec := patchSpec{Fields: map[string]bool{"name": true}}
	for _, tc := range []struct {
		name string
		op   patchOp
	}{
		{"unknown member", patchOp{Op: "replace", Path: "/other", Value: sp("x")}},
		{"no leading slash", patchOp{Op: "replace", Path: "name", Value: sp("x")}},
		{"copy", patchOp{Op: "copy", Path: "/name", From: "/x"}},
		{"replace without a value", patchOp{Op: "replace", Path: "/name"}},
		{"root", patchOp{Op: "remove", Path: "/"}},
	} {
		if err := applyPatch(doc{}, []patchOp{tc.op}, spec); err == nil {
			t.Errorf("%s: accepted", tc.name)
		}
	}
}

func TestEvaluatePolicy(t *testing.T) {
	arn := "arn:aws:execute-api:us-east-1:000000000000:abc1234567/prod/GET/pets/1"
	policy := func(statements ...any) any {
		return map[string]any{"Version": "2012-10-17", "Statement": statements}
	}
	allow := func(res any) any {
		return map[string]any{"Effect": "Allow", "Action": "execute-api:Invoke", "Resource": res}
	}
	deny := func(res any) any {
		return map[string]any{"Effect": "Deny", "Action": "execute-api:Invoke", "Resource": res}
	}
	for _, tc := range []struct {
		name   string
		policy any
		want   policyVerdict
	}{
		{"exact", policy(allow(arn)), verdictAllow},
		{"wildcard method and path", policy(allow("arn:aws:execute-api:*:*:abc1234567/*/GET/*")), verdictAllow},
		{"all", policy(allow("*")), verdictAllow},
		{"question mark", policy(allow("arn:aws:execute-api:us-east-1:000000000000:abc1234567/pro?/GET/pets/1")), verdictAllow},
		{"other method", policy(allow("arn:aws:execute-api:*:*:abc1234567/*/POST/*")), verdictImplicitDeny},
		{"other api", policy(allow("arn:aws:execute-api:*:*:zzzzzzzzzz/*")), verdictImplicitDeny},
		{"resource list", policy(allow([]any{"arn:aws:execute-api:*:*:zzzzzzzzzz/*", arn})), verdictAllow},
		{"explicit deny wins", policy(allow("*"), deny("arn:aws:execute-api:*:*:abc1234567/*/GET/pets/*")), verdictExplicitDeny},
		{"deny elsewhere", policy(allow("*"), deny("arn:aws:execute-api:*:*:abc1234567/*/DELETE/*")), verdictAllow},
		{"action wildcard", policy(map[string]any{"Effect": "Allow", "Action": "execute-api:*", "Resource": "*"}), verdictAllow},
		{"action list", policy(map[string]any{"Effect": "Allow", "Action": []any{"s3:*", "execute-api:Invoke"}, "Resource": "*"}), verdictAllow},
		{"other action", policy(map[string]any{"Effect": "Allow", "Action": "s3:GetObject", "Resource": "*"}), verdictImplicitDeny},
		{"single statement object", map[string]any{"Statement": allow("*")}, verdictAllow},
		{"policy as JSON text", `{"Statement":[{"Effect":"Allow","Action":"execute-api:Invoke","Resource":"*"}]}`, verdictAllow},
		{"no statements", policy(), verdictImplicitDeny},
		{"garbage", 7, verdictImplicitDeny},
	} {
		if got := evaluatePolicy(tc.policy, arn); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestBucket(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	var b bucket
	// 2 a second, burst of 3: three at once, then none until it refills.
	for i := range 3 {
		if !b.allow(now, 2, 3) {
			t.Fatalf("request %d of the burst refused", i)
		}
	}
	if b.allow(now, 2, 3) {
		t.Fatal("a fourth request in the same instant was allowed")
	}
	if b.allow(now.Add(400*time.Millisecond), 2, 3) {
		t.Error("allowed before one token had come back")
	}
	if !b.allow(now.Add(500*time.Millisecond), 2, 3) {
		t.Error("refused after half a second at 2 a second")
	}
	if b.allow(now.Add(500*time.Millisecond), 2, 3) {
		t.Error("allowed a second request on one token")
	}
	// The bucket never holds more than the burst.
	later := now.Add(time.Hour)
	for i := range 3 {
		if !b.allow(later, 2, 3) {
			t.Fatalf("request %d after an hour refused", i)
		}
	}
	if b.allow(later, 2, 3) {
		t.Error("the bucket held more than its burst")
	}
	var unlimited bucket
	for range 100 {
		if !unlimited.allow(now, 0, 0) {
			t.Fatal("no limit refused a request")
		}
	}
}

func TestQuota(t *testing.T) {
	day1 := time.Date(2026, 12, 4, 23, 59, 0, 0, time.UTC) // a Friday
	var q quotaCounter
	if !q.take(day1, "DAY", 2, 0) || !q.take(day1, "DAY", 2, 0) {
		t.Fatal("the quota refused requests within the limit")
	}
	if q.take(day1, "DAY", 2, 0) {
		t.Fatal("the quota allowed a request over the limit")
	}
	if !q.take(day1.Add(2*time.Minute), "DAY", 2, 0) {
		t.Error("the quota didn't reset at midnight UTC")
	}
	// An offset is taken off the limit in the first period only.
	var o quotaCounter
	if !o.take(day1, "DAY", 3, 2) {
		t.Fatal("refused the one request the offset leaves")
	}
	if o.take(day1, "DAY", 3, 2) {
		t.Error("the offset didn't use up the limit")
	}
	if !o.take(day1.Add(time.Hour), "DAY", 3, 2) || !o.take(day1.Add(time.Hour), "DAY", 3, 2) || !o.take(day1.Add(time.Hour), "DAY", 3, 2) {
		t.Error("the offset applied again in the second period")
	}
	var none quotaCounter
	for range 50 {
		if !none.take(day1, "DAY", 0, 0) {
			t.Fatal("no quota refused a request")
		}
	}
	for _, tc := range []struct {
		period string
		now    time.Time
		want   time.Time
	}{
		{"DAY", day1, time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)},
		{"WEEK", day1, time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)},                                         // Monday
		{"WEEK", time.Date(2026, 12, 6, 5, 0, 0, 0, time.UTC), time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)}, // Sunday
		{"MONTH", day1, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
	} {
		if got := quotaWindow(tc.now, tc.period); !got.Equal(tc.want) {
			t.Errorf("quotaWindow(%v, %s) = %v, want %v", tc.now, tc.period, got, tc.want)
		}
	}
}

func TestUsageTrackerThrottleBeforeQuota(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	u := newUsageTracker()
	throttle := doc{"rateLimit": 1.0, "burstLimit": 1.0}
	quota := doc{"limit": 2.0, "period": "DAY"}
	if got := u.admit(now, "p", "k", throttle, quota); got != usageOK {
		t.Fatalf("first = %v", got)
	}
	// Throttled requests don't use quota.
	for range 5 {
		if got := u.admit(now, "p", "k", throttle, quota); got != usageThrottled {
			t.Fatalf("same instant = %v, want throttled", got)
		}
	}
	if got := u.admit(now.Add(time.Second), "p", "k", throttle, quota); got != usageOK {
		t.Fatalf("second request = %v", got)
	}
	if got := u.admit(now.Add(2*time.Second), "p", "k", throttle, quota); got != usageOverQuota {
		t.Fatalf("third request = %v, want over quota", got)
	}
	if got := u.admit(now, "p", "other", nil, quota); got != usageOK {
		t.Errorf("another key shares the counters: %v", got)
	}
	u.forget("p")
	if got := u.admit(now.Add(2*time.Second), "p", "k", throttle, quota); got != usageOK {
		t.Errorf("after forgetting the plan = %v", got)
	}
}

func TestValidateSchema(t *testing.T) {
	schema := func(s string) any {
		var v any
		if err := json.Unmarshal([]byte(s), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	pet := `{"type":"object","required":["name","age"],"properties":{"name":{"type":"string","minLength":2,"maxLength":5},"age":{"type":"integer","minimum":0,"maximum":30},
		"tags":{"type":"array","items":{"type":"string","enum":["a","b"]},"minItems":1,"uniqueItems":true},"kind":{"$ref":"#/definitions/Kind"}},
		"definitions":{"Kind":{"type":"string","pattern":"^[a-z]+$"}},"additionalProperties":false}`
	for _, tc := range []struct {
		name, schema, value string
		ok                  bool
	}{
		{"valid", pet, `{"name":"rex","age":3,"tags":["a"],"kind":"dog"}`, true},
		{"missing required", pet, `{"name":"rex"}`, false},
		{"wrong type", pet, `{"name":"rex","age":"3"}`, false},
		{"float is not an integer", pet, `{"name":"rex","age":3.5}`, false},
		{"too short", pet, `{"name":"r","age":3}`, false},
		{"too long", pet, `{"name":"rexrex","age":3}`, false},
		{"below minimum", pet, `{"name":"rex","age":-1}`, false},
		{"above maximum", pet, `{"name":"rex","age":31}`, false},
		{"extra property", pet, `{"name":"rex","age":3,"extra":1}`, false},
		{"enum", pet, `{"name":"rex","age":3,"tags":["c"]}`, false},
		{"min items", pet, `{"name":"rex","age":3,"tags":[]}`, false},
		{"unique items", pet, `{"name":"rex","age":3,"tags":["a","a"]}`, false},
		{"ref pattern", pet, `{"name":"rex","age":3,"kind":"Dog"}`, false},
		{"anyOf", `{"anyOf":[{"type":"string"},{"type":"number"}]}`, `true`, false},
		{"anyOf ok", `{"anyOf":[{"type":"string"},{"type":"number"}]}`, `1`, true},
		{"oneOf both", `{"oneOf":[{"type":"number"},{"minimum":0}]}`, `1`, false},
		{"allOf", `{"allOf":[{"type":"object","required":["a"]},{"type":"object","required":["b"]}]}`, `{"a":1}`, false},
		{"not", `{"not":{"type":"string"}}`, `"x"`, false},
		{"type list", `{"type":["string","null"]}`, `null`, true},
		{"multipleOf", `{"multipleOf":5}`, `12`, false},
		{"exclusive minimum", `{"minimum":1,"exclusiveMinimum":true}`, `1`, false},
		{"nested additionalProperties schema", `{"additionalProperties":{"type":"integer"}}`, `{"a":1,"b":"x"}`, false},
		{"patternProperties", `{"patternProperties":{"^x-":{"type":"string"}},"additionalProperties":false}`, `{"x-a":"1","y":2}`, false},
	} {
		s := schema(tc.schema)
		err := validateSchema(s, schema(tc.value), s, nil)
		if (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
	s := schema(`{"$ref":"https://apigateway.amazonaws.com/restapis/x/models/Pet"}`)
	resolve := func(ref string) (any, bool) { return schema(`{"type":"string"}`), true }
	if err := validateSchema(s, 1.0, s, resolve); err == nil {
		t.Error("a model reference wasn't followed")
	}
}

const sampleOpenAPI = `{
  "openapi": "3.0.1",
  "info": {"title": "pets", "version": "1"},
  "x-amazon-apigateway-binary-media-types": ["image/png"],
  "x-amazon-apigateway-request-validators": {"all": {"validateRequestBody": true, "validateRequestParameters": true}},
  "x-amazon-apigateway-gateway-responses": {"DEFAULT_4XX": {"responseTemplates": {"application/json": "{\"error\":$context.error.messageString}"}}},
  "paths": {
    "/pets": {
      "get": {
        "operationId": "listPets",
        "parameters": [{"name": "limit", "in": "query", "required": true, "schema": {"type": "integer"}}, {"name": "X-Trace", "in": "header"}],
        "responses": {"200": {"description": "ok", "headers": {"X-Next": {"schema": {"type": "string"}}}, "content": {"application/json": {"schema": {"$ref": "#/components/schemas/Pets"}}}}},
        "security": [{"api_key": []}],
        "x-amazon-apigateway-request-validator": "all",
        "x-amazon-apigateway-integration": {"type": "aws_proxy", "httpMethod": "POST", "uri": "arn:aws:apigateway:us-east-1:lambda:path/2015-03-31/functions/arn:aws:lambda:us-east-1:000000000000:function:pets/invocations", "passthroughBehavior": "when_no_match"}
      },
      "post": {
        "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Pet"}}}},
        "responses": {"201": {"description": "made"}},
        "security": [{"auth": ["pets/write"]}],
        "x-amazon-apigateway-integration": {"type": "mock", "requestTemplates": {"application/json": "{\"statusCode\": 201}"},
          "responses": {"default": {"statusCode": "201", "responseTemplates": {"application/json": "{}"}}, "4\\d\\d": {"statusCode": "400"}}}
      }
    },
    "/pets/{petId}": {
      "parameters": [{"name": "petId", "in": "path", "required": true, "schema": {"type": "string"}}],
      "x-amazon-apigateway-any-method": {
        "responses": {},
        "x-amazon-apigateway-integration": {"type": "http_proxy", "httpMethod": "ANY", "uri": "http://backend.internal/pets/{petId}", "requestParameters": {"integration.request.path.petId": "method.request.path.petId"}}
      }
    }
  },
  "components": {
    "schemas": {"Pet": {"type": "object", "required": ["name"], "properties": {"name": {"type": "string"}}}, "Pets": {"type": "array", "items": {"$ref": "#/components/schemas/Pet"}}},
    "securitySchemes": {
      "api_key": {"type": "apiKey", "name": "x-api-key", "in": "header"},
      "auth": {"type": "apiKey", "name": "Authorization", "in": "header", "x-amazon-apigateway-authtype": "cognito_user_pools",
        "x-amazon-apigateway-authorizer": {"type": "cognito_user_pools", "providerARNs": ["arn:aws:cognito-idp:us-east-1:000000000000:userpool/us-east-1_pool"]}}
    }
  }
}`

func importSample(t *testing.T) doc {
	t.Helper()
	spec, err := parseOpenAPI([]byte(sampleOpenAPI))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	newID := func() (string, error) { n++; return "id" + string(rune('a'+n/26)) + string(rune('a'+n%26)), nil }
	api := doc{"id": "api", "name": "pets", "rootResourceId": "root", "_resources": doc{"root": doc{"id": "root", "path": "/"}}}
	title, warnings, err := importOpenAPI(api, spec, false, newID)
	if err != nil {
		t.Fatal(err)
	}
	if title != "pets" || len(warnings) != 0 {
		t.Fatalf("title %q warnings %v", title, warnings)
	}
	return api
}

func TestImportOpenAPI(t *testing.T) {
	api := importSample(t)
	byPath := map[string]doc{}
	for _, r := range resources(api) {
		r := r.(map[string]any)
		byPath[str(r, "path")] = r
	}
	var paths []string
	for p := range byPath {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	if !reflect.DeepEqual(paths, []string{"/", "/pets", "/pets/{petId}"}) {
		t.Fatalf("resources = %v", paths)
	}
	if got := strList(api, "binaryMediaTypes"); !reflect.DeepEqual(got, []string{"image/png"}) {
		t.Errorf("binaryMediaTypes = %v", got)
	}

	get := obj(methodsOf(byPath["/pets"]), "GET")
	if str(get, "operationName") != "listPets" || get["apiKeyRequired"] != true || str(get, "authorizationType") != "NONE" {
		t.Errorf("GET /pets = %v", get)
	}
	if rp := obj(get, "requestParameters"); rp["method.request.querystring.limit"] != true || rp["method.request.header.X-Trace"] != false {
		t.Errorf("GET /pets requestParameters = %v", rp)
	}
	validator := obj(obj(api, "_validators"), str(get, "requestValidatorId"))
	if validator == nil || str(validator, "name") != "all" || validator["validateRequestBody"] != true {
		t.Errorf("validator = %v", validator)
	}
	if rm := obj(obj(obj(get, "methodResponses"), "200"), "responseModels"); rm["application/json"] != "Pets" {
		t.Errorf("200 responseModels = %v", rm)
	}
	if rp := obj(obj(obj(get, "methodResponses"), "200"), "responseParameters"); rp["method.response.header.X-Next"] != false {
		t.Errorf("200 responseParameters = %v", rp)
	}
	integ := obj(get, "methodIntegration")
	if str(integ, "type") != "AWS_PROXY" || str(integ, "httpMethod") != "POST" || str(integ, "passthroughBehavior") != "WHEN_NO_MATCH" ||
		str(integ, "cacheNamespace") != str(byPath["/pets"], "id") {
		t.Errorf("GET /pets integration = %v", integ)
	}

	post := obj(methodsOf(byPath["/pets"]), "POST")
	if str(post, "authorizationType") != "COGNITO_USER_POOLS" || !reflect.DeepEqual(strList(post, "authorizationScopes"), []string{"pets/write"}) {
		t.Errorf("POST /pets auth = %v %v", post["authorizationType"], post["authorizationScopes"])
	}
	auth := obj(obj(api, "_authorizers"), str(post, "authorizerId"))
	if str(auth, "name") != "auth" || str(auth, "type") != "COGNITO_USER_POOLS" || str(auth, "identitySource") != "method.request.header.Authorization" {
		t.Errorf("authorizer = %v", auth)
	}
	if str(obj(post, "requestModels"), "application/json") != "Pet" {
		t.Errorf("POST requestModels = %v", post["requestModels"])
	}
	resp := obj(obj(obj(post, "methodIntegration"), "integrationResponses"), "201")
	if str(resp, "selectionPattern") != "" || obj(obj(obj(post, "methodIntegration"), "integrationResponses"), "400") == nil ||
		str(obj(obj(obj(post, "methodIntegration"), "integrationResponses"), "400"), "selectionPattern") != `4\d\d` {
		t.Errorf("POST integration responses = %v", obj(post, "methodIntegration")["integrationResponses"])
	}

	anyM := obj(methodsOf(byPath["/pets/{petId}"]), "ANY")
	if anyM == nil || str(obj(anyM, "methodIntegration"), "type") != "HTTP_PROXY" {
		t.Fatalf("ANY /pets/{petId} = %v", anyM)
	}
	if rp := obj(anyM, "requestParameters"); rp["method.request.path.petId"] != true {
		t.Errorf("path parameter from the path item's parameters: %v", rp)
	}
	if obj(obj(api, "_models"), "Pet") == nil || obj(obj(api, "_models"), "Pets") == nil {
		t.Errorf("models = %v", api["_models"])
	}
	if g := obj(obj(api, "_gwresponses"), "DEFAULT_4XX"); g == nil {
		t.Error("gateway responses weren't imported")
	}

	// Merge keeps what overwrite would drop.
	other := doc{"openapi": "3.0.1", "info": map[string]any{"title": "x"}, "paths": map[string]any{"/more": map[string]any{"get": map[string]any{}}}}
	if _, _, err := importOpenAPI(api, other, true, func() (string, error) { return "more", nil }); err != nil {
		t.Fatal(err)
	}
	if len(resources(api)) != 4 {
		t.Errorf("after a merge: %d resources", len(resources(api)))
	}
	if _, _, err := importOpenAPI(api, other, false, func() (string, error) { return "again", nil }); err != nil {
		t.Fatal(err)
	}
	if len(resources(api)) != 2 {
		t.Errorf("after an overwrite: %d resources, want root and /more", len(resources(api)))
	}
}

func TestImportOpenAPIYAMLAndSwagger(t *testing.T) {
	yamlDoc := "swagger: '2.0'\ninfo:\n  title: old\npaths:\n  /a:\n    get:\n      x-amazon-apigateway-integration:\n        type: mock\n"
	spec, err := parseOpenAPI([]byte(yamlDoc))
	if err != nil {
		t.Fatal(err)
	}
	api := doc{"id": "api", "rootResourceId": "root", "_resources": doc{"root": doc{"id": "root", "path": "/"}}}
	n := 0
	if _, _, err := importOpenAPI(api, spec, false, func() (string, error) { n++; return string(rune('a' + n)), nil }); err != nil {
		t.Fatal(err)
	}
	if len(resources(api)) != 2 {
		t.Errorf("resources = %v", resources(api))
	}
	for _, bad := range []string{`{"info":{}}`, `not: [valid`, `{"swagger":"1.2"}`, `[]`} {
		if _, err := parseOpenAPI([]byte(bad)); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestExportOpenAPI(t *testing.T) {
	api := importSample(t)
	for _, kind := range []string{"oas30", "swagger"} {
		out := exportOpenAPI(api, "prod", kind, "abc.execute-api.us-east-1.amazonaws.com", 1.7e9)
		data, _ := json.Marshal(out)
		var round doc
		if err := json.Unmarshal(data, &round); err != nil {
			t.Fatal(err)
		}
		// What was exported imports again to the same resources and methods.
		again := doc{"id": "api", "rootResourceId": "root", "_resources": doc{"root": doc{"id": "root", "path": "/"}}}
		n := 0
		if _, _, err := importOpenAPI(again, round, false, func() (string, error) { n++; return "x" + string(rune('a'+n)), nil }); err != nil {
			t.Fatalf("%s: %v\n%s", kind, err, data)
		}
		var got, want []string
		list := func(a doc) (out []string) {
			for _, r := range resources(a) {
				r := r.(map[string]any)
				for m, raw := range methodsOf(r) {
					out = append(out, str(r, "path")+" "+m+" "+str(obj(raw.(map[string]any), "methodIntegration"), "type")+" "+str(raw.(map[string]any), "authorizationType"))
				}
			}
			sort.Strings(out)
			return
		}
		got, want = list(again), list(api)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: round trip\n got %v\nwant %v\n%s", kind, got, want, data)
		}
		if kind == "oas30" && round["openapi"] != "3.0.1" || kind == "swagger" && round["swagger"] != "2.0" {
			t.Errorf("%s: version fields wrong: %v", kind, round)
		}
	}
}

func TestCognitoClaimsOK(t *testing.T) {
	for _, tc := range []struct {
		name   string
		claims map[string]any
		scopes []string
		ok     bool
	}{
		{"id token, no scopes", map[string]any{"token_use": "id", "aud": "client"}, nil, true},
		{"id token without aud", map[string]any{"token_use": "id"}, nil, false},
		{"access token, no scopes", map[string]any{"token_use": "access", "client_id": "c"}, nil, false},
		{"access token with the scope", map[string]any{"token_use": "access", "client_id": "c", "scope": "openid pets/read"}, []string{"pets/read"}, true},
		{"access token with another scope", map[string]any{"token_use": "access", "client_id": "c", "scope": "openid"}, []string{"pets/read"}, false},
		{"access token, one of two scopes", map[string]any{"token_use": "access", "client_id": "c", "scope": "b"}, []string{"a", "b"}, true},
		{"id token where scopes are needed", map[string]any{"token_use": "id", "aud": "c"}, []string{"a"}, false},
		{"access token without client_id", map[string]any{"token_use": "access", "scope": "a"}, []string{"a"}, false},
	} {
		if got := cognitoClaimsOK(tc.claims, tc.scopes); got != tc.ok {
			t.Errorf("%s = %v, want %v", tc.name, got, tc.ok)
		}
	}
}

func TestNetworkRule(t *testing.T) {
	for _, tc := range []struct {
		ip string
		ok bool
	}{
		{"127.0.0.1", true}, {"::1", true}, {"10.1.2.3", true}, {"172.16.0.1", true}, {"192.168.1.1", true}, {"169.254.1.1", true},
		{"fd00::1", true}, {"0.0.0.0", true}, {"8.8.8.8", false}, {"93.184.216.34", false}, {"172.32.0.1", false}, {"2606:4700::1111", false},
	} {
		if got := allowedIP(netIP(tc.ip)); got != tc.ok {
			t.Errorf("allowedIP(%s) = %v, want %v", tc.ip, got, tc.ok)
		}
	}
}

func TestWildcardAndLogFormat(t *testing.T) {
	for _, tc := range []struct {
		pattern, s string
		want       bool
	}{
		{"a*c", "abbbc", true}, {"a*c", "abbbd", false}, {"*", "", true}, {"a?c", "abc", true}, {"a?c", "ac", false}, {"**a", "xa", true}, {"a*b*c", "a1b2c", true},
	} {
		if got := wildcard(tc.pattern, tc.s); got != tc.want {
			t.Errorf("wildcard(%q, %q) = %v", tc.pattern, tc.s, got)
		}
	}
	got := formatAccessLog(`{"id":"$context.requestId","status":${context.status},"who":"$context.identity.user","x":"$context.nothing"}`,
		func(name string) (string, bool) {
			return map[string]string{"requestId": "r1", "status": "200", "identity.user": ""}[name], name != "nothing"
		})
	if got != `{"id":"r1","status":200,"who":"-","x":"-"}` {
		t.Errorf("formatAccessLog = %s", got)
	}
}
