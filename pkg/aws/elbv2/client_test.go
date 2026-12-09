package elbv2_test

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	elb "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"

	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/elbv2"
)

func must[T any](t *testing.T) func(T, error) T {
	t.Helper()
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func fixed(text string) types.Action {
	return types.Action{Type: "fixed-response", FixedResponseConfig: &types.FixedResponseActionConfig{StatusCode: aws.String("200"), ContentType: aws.String("text/plain"), MessageBody: aws.String(text)}}
}

func TestSDKAndLiveListeners(t *testing.T) {
	e := awstest.New(t)
	clock := awstest.NewClock()
	var pick atomic.Int32
	s := elbv2.Open(e.StateDir, clock.Now, elbv2.Options{Pick: func(n int) int { return int(pick.Load()) % n }})
	t.Cleanup(func() { s.Close() })
	e.Edge.Handle(elbv2.Name, s.Handler())
	client := elb.NewFromConfig(e.Config())
	ctx := t.Context()
	var failing atomic.Bool
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			if failing.Load() {
				w.WriteHeader(500)
			} else {
				w.WriteHeader(204)
			}
			return
		}
		if r.URL.Path == "/backend-redirect" {
			http.Redirect(w, r, "/elsewhere", 302)
			return
		}
		io.WriteString(w, r.URL.Path+" "+r.URL.RawQuery)
	}))
	defer backend.Close()
	host, portText := mustHostPort(t, strings.TrimPrefix(backend.URL, "http://"))
	port := must[int](t)(strconv.Atoi(portText))
	lb := must[*elb.CreateLoadBalancerOutput](t)(client.CreateLoadBalancer(ctx, &elb.CreateLoadBalancerInput{
		Name: aws.String("test-app"), Tags: []types.Tag{{Key: aws.String("Team"), Value: aws.String("test")}},
	})).LoadBalancers[0]
	if !strings.HasPrefix(*lb.DNSName, "test-app-") || !strings.HasSuffix(*lb.DNSName, ".us-east-1.elb.amazonaws.com") || !lb.CreatedTime.Equal(clock.Now()) {
		t.Fatalf("load balancer = %+v", lb)
	}
	tags := must[*elb.DescribeTagsOutput](t)(client.DescribeTags(ctx, &elb.DescribeTagsInput{ResourceArns: []string{*lb.LoadBalancerArn}}))
	if len(tags.TagDescriptions) != 1 || aws.ToString(tags.TagDescriptions[0].Tags[0].Value) != "test" {
		t.Fatalf("tags = %+v", tags)
	}
	group := func(name string) *string {
		g := must[*elb.CreateTargetGroupOutput](t)(client.CreateTargetGroup(ctx, &elb.CreateTargetGroupInput{
			Name: aws.String(name), TargetType: "ip", Protocol: "HTTP", Port: aws.Int32(int32(port)),
			HealthCheckPath: aws.String("/health"), Matcher: &types.Matcher{HttpCode: aws.String("200-204")},
			HealthCheckIntervalSeconds: aws.Int32(5), HealthyThresholdCount: aws.Int32(2), UnhealthyThresholdCount: aws.Int32(2),
		}))
		return g.TargetGroups[0].TargetGroupArn
	}
	ip, empty := group("active"), group("empty")
	target := types.TargetDescription{Id: aws.String(host)}
	describe := func(want types.TargetHealthStateEnum) {
		t.Helper()
		h := must[*elb.DescribeTargetHealthOutput](t)(client.DescribeTargetHealth(ctx, &elb.DescribeTargetHealthInput{TargetGroupArn: ip, Targets: []types.TargetDescription{target}}))
		if len(h.TargetHealthDescriptions) != 1 || h.TargetHealthDescriptions[0].TargetHealth.State != want {
			t.Fatalf("target health = %+v, want %s", h.TargetHealthDescriptions, want)
		}
	}
	must[*elb.RegisterTargetsOutput](t)(client.RegisterTargets(ctx, &elb.RegisterTargetsInput{TargetGroupArn: ip, Targets: []types.TargetDescription{target}}))
	describe("unused")
	listener := must[*elb.CreateListenerOutput](t)(client.CreateListener(ctx, &elb.CreateListenerInput{
		LoadBalancerArn: lb.LoadBalancerArn, Protocol: "HTTP", Port: aws.Int32(80), DefaultActions: []types.Action{fixed("default")},
	})).Listeners[0]
	addRule := func(n int32, c []types.RuleCondition, a types.Action) {
		t.Helper()
		must[*elb.CreateRuleOutput](t)(client.CreateRule(ctx, &elb.CreateRuleInput{ListenerArn: listener.ListenerArn, Priority: aws.Int32(n), Conditions: c, Actions: []types.Action{a}}))
	}
	path := func(value string) types.RuleCondition {
		return types.RuleCondition{Field: aws.String("path-pattern"), PathPatternConfig: &types.PathPatternConditionConfig{Values: []string{value}}}
	}
	forward := types.Action{Type: "forward", TargetGroupArn: ip}
	addRule(10, []types.RuleCondition{
		{Field: aws.String("host-header"), HostHeaderConfig: &types.HostHeaderConditionConfig{Values: []string{"api.example.test"}}},
		path("/api/*"),
		{Field: aws.String("http-header"), HttpHeaderConfig: &types.HttpHeaderConditionConfig{HttpHeaderName: aws.String("X-Test"), Values: []string{"any*"}}},
		{Field: aws.String("http-request-method"), HttpRequestMethodConfig: &types.HttpRequestMethodConditionConfig{Values: []string{"GET"}}},
		{Field: aws.String("query-string"), QueryStringConfig: &types.QueryStringConditionConfig{Values: []types.QueryStringKeyValuePair{{Key: aws.String("q"), Value: aws.String("yes")}}}},
		{Field: aws.String("source-ip"), SourceIpConfig: &types.SourceIpConditionConfig{Values: []string{"127.0.0.0/8"}}},
	}, forward)
	addRule(11, []types.RuleCondition{path("/backend-redirect")}, forward)
	addRule(20, []types.RuleCondition{path("/weighted")}, types.Action{Type: "forward", ForwardConfig: &types.ForwardActionConfig{
		TargetGroups:                []types.TargetGroupTuple{{TargetGroupArn: ip, Weight: aws.Int32(2)}, {TargetGroupArn: empty, Weight: aws.Int32(1)}},
		TargetGroupStickinessConfig: &types.TargetGroupStickinessConfig{Enabled: aws.Bool(true), DurationSeconds: aws.Int32(120)},
	}})
	addRule(30, []types.RuleCondition{path("/redirect")}, types.Action{Type: "redirect", RedirectConfig: &types.RedirectActionConfig{Host: aws.String("redirect.example.test"), Port: aws.String("443"), Protocol: aws.String("HTTPS"), Path: aws.String("/new/#{path}"), StatusCode: "HTTP_301"}})
	rules := must[*elb.DescribeRulesOutput](t)(client.DescribeRules(ctx, &elb.DescribeRulesInput{ListenerArn: listener.ListenerArn, PageSize: aws.Int32(2)}))
	if len(rules.Rules) != 2 || *rules.Rules[0].Priority != "10" || rules.NextMarker == nil {
		t.Fatalf("rules = %+v", rules)
	}
	rules = must[*elb.DescribeRulesOutput](t)(client.DescribeRules(ctx, &elb.DescribeRulesInput{ListenerArn: listener.ListenerArn, Marker: rules.NextMarker}))
	if len(rules.Rules) != 3 || !aws.ToBool(rules.Rules[2].IsDefault) {
		t.Fatalf("last page = %+v", rules)
	}

	endpoint := s.Endpoints()[0].URL
	httpClient := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	call := func(path, host string, cookie *http.Cookie, code int, want string) *http.Response {
		t.Helper()
		r := must[*http.Request](t)(http.NewRequestWithContext(ctx, "GET", endpoint+path, nil))
		if host != "" {
			r.Host = host
		}
		r.Header.Set("X-Test", "AnYthing")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		resp := must[*http.Response](t)(httpClient.Do(r))
		defer resp.Body.Close()
		data := must[[]byte](t)(io.ReadAll(resp.Body))
		if resp.StatusCode != code || (want != "" && string(data) != want) {
			t.Fatalf("%s = %d %q, want %d %q", path, resp.StatusCode, data, code, want)
		}
		return resp
	}
	describe("initial")
	s.Tick(ctx)
	describe("healthy")
	call("/api/x?q=yes", "api.example.test.localhost", nil, 200, "/api/x q=yes")
	call("/api/x?q=no", "api.example.test.localhost", nil, 200, "default")
	call("/api/x?q=yes", "wrong.localhost", nil, 200, "default")
	if got := call("/backend-redirect", "", nil, 302, "").Header.Get("Location"); got != "/elsewhere" {
		t.Fatalf("backend redirect = %s", got)
	}
	if got := call("/redirect?q=1", "", nil, 301, "").Header.Get("Location"); got != "https://redirect.example.test/new/redirect?q=1" {
		t.Fatalf("redirect = %s", got)
	}
	sticky := call("/weighted", "", nil, 200, "/weighted ").Cookies()[0]
	pick.Store(2)
	call("/weighted", "", nil, 503, "")
	call("/weighted", "", sticky, 200, "/weighted ")

	failing.Store(true)
	clock.Advance(5 * time.Second)
	s.Tick(ctx)
	describe("healthy")
	clock.Advance(5 * time.Second)
	s.Tick(ctx)
	describe("unhealthy")
	call("/api/x?q=yes", "api.example.test.localhost", nil, 503, "")
	must[*elb.ModifyTargetGroupAttributesOutput](t)(client.ModifyTargetGroupAttributes(ctx, &elb.ModifyTargetGroupAttributesInput{TargetGroupArn: ip, Attributes: []types.TargetGroupAttribute{{Key: aws.String("deregistration_delay.timeout_seconds"), Value: aws.String("4")}}}))
	must[*elb.DeregisterTargetsOutput](t)(client.DeregisterTargets(ctx, &elb.DeregisterTargetsInput{TargetGroupArn: ip, Targets: []types.TargetDescription{target}}))
	describe("draining")
	clock.Advance(4 * time.Second)
	s.Tick(ctx)
	describe("unused")
	other := elb.NewFromConfig(e.ConfigAs("123456789012", "test", ""))
	if v := must[*elb.DescribeLoadBalancersOutput](t)(other.DescribeLoadBalancers(ctx, &elb.DescribeLoadBalancersInput{})); len(v.LoadBalancers) != 0 {
		t.Fatalf("other account: %+v", v)
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = elbv2.Open(e.StateDir, clock.Now)
	if err := s.Restore(ctx); err != nil {
		t.Fatal(err)
	}
	if got := s.Endpoints()[0].URL; got != endpoint {
		t.Fatalf("restored listener = %s, want %s", got, endpoint)
	}
	call("/", "", nil, 200, "default")
}

func mustHostPort(t *testing.T, addr string) (string, string) {
	t.Helper()
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	return host, port
}

func TestNLBEcho(t *testing.T) {
	backend := must[net.Listener](t)(net.Listen("tcp", "127.0.0.1:0"))
	defer backend.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := backend.Accept()
			if err != nil {
				return
			}
			go func() { defer conn.Close(); io.Copy(conn, conn) }()
		}
	}()
	t.Cleanup(func() { backend.Close(); <-done })
	e := awstest.New(t)
	s := elbv2.Open(e.StateDir, awstest.NewClock().Now)
	t.Cleanup(func() { s.Close() })
	e.Edge.Handle(elbv2.Name, s.Handler())
	c := elb.NewFromConfig(e.Config())
	ctx := t.Context()
	lb := must[*elb.CreateLoadBalancerOutput](t)(c.CreateLoadBalancer(ctx, &elb.CreateLoadBalancerInput{Name: aws.String("network"), Type: "network"})).LoadBalancers[0]
	g := must[*elb.CreateTargetGroupOutput](t)(c.CreateTargetGroup(ctx, &elb.CreateTargetGroupInput{Name: aws.String("tcp"), Protocol: "TCP", Port: aws.Int32(int32(backend.Addr().(*net.TCPAddr).Port)), TargetType: "ip"})).TargetGroups[0]
	must[*elb.RegisterTargetsOutput](t)(c.RegisterTargets(ctx, &elb.RegisterTargetsInput{TargetGroupArn: g.TargetGroupArn, Targets: []types.TargetDescription{{Id: aws.String("127.0.0.1")}}}))
	must[*elb.CreateListenerOutput](t)(c.CreateListener(ctx, &elb.CreateListenerInput{LoadBalancerArn: lb.LoadBalancerArn, Protocol: "TCP", Port: aws.Int32(8080), DefaultActions: []types.Action{{Type: "forward", TargetGroupArn: g.TargetGroupArn}}}))
	s.Tick(ctx)
	conn := must[net.Conn](t)(net.DialTimeout("tcp", strings.TrimPrefix(s.Endpoints()[0].URL, "tcp://"), 3*time.Second))
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	message := []byte{0, 'e', 'c', 'h', 'o', 255}
	must[int](t)(conn.Write(message))
	got := make([]byte, len(message))
	must[int](t)(io.ReadFull(conn, got))
	if string(got) != string(message) {
		t.Fatalf("echo = %v", got)
	}
}
