package compute

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	certpb "cloud.google.com/go/certificatemanager/apiv1/certificatemanagerpb"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
	"github.com/6cclab/stackyard/pkg/gcp/certmanager"
)

func addLB(t *testing.T, s *Service, m *computepb.UrlMap, certs ...string) string {
	t.Helper()
	testValue[*computepb.Operation](t)(s.urlMaps.insert(project, "", m))
	mapLink := selfLink(project, "global", "urlMaps", m.GetName())
	collection := "targetHttpProxies"
	if len(certs) == 0 {
		testValue[*computepb.Operation](t)(s.httpProxies.insert(project, "", &computepb.TargetHttpProxy{Name: m.Name, UrlMap: &mapLink}))
	} else {
		collection = "targetHttpsProxies"
		testValue[*computepb.Operation](t)(s.tlsProxies.insert(project, "", &computepb.TargetHttpsProxy{Name: m.Name, UrlMap: &mapLink, SslCertificates: certs}))
	}
	testValue[*computepb.Operation](t)(s.insertRule(project, "", &computepb.ForwardingRule{
		Name: m.Name, Target: proto.String(selfLink(project, "global", collection, m.GetName())),
	}))
	return (&env{t: t, svc: s}).lbURL(m.GetName())
}

func addLBGroup(t *testing.T, e vmClientEnv, name string, instances ...string) string {
	t.Helper()
	ctx := e.ctx
	client := testValue[*computeapi.InstanceGroupsClient](t)(computeapi.NewInstanceGroupsRESTClient(ctx, e.opts...))
	defer client.Close()
	wait(t)(client.Insert(ctx, &computepb.InsertInstanceGroupRequest{
		Project: project, Zone: vmTestZone,
		InstanceGroupResource: &computepb.InstanceGroup{Name: &name, NamedPorts: []*computepb.NamedPort{{Name: proto.String("http"), Port: proto.Int32(80)}}},
	}))
	var refs []*computepb.InstanceReference
	for _, name := range instances {
		refs = append(refs, &computepb.InstanceReference{Instance: proto.String(e.get(t, name).GetSelfLink())})
	}
	wait(t)(client.AddInstances(ctx, &computepb.AddInstancesInstanceGroupRequest{
		Project: project, Zone: vmTestZone, InstanceGroup: name,
		InstanceGroupsAddInstancesRequestResource: &computepb.InstanceGroupsAddInstancesRequest{Instances: refs},
	}))
	return selfLink(project, zoneScope(vmTestZone), "instanceGroups", name)
}

func addLBCheck(t *testing.T, s *Service) string {
	t.Helper()
	testValue[*computepb.Operation](t)(s.healthChecks.insert(project, "", &computepb.HealthCheck{
		Name: proto.String("health"), CheckIntervalSec: proto.Int32(2), TimeoutSec: proto.Int32(1),
		HttpHealthCheck: &computepb.HTTPHealthCheck{PortSpecification: proto.String("USE_SERVING_PORT"), RequestPath: proto.String("/health")},
	}))
	return selfLink(project, "global", "healthChecks", "health")
}

func addLBBackend(t *testing.T, s *Service, name, group, check string, cookie bool) string {
	t.Helper()
	b := &computepb.BackendService{Name: &name, Backends: []*computepb.Backend{{Group: &group}}}
	if check != "" {
		b.HealthChecks = []string{check}
	}
	if cookie {
		b.SessionAffinity, b.AffinityCookieTtlSec = proto.String("GENERATED_COOKIE"), proto.Int32(60)
	}
	testValue[*computepb.Operation](t)(s.backends.insert(project, "", b))
	return selfLink(project, "global", "backendServices", name)
}

func TestVMBackendHealthClock(t *testing.T) {
	var healthy atomic.Bool
	var probes atomic.Int64
	runtime := &containerstest.Runtime{Handler: func(_ containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path != "/health" {
				t.Errorf("probe path = %q", req.URL.Path)
			}
			probes.Add(1)
			if !healthy.Load() {
				w.WriteHeader(503)
			}
		})
	}}
	e := newVMClientEnv(t, VMOptions{Runtime: runtime})
	e.insert(t, testVM("health-vm"))
	e.clock.step(t, e.svc, 2*vmStageDuration)
	group := addLBGroup(t, e, "health-group", "health-vm")
	addLBBackend(t, e.svc, "health-backend", group, addLBCheck(t, e.svc), false)
	client := testValue[*computeapi.BackendServicesClient](t)(computeapi.NewBackendServicesRESTClient(e.ctx, e.opts...))
	defer client.Close()
	assertHealth := func(want string, count int64) {
		t.Helper()
		h := testValue[*computepb.BackendServiceGroupHealth](t)(client.GetHealth(e.ctx, &computepb.GetHealthBackendServiceRequest{
			Project: project, BackendService: "health-backend", ResourceGroupReferenceResource: &computepb.ResourceGroupReference{Group: &group},
		}))
		if len(h.HealthStatus) != 1 || h.HealthStatus[0].GetHealthState() != want || probes.Load() != count {
			t.Fatalf("want %s after %d probes, got %v after %d", want, count, h, probes.Load())
		}
	}
	healthy.Store(true)
	e.clock.step(t, e.svc, 0)
	assertHealth("UNHEALTHY", 1)
	e.clock.step(t, e.svc, time.Second)
	assertHealth("UNHEALTHY", 1)
	e.clock.step(t, e.svc, time.Second)
	assertHealth("HEALTHY", 2)
	healthy.Store(false)
	e.clock.step(t, e.svc, 2*time.Second)
	assertHealth("HEALTHY", 3)
	e.clock.step(t, e.svc, 2*time.Second)
	assertHealth("UNHEALTHY", 4)
}

func TestZonalNEGTrafficPolicies(t *testing.T) {
	var healthy, allUnhealthy, fail atomic.Bool
	var hits [2]atomic.Int64
	var secondHits atomic.Int64
	var mirror = make(chan string, 1)
	servers := make([]*httptest.Server, 0, 3)
	for i := range 3 {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if i == 2 {
				body, _ := io.ReadAll(req.Body)
				mirror <- req.Method + " " + req.URL.RequestURI() + " " + string(body)
				w.WriteHeader(http.StatusTeapot)
				return
			}
			if req.URL.Path == "/health" {
				if allUnhealthy.Load() || i == 0 && !healthy.Load() {
					w.WriteHeader(503)
				}
				return
			}
			hits[i].Add(1)
			if fail.Load() && secondHits.Add(1) == 1 {
				w.WriteHeader(503)
				return
			}
			io.WriteString(w, strconv.Itoa(i))
		}))
		t.Cleanup(server.Close)
		servers = append(servers, server)
	}
	clock := &vmTestClock{}
	var slept atomic.Int64
	s := testValue[*Service](t)(Open(t.TempDir(), Options{Now: clock.now, Random: func(int) int { return 0 },
		Sleep: func(_ context.Context, delay time.Duration) error { slept.Store(int64(delay)); return nil },
	}))
	t.Cleanup(func() { s.Close() })
	handler := testValue[http.Handler](t)(s.Handler())
	api := httptest.NewServer(handler)
	t.Cleanup(api.Close)
	client := testValue[*computeapi.NetworkEndpointGroupsClient](t)(computeapi.NewNetworkEndpointGroupsRESTClient(t.Context(),
		option.WithEndpoint(api.URL), option.WithoutAuthentication()))
	defer client.Close()
	neg := func(name string, servers ...*httptest.Server) string {
		t.Helper()
		wait(t)(client.Insert(t.Context(), &computepb.InsertNetworkEndpointGroupRequest{Project: project, Zone: vmTestZone, NetworkEndpointGroupResource: &computepb.NetworkEndpointGroup{Name: &name}}))
		var endpoints []*computepb.NetworkEndpoint
		for _, server := range servers {
			u, _ := url.Parse(server.URL)
			host, port, _ := net.SplitHostPort(u.Host)
			number, _ := strconv.Atoi(port)
			endpoints = append(endpoints, &computepb.NetworkEndpoint{IpAddress: &host, Port: proto.Int32(int32(number))})
		}
		wait(t)(client.AttachNetworkEndpoints(t.Context(), &computepb.AttachNetworkEndpointsNetworkEndpointGroupRequest{
			Project: project, Zone: vmTestZone, NetworkEndpointGroup: name,
			NetworkEndpointGroupsAttachEndpointsRequestResource: &computepb.NetworkEndpointGroupsAttachEndpointsRequest{NetworkEndpoints: endpoints},
		}))
		return selfLink(project, zoneScope(vmTestZone), "networkEndpointGroups", name)
	}
	group := neg("primary", servers[:2]...)
	mirrorGroup := neg("mirror", servers[2])
	check := addLBCheck(t, s)
	primary := addLBBackend(t, s, "primary", group, check, true)
	alternate := addLBBackend(t, s, "alternate", group, check, false)
	shadow := addLBBackend(t, s, "mirror", mirrorGroup, "", false)
	rule := func(priority int32, path string, service string, action *computepb.HttpRouteAction) *computepb.HttpRouteRule {
		return &computepb.HttpRouteRule{Priority: proto.Int32(priority), Service: &service, RouteAction: action,
			MatchRules: []*computepb.HttpRouteRuleMatch{{FullPathMatch: &path}}}
	}
	lb := addLB(t, s, &computepb.UrlMap{
		Name: proto.String("traffic"), DefaultService: &primary,
		HostRules: []*computepb.HostRule{{Hosts: []string{"*"}, PathMatcher: proto.String("test")}},
		PathMatchers: []*computepb.PathMatcher{{Name: proto.String("test"), DefaultService: &primary, RouteRules: []*computepb.HttpRouteRule{
			rule(1, "/retry", alternate, &computepb.HttpRouteAction{RetryPolicy: &computepb.HttpRetryPolicy{NumRetries: proto.Uint32(1), RetryConditions: []string{"5xx"}}}),
			rule(2, "/abort", primary, &computepb.HttpRouteAction{FaultInjectionPolicy: &computepb.HttpFaultInjection{
				Delay: &computepb.HttpFaultDelay{Percentage: proto.Float64(50), FixedDelay: &computepb.Duration{Nanos: proto.Int32(10_000_000)}},
				Abort: &computepb.HttpFaultAbort{Percentage: proto.Float64(100), HttpStatus: proto.Uint32(418)},
			}}),
			rule(3, "/copy", primary, &computepb.HttpRouteAction{RequestMirrorPolicy: &computepb.RequestMirrorPolicy{BackendService: &shadow}}),
		}}},
	})
	for range 2 {
		clock.step(t, s, 2*time.Second)
	}
	resp, body := get(t, lb+"/primary", "", nil)
	if resp.StatusCode != 200 || body != "1" || hits[0].Load() != 0 {
		t.Fatalf("unhealthy endpoint got traffic: %d %q (%d hits)", resp.StatusCode, body, hits[0].Load())
	}
	healthy.Store(true)
	for range 2 {
		clock.step(t, s, 2*time.Second)
	}
	resp, stickTo := get(t, lb+"/primary", "", nil)
	cookies := resp.Cookies()
	if len(cookies) != 1 || cookies[0].Name != "GCLB" || cookies[0].MaxAge != 60 {
		t.Fatalf("affinity cookies = %v", cookies)
	}
	for range 4 {
		_, body := get(t, lb+"/primary", "", http.Header{"Cookie": {cookies[0].Name + "=" + cookies[0].Value}})
		if body != stickTo {
			t.Fatalf("affinity moved %q to %q", stickTo, body)
		}
	}
	aborted, _ := get(t, lb+"/abort", "", nil)
	if aborted.StatusCode != 418 || time.Duration(slept.Load()) != 10*time.Millisecond {
		t.Fatalf("fault returned %d and delayed %v", aborted.StatusCode, time.Duration(slept.Load()))
	}
	fail.Store(true)
	before0, before1 := hits[0].Load(), hits[1].Load()
	retried, _ := get(t, lb+"/retry", "", nil)
	fail.Store(false)
	if retried.StatusCode != 200 || hits[0].Load() != before0+1 || hits[1].Load() != before1+1 {
		t.Fatalf("retry returned %d, endpoint counts %d %d", retried.StatusCode, hits[0].Load()-before0, hits[1].Load()-before1)
	}
	copyReq := testValue[*http.Request](t)(http.NewRequest(http.MethodPost, lb+"/copy?key=value", strings.NewReader("payload")))
	copyResp := testValue[*http.Response](t)(http.DefaultClient.Do(copyReq))
	copyResp.Body.Close()
	if copyResp.StatusCode != 200 {
		t.Fatalf("mirror affected the primary response: %d", copyResp.StatusCode)
	}
	select {
	case got := <-mirror:
		if got != "POST /copy?key=value payload" {
			t.Fatalf("mirrored request: %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("mirror did not receive the request")
	}
	allUnhealthy.Store(true)
	for range 2 {
		clock.step(t, s, 2*time.Second)
	}
	before0, before1 = hits[0].Load(), hits[1].Load()
	for range 2 {
		res, _ := get(t, lb+"/retry", "", nil)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("fail-open response = %d", res.StatusCode)
		}
	}
	if hits[0].Load() != before0+1 || hits[1].Load() != before1+1 {
		t.Fatal("fail-open traffic did not reach both endpoints")
	}
}

func TestForwardingRuleTLSBySNI(t *testing.T) {
	s := testValue[*Service](t)(Open(t.TempDir(), Options{}))
	t.Cleanup(func() { s.Close() })
	now := time.Now()
	var links []string
	roots := x509.NewCertPool()
	for i, name := range []string{"first", "second"} {
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		cert := &x509.Certificate{SerialNumber: big.NewInt(int64(i + 1)), DNSNames: []string{name + ".localhost"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour)}
		der := testValue[[]byte](t)(x509.CreateCertificate(rand.Reader, cert, cert, pub, key))
		priv := testValue[[]byte](t)(x509.MarshalPKCS8PrivateKey(key))
		certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
		keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: priv}))
		roots.AppendCertsFromPEM([]byte(certPEM))
		api := &sslCertificates{s: s}
		testValue[*computepb.Operation](t)(api.Insert(t.Context(), &computepb.InsertSslCertificateRequest{Project: project,
			SslCertificateResource: &computepb.SslCertificate{Name: &name, Certificate: &certPEM, PrivateKey: &keyPEM},
		}))
		read := testValue[*computepb.SslCertificate](t)(api.Get(t.Context(), &computepb.GetSslCertificateRequest{Project: project, SslCertificate: name}))
		if read.GetPrivateKey() != "" {
			t.Fatal("SSL certificate read exposed a private key")
		}
		links = append(links, read.GetSelfLink())
	}
	lb := addLB(t, s, &computepb.UrlMap{Name: proto.String("tls"), DefaultUrlRedirect: &computepb.HttpRedirectAction{PathRedirect: proto.String("/other")}}, links...)
	u := testValue[*url.URL](t)(url.Parse(lb))
	for i, host := range []string{"first.localhost", "second.localhost"} {
		conn := testValue[*tls.Conn](t)(tls.Dial("tcp", u.Host, &tls.Config{RootCAs: roots, ServerName: host}))
		if got := conn.ConnectionState().PeerCertificates[0].SerialNumber.Int64(); got != int64(i+1) {
			t.Errorf("SNI %q received certificate %d", host, got)
		}
		conn.Close()
	}
}

func TestManagedCertificateMapRedirect(t *testing.T) {
	const domain = "shop.example.com"
	parent := "projects/" + project + "/locations/global"
	root := t.TempDir()
	manager := certmanager.Open(root, nil)
	t.Cleanup(func() { manager.Close() })
	_, err := manager.CreateCertificate(t.Context(), &certpb.CreateCertificateRequest{
		Parent: parent, CertificateId: "shop", Certificate: &certpb.Certificate{
			Type: &certpb.Certificate_Managed{Managed: &certpb.Certificate_ManagedCertificate{Domains: []string{domain}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = manager.CreateCertificateMap(t.Context(), &certpb.CreateCertificateMapRequest{
		Parent: parent, CertificateMapId: "shop", CertificateMap: &certpb.CertificateMap{},
	})
	if err != nil {
		t.Fatal(err)
	}
	mapName := parent + "/certificateMaps/shop"
	_, err = manager.CreateCertificateMapEntry(t.Context(), &certpb.CreateCertificateMapEntryRequest{
		Parent: mapName, CertificateMapEntryId: "shop",
		CertificateMapEntry: &certpb.CertificateMapEntry{
			Match: &certpb.CertificateMapEntry_Hostname{Hostname: domain}, Certificates: []string{parent + "/certificates/shop"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := testValue[*Service](t)(Open(root, Options{CertificateMap: manager.TLSCertificates}))
	t.Cleanup(func() { s.Close() })
	backend := "website"
	testValue[*computepb.Operation](t)(s.buckets.insert(project, "", &computepb.BackendBucket{Name: &backend, BucketName: &backend}))
	web := &computepb.UrlMap{Name: proto.String("secure"), DefaultService: proto.String(selfLink(project, "global", "backendBuckets", backend))}
	testValue[*computepb.Operation](t)(s.urlMaps.insert(project, "", web))
	testValue[*computepb.Operation](t)(s.sslPolicies.insert(project, "", &computepb.SslPolicy{
		Name: proto.String("tls-modern"), Profile: proto.String("RESTRICTED"), MinTlsVersion: proto.String("TLS_1_3"),
	}))
	testValue[*computepb.Operation](t)(s.tlsProxies.insert(project, "", &computepb.TargetHttpsProxy{
		Name: web.Name, UrlMap: proto.String(selfLink(project, "global", "urlMaps", web.GetName())),
		CertificateMap: proto.String("//certificatemanager.googleapis.com/" + mapName),
		SslPolicy:      proto.String(selfLink(project, "global", "sslPolicies", "tls-modern")),
	}))
	testValue[*computepb.Operation](t)(s.insertRule(project, "", &computepb.ForwardingRule{
		Name: web.Name, Target: proto.String(selfLink(project, "global", "targetHttpsProxies", web.GetName())),
	}))
	lb := (&env{t: t, svc: s}).lbURL(web.GetName())
	u := testValue[*url.URL](t)(url.Parse(lb))
	_, port, _ := net.SplitHostPort(u.Host)
	httpLB := addLB(t, s, &computepb.UrlMap{
		Name: proto.String("redirect"), DefaultUrlRedirect: &computepb.HttpRedirectAction{HttpsRedirect: proto.Bool(true)},
	})
	host := domain + ".localhost"
	response, _ := get(t, httpLB+"/page?x=1", host, nil)
	if want := "https://" + net.JoinHostPort(host, port) + "/page?x=1"; response.Header.Get("Location") != want {
		t.Fatalf("redirect = %q, want %q", response.Header.Get("Location"), want)
	}
	untrusted := testValue[*tls.Conn](t)(tls.Dial("tcp", u.Host, &tls.Config{InsecureSkipVerify: true, ServerName: host}))
	untrusted.Close()
	roots := x509.NewCertPool()
	ca := testValue[[]byte](t)(os.ReadFile(filepath.Join(root, "lb-ca.pem")))
	if !roots.AppendCertsFromPEM(ca) {
		t.Fatal("Could not load the local CA")
	}
	for _, name := range []string{host, domain} {
		conn := testValue[*tls.Conn](t)(tls.Dial("tcp", u.Host, &tls.Config{RootCAs: roots, ServerName: name}))
		if conn.ConnectionState().Version != tls.VersionTLS13 {
			t.Errorf("negotiated TLS version = %x", conn.ConnectionState().Version)
		}
		conn.Close()
	}
	if conn, err := tls.Dial("tcp", u.Host, &tls.Config{RootCAs: roots, ServerName: host, MaxVersion: tls.VersionTLS12}); err == nil {
		conn.Close()
		t.Fatal("SSL policy accepted TLS 1.2")
	}
}
