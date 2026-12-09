package apigateway

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/lambda"
)

func TestHTTPRoutePriority(t *testing.T) {
	keys := []string{"$default", "ANY /{proxy+}", "GET /pets/{proxy+}", "ANY /pets/{id}", "GET /pets/{id}", "ANY /pets/info", "GET /pets/info"}
	routes := doc{}
	for _, key := range keys {
		routes[key] = doc{"routeKey": key}
	}
	for _, tt := range []struct {
		method, path, route string
		params              map[string]string
	}{
		{"GET", "/", "$default", nil},
		{"GET", "/pets/info", "GET /pets/info", map[string]string{}},
		{"POST", "/pets/info", "ANY /pets/info", map[string]string{}},
		{"GET", "/pets/a%2Fb", "GET /pets/{id}", map[string]string{"id": "a/b"}},
		{"POST", "/pets/cat", "ANY /pets/{id}", map[string]string{"id": "cat"}},
		{"GET", "/pets/cat/collar", "GET /pets/{proxy+}", map[string]string{"proxy": "cat/collar"}},
		{"POST", "/pets/cat/collar", "ANY /{proxy+}", map[string]string{"proxy": "pets/cat/collar"}},
	} {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			route, params := selectHTTPRoute(routes, tt.method, tt.path)
			if str(route, "routeKey") != tt.route || !reflect.DeepEqual(params, tt.params) {
				t.Fatalf("selected %v with %v, want %q with %v", route, params, tt.route, tt.params)
			}
		})
	}
	if validHTTPRouteKey("ANY /{proxy+}/nested") {
		t.Fatal("accepted a nonterminal greedy parameter")
	}
	stages := doc{"$default": doc{"stageName": "$default"}, "prod": doc{"stageName": "prod"}}
	for path, want := range map[string][2]string{"/prod": {"prod", "/"}, "/prod/pets": {"prod", "/pets"}, "/pets": {"$default", "/pets"}} {
		name, _, rawPath := selectHTTPStage(stages, path)
		if name != want[0] || rawPath != want[1] {
			t.Errorf("stage for %s = %s, %s", path, name, rawPath)
		}
	}
}

func TestHTTPParameterMapping(t *testing.T) {
	r := httptest.NewRequest("POST", "/pets/one?remove=gone&keep=yes&keep=again", nil)
	r.Header.Add("X-Value", "first")
	r.Header.Add("X-Value", "second")
	inv := &httpInvocation{r: r, body: []byte(`{"owner":{"names":["ana","eli"]}}`), params: map[string]string{"id": "one"}}
	mapped := inv.mapHTTPRequest(doc{
		"overwrite:path":             "/new/${request.path.id}",
		"append:header.x-value":      "$request.body.owner.names[1]",
		"overwrite:header.x-copy":    "$request.header.X-VALUE",
		"remove:querystring.remove":  "",
		"overwrite:querystring.copy": "$request.querystring.keep",
	})
	if mapped.URL.Path != "/new/one" || mapped.URL.Query().Has("remove") || mapped.URL.Query().Get("copy") != "yes,again" ||
		!reflect.DeepEqual(mapped.Header.Values("X-Value"), []string{"first", "second", "eli"}) || mapped.Header.Get("X-Copy") != "first,second" {
		t.Fatalf("mapped URL %s, headers %v", mapped.URL, mapped.Header)
	}
	if r.URL.Path != "/pets/one" || r.Header.Get("X-Copy") != "" {
		t.Fatalf("original URL %s, headers %v", r.URL, r.Header)
	}
	up := &upstream{status: 200, header: make(http.Header), body: []byte(`{"id":7}`)}
	inv.mapHTTPResponse(up, doc{"overwrite:statuscode": "201", "append:header.x-id": "$response.body.id"})
	if up.status != 201 || up.header.Get("X-Id") != "7" {
		t.Fatalf("mapped response: %d %v", up.status, up.header)
	}
}

func TestHTTPAPICORS(t *testing.T) {
	cors := doc{"allowOrigins": []string{"https://*"}, "allowMethods": []string{"GET", "POST"},
		"allowHeaders": []string{"X-Token"}, "allowCredentials": true, "exposeHeaders": []string{"X-Reply"}, "maxAge": 60}
	req := httptest.NewRequest("OPTIONS", "/pets", nil)
	req.Header.Set("Origin", "https://app.example.test")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "x-token")
	header := http.Header{}
	header.Set("Access-Control-Allow-Origin", "https://backend.example.test")
	applyHTTPCORS(header, req, cors, true)
	if header.Get("Access-Control-Allow-Origin") != "https://app.example.test" ||
		header.Get("Access-Control-Allow-Methods") != "GET,POST" || header.Get("Access-Control-Max-Age") != "60" ||
		header.Get("Access-Control-Allow-Credentials") != "true" || header.Get("Access-Control-Allow-Headers") != "X-Token" {
		t.Fatalf("preflight headers: %v", header)
	}
	req.Method = "GET"
	applyHTTPCORS(header, req, cors, false)
	if header.Get("Access-Control-Expose-Headers") != "X-Reply" || header.Get("Access-Control-Allow-Methods") != "" {
		t.Fatalf("actual response headers: %v", header)
	}
	req.Header.Set("Origin", "http://app.example.test")
	applyHTTPCORS(header, req, cors, false)
	if header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("unmatched origin headers: %v", header)
	}
}

func TestHTTPAPISimpleResponse(t *testing.T) {
	for _, value := range []string{`{"body":"ordinary JSON"}`, `[1,false]`, `"text"`, "42", "true", "null"} {
		status, header, body, err := lambda.MapHTTPResponse([]byte(value))
		if err != nil || status != 200 || header.Get("Content-Type") != "application/json" || string(body) != value {
			t.Errorf("response for %s: %d %v %s %v", value, status, header, body, err)
		}
	}
}

func TestHTTPIntegrationTimeoutUsesServiceClock(t *testing.T) {
	clock := awstest.NewClock()
	s := Open(t.TempDir(), Options{Now: clock.Now})
	defer s.Close()
	ctx, cleanup := s.httpTimeout(t.Context(), doc{"timeoutInMillis": 1500})
	defer cleanup()
	clock.Advance(1499 * time.Millisecond)
	s.Tick(t.Context())
	if ctx.Err() != nil {
		t.Fatal("integration canceled early")
	}
	clock.Advance(time.Millisecond)
	s.Tick(t.Context())
	if context.Cause(ctx) != context.DeadlineExceeded {
		t.Fatalf("cancellation cause = %v", context.Cause(ctx))
	}
}

func TestHTTPJWTLocalJWKS(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/issuer/.well-known/openid-configuration":
			json.NewEncoder(w).Encode(doc{"jwks_uri": "http://" + r.Host + "/keys", "issuer": "http://" + r.Host + "/issuer"})
		case "/keys":
			json.NewEncoder(w).Encode(doc{"keys": []doc{{"kid": "key", "kty": "RSA",
				"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	clock := awstest.NewClock()
	s := Open(t.TempDir(), Options{Now: clock.Now})
	defer s.Close()
	issuer := server.URL + "/issuer"
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": issuer, "aud": []string{"client", "another"}, "exp": clock.Now().Add(time.Minute).Unix(), "scope": "owner",
	})
	token.Header["kid"] = "key"
	signed, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	inv := &httpInvocation{s: s, r: httptest.NewRequest("GET", "/", nil)}
	claims, err := inv.verifyHTTPJWT(issuer, signed)
	if err != nil || !validHTTPAudience(claims, []string{"client"}) || validHTTPAudience(claims, []string{"nobody"}) {
		t.Fatalf("JWT claims %v, error %v", claims, err)
	}
	clock.Advance(time.Minute)
	if _, err := inv.verifyHTTPJWT(issuer, signed); err == nil {
		t.Fatal("expired JWT accepted")
	}
}
