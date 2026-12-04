package compute

import (
	"net/http"
	"net/url"
	"testing"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

const bs = linkPrefix + "projects/p/global/backendServices/"

func TestRoute(t *testing.T) {
	m := &computepb.UrlMap{
		DefaultService: proto.String(bs + "default"),
		HostRules: []*computepb.HostRule{
			{Hosts: []string{"api.example.com"}, PathMatcher: proto.String("api")},
			{Hosts: []string{"*.example.com"}, PathMatcher: proto.String("wild")},
			{Hosts: []string{"*.shop.example.com"}, PathMatcher: proto.String("shop")},
		},
		PathMatchers: []*computepb.PathMatcher{
			{
				Name:           proto.String("api"),
				DefaultService: proto.String(bs + "api"),
				PathRules: []*computepb.PathRule{
					{Paths: []string{"/v1/*"}, Service: proto.String(bs + "v1")},
					{Paths: []string{"/v1/users/*"}, Service: proto.String(bs + "users")},
					{Paths: []string{"/health"}, Service: proto.String(bs + "health")},
				},
			},
			{Name: proto.String("wild"), DefaultService: proto.String(bs + "wild")},
			{Name: proto.String("shop"), DefaultService: proto.String(bs + "shop")},
		},
	}
	for _, c := range []struct{ host, path, want string }{
		{"other.org", "/", "default"},
		{"api.example.com", "/", "api"},
		{"API.example.com:8080", "/", "api"},           // case and port don't matter
		{"api.example.com.localhost:9100", "/", "api"}, // .localhost reaches the real host's rules
		{"api.example.com", "/v1/things", "v1"},
		{"api.example.com", "/v1/users/7", "users"}, // longest path wins
		{"api.example.com", "/v1", "api"},           // /v1/* doesn't match /v1
		{"api.example.com", "/health", "health"},
		{"api.example.com", "/health/x", "api"}, // exact path only
		{"www.example.com", "/", "wild"},
		{"a.shop.example.com", "/", "shop"}, // the longer wildcard wins
		{"example.com", "/", "default"},     // *.example.com needs a subdomain
	} {
		d := route(m, c.host, c.path, http.Header{}, url.Values{}, nil)
		if d.Service != bs+c.want {
			t.Errorf("%s%s: got %s, want %s", c.host, c.path, d.Service, c.want)
		}
	}
}

func TestRouteRules(t *testing.T) {
	m := &computepb.UrlMap{
		DefaultService: proto.String(bs + "default"),
		HostRules:      []*computepb.HostRule{{Hosts: []string{"*"}, PathMatcher: proto.String("all")}},
		PathMatchers: []*computepb.PathMatcher{{
			Name:           proto.String("all"),
			DefaultService: proto.String(bs + "fallback"),
			RouteRules: []*computepb.HttpRouteRule{
				{Priority: proto.Int32(20), MatchRules: []*computepb.HttpRouteRuleMatch{{PrefixMatch: proto.String("/")}}, Service: proto.String(bs + "catchall")},
				{Priority: proto.Int32(1), MatchRules: []*computepb.HttpRouteRuleMatch{{
					PrefixMatch:   proto.String("/api/"),
					HeaderMatches: []*computepb.HttpHeaderMatch{{HeaderName: proto.String("x-canary"), ExactMatch: proto.String("1")}},
				}}, Service: proto.String(bs + "canary")},
				{Priority: proto.Int32(2), MatchRules: []*computepb.HttpRouteRuleMatch{{
					PrefixMatch:           proto.String("/api/"),
					QueryParameterMatches: []*computepb.HttpQueryParameterMatch{{Name: proto.String("beta"), PresentMatch: proto.Bool(true)}},
				}}, Service: proto.String(bs + "beta")},
				{Priority: proto.Int32(3), MatchRules: []*computepb.HttpRouteRuleMatch{{FullPathMatch: proto.String("/API/Exact"), IgnoreCase: proto.Bool(true)}}, Service: proto.String(bs + "exact")},
				{Priority: proto.Int32(4), MatchRules: []*computepb.HttpRouteRuleMatch{{RegexMatch: proto.String(`/img/[0-9]+\.png`)}}, Service: proto.String(bs + "img")},
				{Priority: proto.Int32(5), MatchRules: []*computepb.HttpRouteRuleMatch{{
					PrefixMatch:   proto.String("/inv/"),
					HeaderMatches: []*computepb.HttpHeaderMatch{{HeaderName: proto.String("x-debug"), PresentMatch: proto.Bool(true), InvertMatch: proto.Bool(true)}},
				}}, Service: proto.String(bs + "nodebug")},
				{Priority: proto.Int32(6), MatchRules: []*computepb.HttpRouteRuleMatch{{
					PrefixMatch:   proto.String("/range/"),
					HeaderMatches: []*computepb.HttpHeaderMatch{{HeaderName: proto.String("x-n"), RangeMatch: &computepb.Int64RangeMatch{RangeStart: proto.Int64(10), RangeEnd: proto.Int64(20)}}},
				}}, Service: proto.String(bs + "range")},
			},
		}},
	}
	for _, c := range []struct {
		path, query string
		header      http.Header
		want        string
	}{
		{"/api/x", "", http.Header{"X-Canary": {"1"}}, "canary"},
		{"/api/x", "beta", http.Header{"X-Canary": {"1"}}, "canary"}, // lower priority number wins
		{"/api/x", "beta", nil, "beta"},
		{"/api/x", "", nil, "catchall"},
		{"/api/exact", "", nil, "exact"},
		{"/img/42.png", "", nil, "img"},
		{"/img/42.png/x", "", nil, "catchall"}, // regexes match the whole path
		{"/inv/a", "", nil, "nodebug"},
		{"/inv/a", "", http.Header{"X-Debug": {"1"}}, "catchall"},
		{"/range/a", "", http.Header{"X-N": {"15"}}, "range"},
		{"/range/a", "", http.Header{"X-N": {"20"}}, "catchall"}, // the end is exclusive
	} {
		q, _ := url.ParseQuery(c.query)
		d := route(m, "anything", c.path, c.header, q, nil)
		if d.Service != bs+c.want {
			t.Errorf("%s?%s %v: got %s, want %s", c.path, c.query, c.header, d.Service, c.want)
		}
	}
}

func TestRouteActions(t *testing.T) {
	m := &computepb.UrlMap{
		DefaultService: proto.String(bs + "default"),
		HostRules:      []*computepb.HostRule{{Hosts: []string{"*"}, PathMatcher: proto.String("all")}},
		PathMatchers: []*computepb.PathMatcher{{
			Name:           proto.String("all"),
			DefaultService: proto.String(bs + "fallback"),
			PathRules: []*computepb.PathRule{
				{Paths: []string{"/old/*"}, UrlRedirect: &computepb.HttpRedirectAction{PrefixRedirect: proto.String("/new/"), RedirectResponseCode: proto.String("FOUND")}},
				{Paths: []string{"/secure"}, UrlRedirect: &computepb.HttpRedirectAction{HttpsRedirect: proto.Bool(true), StripQuery: proto.Bool(true)}},
				{Paths: []string{"/api/*"}, Service: proto.String(bs + "api"), RouteAction: &computepb.HttpRouteAction{
					UrlRewrite: &computepb.UrlRewrite{PathPrefixRewrite: proto.String("/"), HostRewrite: proto.String("backend.internal")},
				}},
				{Paths: []string{"/split/*"}, RouteAction: &computepb.HttpRouteAction{WeightedBackendServices: []*computepb.WeightedBackendService{
					{BackendService: proto.String(bs + "blue"), Weight: proto.Uint32(90)},
					{BackendService: proto.String(bs + "green"), Weight: proto.Uint32(10)},
				}}},
			},
		}},
	}

	d := route(m, "h", "/old/a/b", nil, nil, nil)
	if to, code := redirectURL(d, "http", "h:9100", "/old/a/b", "x=1"); to != "http://h:9100/new/a/b?x=1" || code != 302 {
		t.Errorf("prefix redirect: %s %d", to, code)
	}
	d = route(m, "h", "/secure", nil, nil, nil)
	if to, code := redirectURL(d, "http", "h", "/secure", "x=1"); to != "https://h/secure" || code != 301 {
		t.Errorf("https redirect: %s %d", to, code)
	}
	d = route(m, "h", "/api/users", nil, nil, nil)
	if d.Service != bs+"api" || rewritePath(d, "/api/users") != "/users" || d.Rewrite.GetHostRewrite() != "backend.internal" {
		t.Errorf("rewrite: %+v %s", d, rewritePath(d, "/api/users"))
	}
	// The pick decides the weighted backend: [0,90) blue, [90,100) green.
	for n, want := range map[int]string{0: "blue", 89: "blue", 90: "green", 99: "green"} {
		d := route(m, "h", "/split/x", nil, nil, func(total int) int {
			if total != 100 {
				t.Errorf("total weight %d", total)
			}
			return n
		})
		if d.Service != bs+want {
			t.Errorf("pick %d: %s", n, d.Service)
		}
	}
}

func TestCanonical(t *testing.T) {
	for in, want := range map[string]string{
		"global/backendServices/b":                                        linkPrefix + "projects/p/global/backendServices/b",
		"projects/q/global/urlMaps/m":                                     linkPrefix + "projects/q/global/urlMaps/m",
		"https://compute.googleapis.com/compute/v1/projects/q/global/x/y": linkPrefix + "projects/q/global/x/y",
		"regions/eu/networkEndpointGroups/n":                              linkPrefix + "projects/p/regions/eu/networkEndpointGroups/n",
		"bare-name":                                                       "bare-name",
	} {
		if got := canonical("p", in); got != want {
			t.Errorf("canonical(%q) = %q, want %q", in, got, want)
		}
	}
}

// The longest path wins whatever the order of the rules.
func TestLongestPathAnyOrder(t *testing.T) {
	long := &computepb.PathRule{Paths: []string{"/a/b/*"}, Service: proto.String("long")}
	short := &computepb.PathRule{Paths: []string{"/a/*"}, Service: proto.String("short")}
	for _, rules := range [][]*computepb.PathRule{{long, short}, {short, long}} {
		if pr, prefix := longestPath(rules, "/a/b/c"); pr.GetService() != "long" || prefix != "/a/b/" {
			t.Errorf("%v: %v %q", rules, pr, prefix)
		}
		if pr, _ := longestPath(rules, "/a/x"); pr.GetService() != "short" {
			t.Errorf("%v: %v", rules, pr)
		}
	}
}

func TestMergePatch(t *testing.T) {
	dst := &computepb.Router{
		Name:        proto.String("r"),
		Description: proto.String("old"),
		Bgp:         &computepb.RouterBgp{Asn: proto.Uint32(64514), AdvertiseMode: proto.String("DEFAULT")},
		Nats:        []*computepb.RouterNat{{Name: proto.String("a")}, {Name: proto.String("b")}},
	}
	patch := &computepb.Router{
		Bgp:  &computepb.RouterBgp{Asn: proto.Uint32(65000)},
		Nats: []*computepb.RouterNat{{Name: proto.String("b")}},
	}
	mergePatch(dst.ProtoReflect(), patch.ProtoReflect())
	// Lists are replaced, messages merged, untouched fields kept.
	if len(dst.Nats) != 1 || dst.Nats[0].GetName() != "b" || dst.Bgp.GetAsn() != 65000 || dst.Bgp.GetAdvertiseMode() != "DEFAULT" || dst.GetDescription() != "old" {
		t.Errorf("after the patch: %v", dst)
	}
}
