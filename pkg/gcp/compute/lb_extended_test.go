package compute

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"github.com/6cclab/stackyard/pkg/gcp/oidc"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
)

func TestArmorRuleEvaluation(t *testing.T) {
	deny := &computepb.SecurityPolicyRule{Priority: proto.Int32(100), Action: proto.String("deny(404)"),
		Match: &computepb.SecurityPolicyRuleMatcher{Expr: &computepb.Expr{Expression: proto.String(
			"inIpRange(origin.ip, '10.1.0.0/16') && request.path == '/private' && request.headers['x-tier'] == 'staff' && origin.region_code == ''")}}}
	waf := &computepb.SecurityPolicyRule{Priority: proto.Int32(1), Action: proto.String("deny(403)"),
		Match: &computepb.SecurityPolicyRuleMatcher{Expr: &computepb.Expr{Expression: proto.String("evaluatePreconfiguredWaf('sqli-v33-stable')")}}}
	policy := &computepb.SecurityPolicy{Rules: []*computepb.SecurityPolicyRule{deny, waf}}
	if err := prepareArmor("", "", policy); err != nil {
		t.Fatal(err)
	}
	headers := http.Header{"X-Tier": {"staff"}}
	if got := armorRule(policy, "10.1.2.3", "/private", headers); got != deny {
		t.Fatalf("selected %v", got)
	}
	if got := armorRule(policy, "10.2.1.1", "/private", headers); got.GetAction() != "allow" {
		t.Fatalf("selected %v", got)
	}
	deny.Preview = proto.Bool(true)
	if got := armorRule(policy, "10.1.2.3", "/private", headers); got.GetAction() != "allow" {
		t.Fatalf("preview selected %v", got)
	}
}

func TestNetworkAffinity(t *testing.T) {
	first := &net.TCPAddr{IP: net.ParseIP("10.2.3.4"), Port: 1000}
	next := &net.TCPAddr{IP: first.IP, Port: 1001}
	const destination = "10.0.0.2:80"
	for _, check := range []struct {
		mode                   string
		samePort, sameProtocol bool
	}{
		{"CLIENT_IP", true, true},
		{"CLIENT_IP_PROTO", true, false},
		{"CLIENT_IP_PORT_PROTO", false, false},
	} {
		key := networkAffinity(check.mode, "TCP", first, destination)
		if (hashAffinity(key) == hashAffinity(networkAffinity(check.mode, "TCP", next, destination))) != check.samePort ||
			(hashAffinity(key) == hashAffinity(networkAffinity(check.mode, "UDP", first, destination))) != check.sameProtocol {
			t.Fatalf("incorrect affinity hash for %s", check.mode)
		}
	}
}

func TestCDNCacheKeyAndTTL(t *testing.T) {
	p := cdnPolicy{key: &computepb.CacheKeyPolicy{IncludeHost: proto.Bool(false), QueryStringWhitelist: []string{"a"}}}
	a := httptest.NewRequest("GET", "http://a.test/styles.css?b=1&a=2", nil)
	b := httptest.NewRequest("GET", "http://b.test/styles.css?a=2&b=7", nil)
	if cdnCacheKey(a, "http", p, false) != cdnCacheKey(b, "http", p, false) ||
		cdnCacheKey(a, "http", p, true) == cdnCacheKey(b, "http", p, false) {
		t.Fatal("unexpected cache key")
	}
	now := time.Unix(100, 0)
	p.defaultTTL, p.maxTTL = proto.Int32(30), proto.Int32(20)
	headers := http.Header{"Content-Type": {"text/css"}}
	if got := cdnTTL(now, p, 200, headers, false); got != 20*time.Second {
		t.Fatalf("static TTL = %s", got)
	}
	p.mode = "USE_ORIGIN_HEADERS"
	if got := cdnTTL(now, p, 200, headers, false); got != 0 {
		t.Fatalf("origin TTL without cache control = %s", got)
	}
	headers.Set("Cache-Control", "max-age=100, s-maxage=5")
	if got := cdnTTL(now, p, 200, headers, false); got != 5*time.Second {
		t.Fatalf("shared TTL = %s", got)
	}
	headers.Set("Cache-Control", "private")
	p.mode = "FORCE_CACHE_ALL"
	if got := cdnTTL(now, p, 200, headers, false); got != 30*time.Second {
		t.Fatalf("forced TTL = %s", got)
	}
	p.negative = true
	if got := cdnTTL(now, p, 404, headers, false); got != 120*time.Second {
		t.Fatalf("negative TTL = %s", got)
	}
}

func TestBackendCapacitySpillover(t *testing.T) {
	a, b, c := lbEndpoint{group: "a", instance: "one"}, lbEndpoint{group: "a", instance: "two"}, lbEndpoint{group: "b", instance: "one"}
	backends := []*computepb.Backend{
		{Group: proto.String("a"), BalancingMode: proto.String("RATE"), MaxRate: proto.Int32(2), MaxRatePerInstance: proto.Float32(1)},
		{Group: proto.String("b"), BalancingMode: proto.String("CONNECTION"), MaxConnectionsPerEndpoint: proto.Int32(1)},
	}
	endpoints := []lbEndpoint{a, b, c}
	groups := map[string]string{a.key(): a.group, b.key(): b.group, c.key(): c.group}
	rates, active := map[string]int{a.key(): 1}, map[string]int{}
	if got := availableCapacity(endpoints, backends, rates, active, groups); !slices.Equal(got, []lbEndpoint{b, c}) {
		t.Fatalf("spillover pool = %v", got)
	}
	rates[b.key()], active[c.key()] = 1, 1
	if got := availableCapacity(endpoints, backends, rates, active, groups); len(got) != 0 {
		t.Fatalf("full pool = %v", got)
	}
	state := backendSelection{window: time.Unix(1, 0), rates: rates, active: active, groups: groups}
	state.startWindow(time.Unix(2, 0))
	if got := availableCapacity(endpoints, backends, rates, active, groups); !slices.Equal(got, []lbEndpoint{a, b}) {
		t.Fatalf("next window = %v", got)
	}
}

type lbClients struct {
	s        *Service
	clock    *vmTestClock
	identity *oidc.Signer
	opts     []option.ClientOption
	iap      string
}

func newLBClients(t *testing.T) lbClients {
	t.Helper()
	clock := new(vmTestClock)
	clock.nanos.Store(time.Unix(1_800_000_000, 0).UnixNano())
	dir := t.TempDir()
	signer := testValue[*oidc.Signer](t)(oidc.Open(dir, clock.now))
	s := testValue[*Service](t)(Open(dir, Options{Now: clock.now, Identity: signer}))
	t.Cleanup(func() { s.Close() })
	srv := httptest.NewServer(testValue[http.Handler](t)(s.Handler()))
	t.Cleanup(srv.Close)
	iap := httptest.NewServer(s.IAPHandler())
	t.Cleanup(iap.Close)
	return lbClients{s, clock, signer, []option.ClientOption{option.WithEndpoint(srv.URL), option.WithoutAuthentication()}, iap.URL}
}

func (e lbClients) internetNEG(t *testing.T, endpoint string) string {
	t.Helper()
	addr := testValue[*url.URL](t)(url.Parse(endpoint))
	port := testValue[int](t)(strconv.Atoi(addr.Port()))
	ctx := t.Context()
	negs := testValue[*computeapi.GlobalNetworkEndpointGroupsClient](t)(computeapi.NewGlobalNetworkEndpointGroupsRESTClient(ctx, e.opts...))
	defer negs.Close()
	wait(t)(negs.Insert(ctx, &computepb.InsertGlobalNetworkEndpointGroupRequest{Project: project, NetworkEndpointGroupResource: &computepb.NetworkEndpointGroup{
		Name: proto.String("internet"), NetworkEndpointType: proto.String("INTERNET_IP_PORT"),
	}}))
	wait(t)(negs.AttachNetworkEndpoints(ctx, &computepb.AttachNetworkEndpointsGlobalNetworkEndpointGroupRequest{Project: project, NetworkEndpointGroup: "internet",
		GlobalNetworkEndpointGroupsAttachEndpointsRequestResource: &computepb.GlobalNetworkEndpointGroupsAttachEndpointsRequest{
			NetworkEndpoints: []*computepb.NetworkEndpoint{{IpAddress: proto.String(addr.Hostname()), Port: proto.Int32(int32(port))}},
		}}))
	return "global/networkEndpointGroups/internet"
}

func TestInternetNEGArmorIAPAndCDN(t *testing.T) {
	e := newLBClients(t)
	ctx := t.Context()
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=30")
		w.Header().Set("X-Seen-Email", r.Header.Get("X-Goog-Authenticated-User-Email"))
		w.Header().Set("X-Seen-Id", r.Header.Get("X-Goog-Authenticated-User-Id"))
		w.Header().Set("X-Seen-Assertion", r.Header.Get("X-Goog-IAP-JWT-Assertion"))
		fmt.Fprint(w, hits.Add(1))
	}))
	defer origin.Close()
	group := e.internetNEG(t, origin.URL)
	policies := testValue[*computeapi.SecurityPoliciesClient](t)(computeapi.NewSecurityPoliciesRESTClient(ctx, e.opts...))
	defer policies.Close()
	wait(t)(policies.Insert(ctx, &computepb.InsertSecurityPolicyRequest{Project: project, SecurityPolicyResource: &computepb.SecurityPolicy{Name: proto.String("edge")}}))
	for _, rule := range []*computepb.SecurityPolicyRule{
		{Priority: proto.Int32(10), Action: proto.String("deny(403)"), Match: &computepb.SecurityPolicyRuleMatcher{Expr: &computepb.Expr{Expression: proto.String("request.path == '/denied'")}}},
		{Priority: proto.Int32(20), Action: proto.String("rate_based_ban"), Match: &computepb.SecurityPolicyRuleMatcher{Expr: &computepb.Expr{Expression: proto.String("request.path == '/limited'")}},
			RateLimitOptions: &computepb.SecurityPolicyRuleRateLimitOptions{
				ConformAction: proto.String("allow"), ExceedAction: proto.String("deny(429)"), BanDurationSec: proto.Int32(30), EnforceOnKey: proto.String("IP"),
				RateLimitThreshold: &computepb.SecurityPolicyRuleRateLimitOptionsThreshold{Count: proto.Int32(1), IntervalSec: proto.Int32(10)},
			}},
	} {
		wait(t)(policies.AddRule(ctx, &computepb.AddRuleSecurityPolicyRequest{Project: project, SecurityPolicy: "edge", SecurityPolicyRuleResource: rule}))
	}
	backends := testValue[*computeapi.BackendServicesClient](t)(computeapi.NewBackendServicesRESTClient(ctx, e.opts...))
	defer backends.Close()
	for _, resource := range []*computepb.BackendService{
		{Name: proto.String("cached"), EnableCDN: proto.Bool(true), CdnPolicy: &computepb.BackendServiceCdnPolicy{CacheMode: proto.String("USE_ORIGIN_HEADERS")}},
		{Name: proto.String("private"), Iap: &computepb.BackendServiceIAP{Enabled: proto.Bool(true), Oauth2ClientId: proto.String("test.apps.googleusercontent.com")}},
	} {
		resource.Backends = []*computepb.Backend{{Group: &group}}
		wait(t)(backends.Insert(ctx, &computepb.InsertBackendServiceRequest{Project: project, BackendServiceResource: resource}))
	}
	wait(t)(backends.SetSecurityPolicy(ctx, &computepb.SetSecurityPolicyBackendServiceRequest{Project: project, BackendService: "cached",
		SecurityPolicyReferenceResource: &computepb.SecurityPolicyReference{SecurityPolicy: proto.String("global/securityPolicies/edge")}}))
	cached, private := "global/backendServices/cached", "global/backendServices/private"
	lb := addLB(t, e.s, &computepb.UrlMap{Name: proto.String("features"), DefaultService: &cached,
		HostRules: []*computepb.HostRule{{Hosts: []string{"*"}, PathMatcher: proto.String("default")}},
		PathMatchers: []*computepb.PathMatcher{{Name: proto.String("default"), DefaultService: &cached,
			PathRules: []*computepb.PathRule{{Paths: []string{"/private"}, Service: &private}}}},
	})
	assertStatus := func(path string, want int, headers http.Header) *http.Response {
		t.Helper()
		r, b := get(t, lb+path, "", headers)
		if r.StatusCode != want {
			t.Fatalf("%s: got %d %q, want %d", path, r.StatusCode, b, want)
		}
		return r
	}
	assertStatus("/denied", 403, nil)
	assertStatus("/limited", 200, nil)
	assertStatus("/limited", 429, nil)
	e.clock.step(t, e.s, 11*time.Second)
	assertStatus("/limited", 429, nil)
	e.clock.step(t, e.s, 20*time.Second)
	assertStatus("/limited", 200, nil)

	assertStatus("/cache", 200, nil)
	before := hits.Load()
	e.clock.step(t, e.s, 3*time.Second)
	if res := assertStatus("/cache", 200, nil); res.Header.Get("Age") != "3" || !strings.Contains(res.Header.Get("Cache-Status"), "hit") || hits.Load() != before {
		t.Fatalf("cache hit headers = %v, origin calls = %d", res.Header, hits.Load())
	}
	maps := testValue[*computeapi.UrlMapsClient](t)(computeapi.NewUrlMapsRESTClient(ctx, e.opts...))
	defer maps.Close()
	wait(t)(maps.InvalidateCache(ctx, &computepb.InvalidateCacheUrlMapRequest{Project: project, UrlMap: "features", CacheInvalidationRuleResource: &computepb.CacheInvalidationRule{Path: proto.String("/cache")}}))
	if res := assertStatus("/cache", 200, nil); res.Header.Get("Age") != "" || hits.Load() != before+1 {
		t.Fatalf("cache invalidation headers = %v, origin calls = %d", res.Header, hits.Load())
	}

	assertStatus("/private", 401, nil)
	const email = "user@example.com"
	token := e.identity.IDToken(email, "test.apps.googleusercontent.com", e.clock.now())
	header := http.Header{"Authorization": {"Bearer " + token}, "X-Goog-Authenticated-User-Email": {"spoofed"}}
	assertStatus("/private", 403, header)
	body := strings.NewReader(`{"policy":{"bindings":[{"role":"roles/iap.httpsResourceAccessor","members":["user:user@example.com"]}]}}`)
	response := testValue[*http.Response](t)(http.Post(e.iap+"/v1/projects/"+project+"/iap_web/compute/services/private:setIamPolicy", "application/json", body))
	response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("setIamPolicy: %d", response.StatusCode)
	}
	res := assertStatus("/private", 200, header)
	if res.Header.Get("X-Seen-Email") != "accounts.google.com:"+email || !strings.HasPrefix(res.Header.Get("X-Seen-Id"), "accounts.google.com:") ||
		len(strings.Split(res.Header.Get("X-Seen-Assertion"), ".")) != 3 {
		t.Fatalf("IAP headers = %v", res.Header)
	}

	secret := []byte("0123456789abcdef")
	wait(t)(backends.AddSignedUrlKey(ctx, &computepb.AddSignedUrlKeyBackendServiceRequest{Project: project, BackendService: "cached", SignedUrlKeyResource: &computepb.SignedUrlKey{
		KeyName: proto.String("test"), KeyValue: proto.String(base64.URLEncoding.EncodeToString(secret)),
	}}))
	query := "/signed?Expires=" + strconv.FormatInt(e.clock.now().Add(time.Minute).Unix(), 10) + "&KeyName=test"
	mac := hmac.New(sha1.New, secret)
	_, _ = io.WriteString(mac, lb+query)
	assertStatus(query+"&Signature="+base64.URLEncoding.EncodeToString(mac.Sum(nil)), 200, nil)
	assertStatus(query+"&Signature=bad", 403, nil)
}

func TestTCPProxyThroughHybridNEG(t *testing.T) {
	e := newLBClients(t)
	ctx := t.Context()
	origin := testValue[net.Listener](t)(net.Listen("tcp", "127.0.0.1:0"))
	defer origin.Close()
	go func() {
		for {
			conn, err := origin.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				data := make([]byte, 4)
				if _, err := io.ReadFull(conn, data); err == nil {
					_, _ = conn.Write(data)
				}
			}()
		}
	}()
	addr := origin.Addr().(*net.TCPAddr)
	const zone = "europe-west1-b"
	negs := testValue[*computeapi.NetworkEndpointGroupsClient](t)(computeapi.NewNetworkEndpointGroupsRESTClient(ctx, e.opts...))
	defer negs.Close()
	wait(t)(negs.Insert(ctx, &computepb.InsertNetworkEndpointGroupRequest{Project: project, Zone: zone, NetworkEndpointGroupResource: &computepb.NetworkEndpointGroup{
		Name: proto.String("hybrid"), NetworkEndpointType: proto.String("NON_GCP_PRIVATE_IP_PORT"),
	}}))
	wait(t)(negs.AttachNetworkEndpoints(ctx, &computepb.AttachNetworkEndpointsNetworkEndpointGroupRequest{Project: project, Zone: zone, NetworkEndpointGroup: "hybrid",
		NetworkEndpointGroupsAttachEndpointsRequestResource: &computepb.NetworkEndpointGroupsAttachEndpointsRequest{NetworkEndpoints: []*computepb.NetworkEndpoint{
			{IpAddress: proto.String(addr.IP.String()), Port: proto.Int32(int32(addr.Port))},
		}}}))
	checks := testValue[*computeapi.HealthChecksClient](t)(computeapi.NewHealthChecksRESTClient(ctx, e.opts...))
	defer checks.Close()
	wait(t)(checks.Insert(ctx, &computepb.InsertHealthCheckRequest{Project: project, HealthCheckResource: &computepb.HealthCheck{
		Name: proto.String("tcp"), HealthyThreshold: proto.Int32(1), TcpHealthCheck: &computepb.TCPHealthCheck{PortSpecification: proto.String("USE_SERVING_PORT")},
	}}))
	backends := testValue[*computeapi.BackendServicesClient](t)(computeapi.NewBackendServicesRESTClient(ctx, e.opts...))
	defer backends.Close()
	wait(t)(backends.Insert(ctx, &computepb.InsertBackendServiceRequest{Project: project, BackendServiceResource: &computepb.BackendService{
		Name: proto.String("tcp"), Protocol: proto.String("TCP"), HealthChecks: []string{"global/healthChecks/tcp"},
		Backends: []*computepb.Backend{{Group: proto.String("zones/" + zone + "/networkEndpointGroups/hybrid")}},
	}}))
	proxies := testValue[*computeapi.TargetTcpProxiesClient](t)(computeapi.NewTargetTcpProxiesRESTClient(ctx, e.opts...))
	defer proxies.Close()
	wait(t)(proxies.Insert(ctx, &computepb.InsertTargetTcpProxyRequest{Project: project, TargetTcpProxyResource: &computepb.TargetTcpProxy{
		Name: proto.String("tcp"), Service: proto.String("global/backendServices/tcp"),
	}}))
	rules := testValue[*computeapi.GlobalForwardingRulesClient](t)(computeapi.NewGlobalForwardingRulesRESTClient(ctx, e.opts...))
	defer rules.Close()
	wait(t)(rules.Insert(ctx, &computepb.InsertGlobalForwardingRuleRequest{Project: project, ForwardingRuleResource: &computepb.ForwardingRule{
		Name: proto.String("tcp"), Target: proto.String("global/targetTcpProxies/tcp"), PortRange: proto.String("443"),
	}}))
	e.clock.step(t, e.s, time.Second)
	endpoint := (&env{t: t, svc: e.s}).lbURL("tcp")
	conn := testValue[net.Conn](t)(net.DialTimeout("tcp", strings.TrimPrefix(endpoint, "tcp://"), 5*time.Second))
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(conn, "ping")
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("TCP response = %q, %v", buf, err)
	}
}
