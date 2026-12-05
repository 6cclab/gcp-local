package apigateway

import (
	"net/http"
	"reflect"
	"testing"
	"time"
)

func TestWSRouteKey(t *testing.T) {
	for _, tt := range []struct {
		expr, body string
		key        string
		ok         bool
	}{
		{"$request.body.action", `{"action":"send","text":"hi"}`, "send", true},
		{"${request.body.action}", `{"action":"send"}`, "send", true},
		{"$request.body.msg.type", `{"msg":{"type":"ping"}}`, "ping", true},
		{"$request.body.items[1]", `{"items":["a","b"]}`, "b", true},
		{"$request.body.n", `{"n":7}`, "7", true},
		{"$request.body.action", `{"other":1}`, "", false},
		{"$request.body.action", `not json`, "", false},
		{"$request.body.action", `{"action":""}`, "", false},
		{"$request.body.action", `{"action":{"nested":1}}`, "", false},
		{"$request.header.x", `{"x":1}`, "", false},
	} {
		key, ok := wsRouteKey(tt.expr, []byte(tt.body))
		if key != tt.key || ok != tt.ok {
			t.Errorf("%s on %s = %q, %v; want %q, %v", tt.expr, tt.body, key, ok, tt.key, tt.ok)
		}
	}
}

func TestSelectWSRoute(t *testing.T) {
	routes := doc{
		"1": doc{"routeKey": "$default"}, "2": doc{"routeKey": "send"}, "3": doc{"routeKey": "$connect"},
	}
	for _, tt := range []struct{ body, want string }{
		{`{"action":"send"}`, "send"},
		{`{"action":"unknown"}`, "$default"},
		{`{"action":"$connect"}`, "$default"}, // a message can't pick a lifecycle route
		{`plain text`, "$default"},
	} {
		r := selectWSRoute(routes, "$request.body.action", []byte(tt.body))
		if str(r, "routeKey") != tt.want {
			t.Errorf("%s routed to %q, want %q", tt.body, str(r, "routeKey"), tt.want)
		}
	}
	if r := selectWSRoute(doc{"1": doc{"routeKey": "send"}}, "$request.body.action", []byte(`{"action":"x"}`)); r != nil {
		t.Errorf("no $default route, but routed to %v", r)
	}
}

func TestWSRouteKeys(t *testing.T) {
	for key, want := range map[string]bool{"$connect": true, "$disconnect": true, "$default": true, "send": true, "chat.send": true,
		"": false, "has space": false, "$other": false} {
		if got := validWSRouteKey(key); got != want {
			t.Errorf("validWSRouteKey(%q) = %v", key, got)
		}
	}
	if !validWSRouteSelection("$request.body.action") || validWSRouteSelection("$request.method $request.path") {
		t.Error("route selection expressions are wrong")
	}
}

func TestPickMapping(t *testing.T) {
	keys := []string{"(none)", "v1", "v1/orders", "v2"}
	for _, tt := range []struct {
		path string
		key  string
		rest string
		ok   bool
	}{
		{"/v1/pets", "v1", "/pets", true},
		{"/v1/orders/7", "v1/orders", "/7", true},
		{"/v1", "v1", "/", true},
		{"/v10/pets", "(none)", "/v10/pets", true}, // v1 is a whole segment, not a prefix of v10
		{"/other", "(none)", "/other", true},
		{"/", "(none)", "/", true},
	} {
		i, rest, ok := pickMapping(keys, tt.path)
		if !ok || keys[i] != tt.key || rest != tt.rest {
			t.Errorf("%s: key %v rest %q ok %v, want %q %q", tt.path, keys, rest, ok, tt.key, tt.rest)
		}
	}
	if _, _, ok := pickMapping([]string{"v1"}, "/v2/x"); ok {
		t.Error("mapped a path no key covers")
	}
}

func TestCacheKey(t *testing.T) {
	prefix := stageCachePrefix("000000000000", "us-east-1", "abc", "prod")
	a := cacheKey(prefix, "res1", []string{"method.request.querystring.q=cats"})
	b := cacheKey(prefix, "res1", []string{"method.request.querystring.q=dogs"})
	c := cacheKey(prefix, "res2", []string{"method.request.querystring.q=cats"})
	if a == b || a == c {
		t.Fatal("keys with different parameters or namespaces are equal")
	}
	if cacheKey(prefix, "res1", nil) != cacheKey(prefix, "res1", []string{}) {
		t.Error("no parameters has two keys")
	}
	if cacheKey(prefix, "r", []string{"a", "bc"}) == cacheKey(prefix, "r", []string{"ab", "c"}) {
		t.Error("parameter boundaries are lost")
	}
}

func TestMethodCacheSetting(t *testing.T) {
	stage := doc{"methodSettings": doc{
		"pets/GET": doc{"cachingEnabled": true, "cacheTtlInSeconds": float64(30)},
		"*/*":      doc{"cachingEnabled": false},
	}}
	if s := methodCacheSetting(stage, "/pets", "GET"); s == nil || cacheTTL(s) != 30*time.Second {
		t.Errorf("setting for GET /pets = %v", s)
	}
	if s := methodCacheSetting(stage, "/pets", "POST"); s != nil {
		t.Errorf("setting for POST /pets = %v, caching is off for it", s)
	}
	all := doc{"methodSettings": doc{"*/*": doc{"cachingEnabled": true}}}
	if s := methodCacheSetting(all, "/anything", "GET"); s == nil || cacheTTL(s) != defaultCacheTTL {
		t.Errorf("wildcard setting = %v", s)
	}
	if cacheTTL(doc{"cacheTtlInSeconds": float64(0)}) != 0 {
		t.Error("a TTL of 0 should turn caching off")
	}
}

func TestResponseCacheExpiry(t *testing.T) {
	var c responseCache
	start := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	c.put("a/b/c/prod/x", &cachedResponse{status: 200, expires: start.Add(time.Minute)})
	c.put("a/b/c/dev/x", &cachedResponse{status: 200, expires: start.Add(time.Hour)})
	if _, ok := c.get("a/b/c/prod/x", start.Add(59*time.Second)); !ok {
		t.Error("expired early")
	}
	if _, ok := c.get("a/b/c/prod/x", start.Add(time.Minute)); ok {
		t.Error("still cached at its expiry")
	}
	c.flush("a/b/c/dev/")
	if _, ok := c.get("a/b/c/dev/x", start); ok {
		t.Error("flush left an entry of the stage")
	}
}

func TestAsksToInvalidate(t *testing.T) {
	for value, want := range map[string]bool{"max-age=0": true, "no-cache, max-age=0": true, "MAX-AGE=0": true, "max-age=60": false, "": false} {
		h := http.Header{}
		if value != "" {
			h.Set("Cache-Control", value)
		}
		if got := asksToInvalidate(h); got != want {
			t.Errorf("Cache-Control %q = %v", value, got)
		}
	}
}

func TestCanaryPick(t *testing.T) {
	for _, tt := range []struct {
		percent, roll float64
		want          bool
	}{
		{0, 0, false}, {50, 0.49, true}, {50, 0.5, false}, {100, 0.999, true}, {10, 0.1, false}, {10, 0.0999, true},
	} {
		if got := canaryPick(tt.percent, tt.roll); got != tt.want {
			t.Errorf("canaryPick(%v, %v) = %v", tt.percent, tt.roll, got)
		}
	}
}

func TestHTTPThrottle(t *testing.T) {
	stage := doc{
		"defaultRouteSettings": doc{"throttlingRateLimit": float64(10), "throttlingBurstLimit": float64(20)},
		"routeSettings":        doc{"GET /slow": doc{"throttlingBurstLimit": float64(1), "throttlingRateLimit": float64(1)}},
	}
	if rate, burst, ok := httpThrottle(stage, "GET /slow"); !ok || rate != 1 || burst != 1 {
		t.Errorf("route setting = %v %v %v", rate, burst, ok)
	}
	if rate, burst, ok := httpThrottle(stage, "GET /other"); !ok || rate != 10 || burst != 20 {
		t.Errorf("default setting = %v %v %v", rate, burst, ok)
	}
	partial := doc{"defaultRouteSettings": doc{"throttlingRateLimit": float64(5), "throttlingBurstLimit": float64(9)},
		"routeSettings": doc{"GET /a": doc{"throttlingBurstLimit": float64(2)}}}
	if rate, burst, _ := httpThrottle(partial, "GET /a"); rate != 5 || burst != 2 {
		t.Errorf("a route that sets only the burst: %v %v", rate, burst)
	}
	if _, _, ok := httpThrottle(doc{}, "GET /a"); ok {
		t.Error("a stage with no settings is limited")
	}
	// The bucket the limit feeds answers 429 once the burst is used, and refills with the clock.
	u := newUsageTracker()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	limit := doc{"rateLimit": float64(1), "burstLimit": float64(2)}
	for i := 0; i < 2; i++ {
		if u.admit(now, "http:a/prod/k", "", limit, nil) != usageOK {
			t.Fatalf("request %d throttled inside the burst", i)
		}
	}
	if u.admit(now, "http:a/prod/k", "", limit, nil) != usageThrottled {
		t.Error("third request wasn't throttled")
	}
	if u.admit(now.Add(time.Second), "http:a/prod/k", "", limit, nil) != usageOK {
		t.Error("the bucket didn't refill after a second")
	}
}

func TestResourcePolicyForPrivateAPIs(t *testing.T) {
	const arn = "arn:aws:execute-api:us-east-1:000000000000:abc1234567/prod/GET/pets"
	allowVPCE := `{"Statement":[{"Effect":"Allow","Principal":"*","Action":"execute-api:Invoke","Resource":"execute-api:/*",
		"Condition":{"StringEquals":{"aws:SourceVpce":"vpce-1"}}}]}`
	denyOthers := `{"Statement":[{"Effect":"Allow","Principal":"*","Action":"execute-api:Invoke","Resource":"execute-api:/*"},
		{"Effect":"Deny","Principal":"*","Action":"execute-api:Invoke","Resource":"execute-api:/*","Condition":{"StringNotEquals":{"aws:SourceVpce":"vpce-1"}}}]}`
	byVPC := `{"Statement":{"Effect":"Allow","Principal":"*","Action":"execute-api:*","Resource":"arn:aws:execute-api:*:*:*/*",
		"Condition":{"StringLike":{"aws:SourceVpc":"vpc-*"}}}}`
	ipOnly := `{"Statement":[{"Effect":"Allow","Principal":"*","Action":"execute-api:Invoke","Resource":"*","Condition":{"IpAddress":{"aws:SourceIp":"10.0.0.0/8"}}}]}`
	ctx := func(vpce, vpc string) map[string]string {
		return map[string]string{"aws:sourcevpce": vpce, "aws:sourcevpc": vpc}
	}
	for _, tt := range []struct {
		name, policy string
		ctx          map[string]string
		want         policyVerdict
	}{
		{"matching endpoint", allowVPCE, ctx("vpce-1", "vpc-1"), verdictAllow},
		{"other endpoint", allowVPCE, ctx("vpce-2", "vpc-1"), verdictImplicitDeny},
		{"no endpoint named", allowVPCE, ctx("", ""), verdictImplicitDeny},
		{"deny for other endpoints", denyOthers, ctx("vpce-2", "vpc-1"), verdictExplicitDeny},
		{"deny leaves the right endpoint", denyOthers, ctx("vpce-1", "vpc-1"), verdictAllow},
		{"vpc pattern", byVPC, ctx("vpce-1", "vpc-0abc"), verdictAllow},
		{"vpc pattern without a vpc", byVPC, ctx("vpce-1", ""), verdictImplicitDeny},
		{"a condition aws-local can't evaluate", ipOnly, ctx("vpce-1", "vpc-1"), verdictImplicitDeny},
		{"no policy", "", ctx("vpce-1", "vpc-1"), verdictImplicitDeny},
		{"not JSON", "{", ctx("vpce-1", "vpc-1"), verdictImplicitDeny},
	} {
		if got := evaluateResourcePolicy(tt.policy, arn, tt.ctx); got != tt.want {
			t.Errorf("%s: verdict %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestUsageReport(t *testing.T) {
	byDay := map[string]int64{"2026-12-01": 3, "2026-12-02": 2, "2026-12-04": 1}
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	got := usageReport(byDay, doc{"limit": float64(10), "period": "MONTH"}, start, start.AddDate(0, 0, 3))
	want := []any{[]any{int64(3), int64(7)}, []any{int64(2), int64(5)}, []any{int64(0), int64(5)}, []any{int64(1), int64(4)}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("report = %v, want %v", got, want)
	}
	if got := usageReport(byDay, nil, start, start); !reflect.DeepEqual(got, []any{[]any{int64(3), int64(0)}}) {
		t.Errorf("report without a quota = %v", got)
	}
}

func TestSDKOperationNames(t *testing.T) {
	for _, tt := range []struct{ path, method, want string }{
		{"/pets", "get", "petsGet"},
		{"/pets/{petId}", "get", "petsPetIdGet"},
		{"/", "post", "rootPost"},
		{"/a-b/c_d", "delete", "aBCDDelete"},
	} {
		if got := sdkOperationName(tt.path, tt.method); got != tt.want {
			t.Errorf("%s %s = %s, want %s", tt.method, tt.path, got, tt.want)
		}
	}
}

func TestQuotaSeededFromStoredCounts(t *testing.T) {
	var q quotaCounter
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	q.restore(now, "DAY", 2)
	if !q.take(now, "DAY", 3, 0) || q.take(now, "DAY", 3, 0) {
		t.Error("a counter restored with 2 of 3 should allow one more request")
	}
	if !q.take(now.AddDate(0, 0, 1), "DAY", 3, 0) {
		t.Error("the next day starts a new count")
	}
}
