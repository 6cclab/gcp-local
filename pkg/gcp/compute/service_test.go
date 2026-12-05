package compute

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	compute "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
)

const project = "my-project"

// fakeBackends records what reaches each backend.
type fakeBackends struct {
	run, fns, storage chan *http.Request
	objects           map[string]string // bucket/object → body
}

func newFakeBackends() *fakeBackends {
	f := &fakeBackends{run: make(chan *http.Request, 10), fns: make(chan *http.Request, 10), storage: make(chan *http.Request, 10), objects: map[string]string{}}
	return f
}

func (f *fakeBackends) Backends() Backends {
	echo := func(ch chan *http.Request, name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ch <- r
			w.Header().Set("X-Backend", name)
			io.WriteString(w, name+" "+r.URL.Path)
		})
	}
	return Backends{
		Run:       echo(f.run, "run"),
		Functions: echo(f.fns, "functions"),
		Storage: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f.storage <- r
			body, ok := f.objects[strings.TrimPrefix(r.URL.Path, "/")]
			if !ok {
				http.Error(w, "No such object", http.StatusNotFound)
				return
			}
			io.WriteString(w, body)
		}),
		Website: func(bucket string) (string, string, error) {
			if bucket == "site" {
				return "index.html", "404.html", nil
			}
			return "", "", nil
		},
	}
}

type env struct {
	t        *testing.T
	ctx      context.Context
	svc      *Service
	srv      *httptest.Server
	dir      string
	backends *fakeBackends
	opts     []option.ClientOption
}

func newEnv(t *testing.T) *env {
	e := &env{t: t, ctx: context.Background(), dir: t.TempDir(), backends: newFakeBackends()}
	e.open()
	t.Cleanup(func() { e.close() })
	return e
}

func (e *env) open() {
	svc, err := Open(e.dir, Options{Backends: e.backends.Backends()})
	if err != nil {
		e.t.Fatal(err)
	}
	h, err := svc.Handler()
	if err != nil {
		e.t.Fatal(err)
	}
	e.svc, e.srv = svc, httptest.NewServer(h)
	e.opts = []option.ClientOption{option.WithEndpoint(e.srv.URL), option.WithoutAuthentication()}
}

func (e *env) close() {
	if e.svc != nil {
		e.svc.Close()
		e.srv.Close()
		e.svc = nil
	}
}

// wait waits on an operation, as Terraform does, and fails on its error.
func wait(t *testing.T) func(*compute.Operation, error) {
	return func(op *compute.Operation, err error) { waitOp(t, op, err) }
}

func waitOp(t *testing.T, op *compute.Operation, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !op.Done() {
		t.Fatal("operation not done")
	}
}

func httpCode(err error) int {
	var ae *googleapi.Error
	if errors.As(err, &ae) {
		return ae.Code
	}
	return 0
}

// lbURL is the running load balancer of a forwarding rule.
func (e *env) lbURL(rule string) string {
	for _, lb := range e.svc.LoadBalancers(project) {
		if lb.ForwardingRule == rule {
			return lb.URL
		}
	}
	e.t.Fatalf("no load balancer for %s in %v", rule, e.svc.LoadBalancers(project))
	return ""
}

func get(t *testing.T, url, host string, header http.Header) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	if host != "" {
		req.Host = host
	}
	for k, v := range header {
		req.Header[k] = v
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

// setup creates a load balancer like the Terraform examples do: a Cloud Run
// service and a function behind serverless NEGs, and a website bucket.
func (e *env) setup() {
	t, ctx := e.t, e.ctx
	negs, err := compute.NewRegionNetworkEndpointGroupsRESTClient(ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer negs.Close()
	wait(t)(negs.Insert(ctx, &computepb.InsertRegionNetworkEndpointGroupRequest{Project: project, Region: "europe-west1", NetworkEndpointGroupResource: &computepb.NetworkEndpointGroup{
		Name: proto.String("api-neg"), NetworkEndpointType: proto.String("SERVERLESS"), CloudRun: &computepb.NetworkEndpointGroupCloudRun{Service: proto.String("api")},
	}}))
	wait(t)(negs.Insert(ctx, &computepb.InsertRegionNetworkEndpointGroupRequest{Project: project, Region: "europe-west1", NetworkEndpointGroupResource: &computepb.NetworkEndpointGroup{
		Name: proto.String("fn-neg"), NetworkEndpointType: proto.String("SERVERLESS"), CloudFunction: &computepb.NetworkEndpointGroupCloudFunction{Function: proto.String("hello")},
	}}))

	bss, err := compute.NewBackendServicesRESTClient(ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer bss.Close()
	for name, neg := range map[string]string{"api": "api-neg", "fn": "fn-neg"} {
		wait(t)(bss.Insert(ctx, &computepb.InsertBackendServiceRequest{Project: project, BackendServiceResource: &computepb.BackendService{
			Name: proto.String(name), LoadBalancingScheme: proto.String("EXTERNAL_MANAGED"),
			Backends:             []*computepb.Backend{{Group: proto.String("projects/" + project + "/regions/europe-west1/networkEndpointGroups/" + neg)}},
			CustomRequestHeaders: []string{"X-From-LB: yes"},
		}}))
	}
	bbs, err := compute.NewBackendBucketsRESTClient(ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer bbs.Close()
	wait(t)(bbs.Insert(ctx, &computepb.InsertBackendBucketRequest{Project: project, BackendBucketResource: &computepb.BackendBucket{
		Name: proto.String("site"), BucketName: proto.String("site"),
	}}))

	maps, err := compute.NewUrlMapsRESTClient(ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer maps.Close()
	wait(t)(maps.Insert(ctx, &computepb.InsertUrlMapRequest{Project: project, UrlMapResource: &computepb.UrlMap{
		Name:           proto.String("web"),
		DefaultService: proto.String("global/backendBuckets/site"),
		HostRules:      []*computepb.HostRule{{Hosts: []string{"example.com"}, PathMatcher: proto.String("main")}},
		PathMatchers: []*computepb.PathMatcher{{
			Name:           proto.String("main"),
			DefaultService: proto.String("global/backendBuckets/site"),
			PathRules: []*computepb.PathRule{
				{Paths: []string{"/api/*"}, Service: proto.String("global/backendServices/api"), RouteAction: &computepb.HttpRouteAction{
					UrlRewrite: &computepb.UrlRewrite{PathPrefixRewrite: proto.String("/")},
				}},
				{Paths: []string{"/hello"}, Service: proto.String("global/backendServices/fn")},
			},
		}},
	}}))

	proxies, err := compute.NewTargetHttpProxiesRESTClient(ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer proxies.Close()
	wait(t)(proxies.Insert(ctx, &computepb.InsertTargetHttpProxyRequest{Project: project, TargetHttpProxyResource: &computepb.TargetHttpProxy{
		Name: proto.String("web"), UrlMap: proto.String("global/urlMaps/web"),
	}}))

	addrs, err := compute.NewGlobalAddressesRESTClient(ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer addrs.Close()
	wait(t)(addrs.Insert(ctx, &computepb.InsertGlobalAddressRequest{Project: project, AddressResource: &computepb.Address{Name: proto.String("web-ip")}}))

	rules, err := compute.NewGlobalForwardingRulesRESTClient(ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer rules.Close()
	wait(t)(rules.Insert(ctx, &computepb.InsertGlobalForwardingRuleRequest{Project: project, ForwardingRuleResource: &computepb.ForwardingRule{
		Name: proto.String("web"), Target: proto.String("global/targetHttpProxies/web"), PortRange: proto.String("80"),
		IPAddress: proto.String("projects/" + project + "/global/addresses/web-ip"), LoadBalancingScheme: proto.String("EXTERNAL_MANAGED"),
	}}))
}

func TestLoadBalancer(t *testing.T) {
	e := newEnv(t)
	e.setup()
	lb := e.lbURL("web")

	// Path rules pick the backend; the rewrite strips /api.
	resp, body := get(t, lb+"/api/users?x=1", "example.com", nil)
	if resp.StatusCode != 200 || body != "run /my-project/europe-west1/api/users" {
		t.Fatalf("api: %d %q", resp.StatusCode, body)
	}
	r := <-e.backends.run
	if r.URL.RawQuery != "x=1" || r.Header.Get("X-From-LB") != "yes" || r.Header.Get("X-Forwarded-Proto") != "http" || !strings.HasPrefix(r.Header.Get("X-Forwarded-For"), "127.0.0.1") {
		t.Errorf("request at the backend: %v %v", r.URL, r.Header)
	}
	if _, body := get(t, lb+"/hello", "example.com", nil); body != "functions /my-project/europe-west1/hello/hello" {
		t.Errorf("function: %q", body)
	}
	// .localhost reaches the same rules, so a browser needs no /etc/hosts.
	if _, body := get(t, lb+"/hello", "example.com.localhost", nil); body != "functions /my-project/europe-west1/hello/hello" {
		t.Errorf("function via .localhost: %q", body)
	}

	// The bucket serves the main page for /, the object, and the 404 page.
	e.backends.objects["site/index.html"] = "home"
	e.backends.objects["site/app.js"] = "js"
	e.backends.objects["site/404.html"] = "missing"
	if resp, body := get(t, lb+"/", "other.org", nil); resp.StatusCode != 200 || body != "home" {
		t.Errorf("main page: %d %q", resp.StatusCode, body)
	}
	if _, body := get(t, lb+"/app.js", "other.org", nil); body != "js" {
		t.Errorf("object: %q", body)
	}
	if resp, body := get(t, lb+"/nope", "other.org", nil); resp.StatusCode != 404 || body != "missing" {
		t.Errorf("404 page: %d %q", resp.StatusCode, body)
	}

	// The address is read as this machine's.
	addrs, _ := compute.NewGlobalAddressesRESTClient(e.ctx, e.opts...)
	defer addrs.Close()
	a, err := addrs.Get(e.ctx, &computepb.GetGlobalAddressRequest{Project: project, Address: "web-ip"})
	if err != nil || a.GetAddress() != "127.0.0.1" || a.GetSelfLink() != linkPrefix+"projects/my-project/global/addresses/web-ip" {
		t.Errorf("address: %v %v", a, err)
	}
	rules, _ := compute.NewGlobalForwardingRulesRESTClient(e.ctx, e.opts...)
	defer rules.Close()
	fr, err := rules.Get(e.ctx, &computepb.GetGlobalForwardingRuleRequest{Project: project, ForwardingRule: "web"})
	if err != nil || fr.GetIPAddress() != "127.0.0.1" || fr.GetPortRange() != "80-80" || fr.GetTarget() != linkPrefix+"projects/my-project/global/targetHttpProxies/web" {
		t.Errorf("forwarding rule: %v %v", fr, err)
	}
}

func TestChangesApplyAtOnce(t *testing.T) {
	e := newEnv(t)
	e.setup()
	lb := e.lbURL("web")
	maps, _ := compute.NewUrlMapsRESTClient(e.ctx, e.opts...)
	defer maps.Close()

	m, err := maps.Get(e.ctx, &computepb.GetUrlMapRequest{Project: project, UrlMap: "web"})
	if err != nil {
		t.Fatal(err)
	}
	stale := m.GetFingerprint()
	m.DefaultService = proto.String(linkPrefix + "projects/my-project/global/backendServices/fn")
	m.HostRules = nil
	m.PathMatchers = nil
	wait(t)(maps.Update(e.ctx, &computepb.UpdateUrlMapRequest{Project: project, UrlMap: "web", UrlMapResource: m}))
	if _, body := get(t, lb+"/anything", "example.com", nil); body != "functions /my-project/europe-west1/hello/anything" {
		t.Errorf("after the update: %q", body)
	}
	got, _ := maps.Get(e.ctx, &computepb.GetUrlMapRequest{Project: project, UrlMap: "web"})
	if got.GetFingerprint() == stale || got.GetId() != m.GetId() || got.GetCreationTimestamp() != m.GetCreationTimestamp() {
		t.Errorf("after the update: %v", got)
	}

	// An update with an old fingerprint is refused.
	m.Fingerprint = proto.String(stale)
	if _, err := maps.Update(e.ctx, &computepb.UpdateUrlMapRequest{Project: project, UrlMap: "web", UrlMapResource: m}); httpCode(err) != 400 {
		t.Errorf("stale fingerprint: %v", err)
	}

	// A redirect answers from the load balancer.
	m = got
	m.DefaultService = nil
	m.DefaultUrlRedirect = &computepb.HttpRedirectAction{HttpsRedirect: proto.Bool(true)}
	wait(t)(maps.Update(e.ctx, &computepb.UpdateUrlMapRequest{Project: project, UrlMap: "web", UrlMapResource: m}))
	if resp, _ := get(t, lb+"/x?y=1", "example.com", nil); resp.StatusCode != 301 || resp.Header.Get("Location") != "https://example.com/x?y=1" {
		t.Errorf("redirect: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestDeleteOrder(t *testing.T) {
	e := newEnv(t)
	e.setup()
	lb := e.lbURL("web")
	ctx := e.ctx

	// What's in use can't be deleted: Terraform deletes in dependency order.
	bss, _ := compute.NewBackendServicesRESTClient(ctx, e.opts...)
	defer bss.Close()
	_, err := bss.Delete(ctx, &computepb.DeleteBackendServiceRequest{Project: project, BackendService: "api"})
	if httpCode(err) != 400 || !strings.Contains(err.Error(), "urlMaps/web") {
		t.Errorf("deleting a backend service in use: %v", err)
	}
	negs, _ := compute.NewRegionNetworkEndpointGroupsRESTClient(ctx, e.opts...)
	defer negs.Close()
	if _, err := negs.Delete(ctx, &computepb.DeleteRegionNetworkEndpointGroupRequest{Project: project, Region: "europe-west1", NetworkEndpointGroup: "api-neg"}); httpCode(err) != 400 {
		t.Errorf("deleting a NEG in use: %v", err)
	}
	// References must exist.
	maps, _ := compute.NewUrlMapsRESTClient(ctx, e.opts...)
	defer maps.Close()
	if _, err := maps.Insert(ctx, &computepb.InsertUrlMapRequest{Project: project, UrlMapResource: &computepb.UrlMap{
		Name: proto.String("broken"), DefaultService: proto.String("global/backendServices/nope"),
	}}); httpCode(err) != 404 {
		t.Errorf("a map to a missing service: %v", err)
	}
	if _, err := maps.Insert(ctx, &computepb.InsertUrlMapRequest{Project: project, UrlMapResource: &computepb.UrlMap{
		Name: proto.String("web"), DefaultService: proto.String("global/backendBuckets/site"),
	}}); httpCode(err) != 409 {
		t.Errorf("a duplicate: %v", err)
	}

	// Deleting the forwarding rule stops its load balancer.
	rules, _ := compute.NewGlobalForwardingRulesRESTClient(ctx, e.opts...)
	defer rules.Close()
	wait(t)(rules.Delete(ctx, &computepb.DeleteGlobalForwardingRuleRequest{Project: project, ForwardingRule: "web"}))
	if _, err := http.Get(lb + "/"); err == nil {
		t.Error("the load balancer still answers")
	}
	if len(e.svc.LoadBalancers(project)) != 0 {
		t.Errorf("load balancers: %v", e.svc.LoadBalancers(project))
	}
	proxies, _ := compute.NewTargetHttpProxiesRESTClient(ctx, e.opts...)
	defer proxies.Close()
	wait(t)(proxies.Delete(ctx, &computepb.DeleteTargetHttpProxyRequest{Project: project, TargetHttpProxy: "web"}))
	wait(t)(maps.Delete(ctx, &computepb.DeleteUrlMapRequest{Project: project, UrlMap: "web"}))
	wait(t)(bss.Delete(ctx, &computepb.DeleteBackendServiceRequest{Project: project, BackendService: "api"}))
	wait(t)(negs.Delete(ctx, &computepb.DeleteRegionNetworkEndpointGroupRequest{Project: project, Region: "europe-west1", NetworkEndpointGroup: "api-neg"}))
	if _, err := bss.Get(ctx, &computepb.GetBackendServiceRequest{Project: project, BackendService: "api"}); httpCode(err) != 404 {
		t.Errorf("after delete: %v", err)
	}
}

func TestRestartKeepsPort(t *testing.T) {
	e := newEnv(t)
	e.setup()
	lb := e.lbURL("web")
	e.close()
	e.open()
	if got := e.lbURL("web"); got != lb {
		t.Errorf("after a restart: %s, before %s", got, lb)
	}
	if _, body := get(t, lb+"/hello", "example.com", nil); body != "functions /my-project/europe-west1/hello/hello" {
		t.Errorf("after a restart: %q", body)
	}
}

func TestUnsupported(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	negs, _ := compute.NewRegionNetworkEndpointGroupsRESTClient(ctx, e.opts...)
	defer negs.Close()
	_, err := negs.Insert(ctx, &computepb.InsertRegionNetworkEndpointGroupRequest{Project: project, Region: "europe-west1", NetworkEndpointGroupResource: &computepb.NetworkEndpointGroup{
		Name: proto.String("vm"), NetworkEndpointType: proto.String("GCE_VM_IP_PORT"),
	}})
	if httpCode(err) != 501 {
		t.Errorf("a VM NEG: %v", err)
	}
	// Other Compute APIs answer 501, which Terraform shows as an error
	// rather than a missing resource.
	resp, err := http.Get(e.srv.URL + "/compute/v1/projects/my-project/zones/europe-west1-b/acceleratorTypes")
	if err != nil || resp.StatusCode != 501 {
		t.Errorf("accelerator types: %v %v", resp, err)
	}
}
