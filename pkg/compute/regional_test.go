package compute

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	compute "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

func testValue[T any](t *testing.T) func(T, error) T {
	t.Helper()
	return func(value T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

func assertHTTPError(t *testing.T, err error, code int, message string) {
	t.Helper()
	if httpCode(err) != code || !strings.Contains(err.Error(), message) {
		t.Fatalf("want HTTP %d containing %q, got %v", code, message, err)
	}
}

func TestRegionalLoadBalancer(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	const region = "europe-west1"
	const regional = "regions/" + region + "/"
	const scheme = "INTERNAL_MANAGED"

	networks := testValue[*compute.NetworksClient](t)(compute.NewNetworksRESTClient(ctx, e.opts...))
	defer networks.Close()
	wait(t)(networks.Insert(ctx, &computepb.InsertNetworkRequest{Project: project, NetworkResource: &computepb.Network{
		Name: proto.String("regional"), AutoCreateSubnetworks: proto.Bool(false),
	}}))
	subnets := testValue[*compute.SubnetworksClient](t)(compute.NewSubnetworksRESTClient(ctx, e.opts...))
	defer subnets.Close()
	network := "global/networks/regional"
	wait(t)(subnets.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: project, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String("frontend"), Network: proto.String(network), IpCidrRange: proto.String("10.10.0.0/24"),
	}}))

	negs := testValue[*compute.RegionNetworkEndpointGroupsClient](t)(compute.NewRegionNetworkEndpointGroupsRESTClient(ctx, e.opts...))
	defer negs.Close()
	wait(t)(negs.Insert(ctx, &computepb.InsertRegionNetworkEndpointGroupRequest{Project: project, Region: region, NetworkEndpointGroupResource: &computepb.NetworkEndpointGroup{
		Name: proto.String("api-neg"), CloudRun: &computepb.NetworkEndpointGroupCloudRun{Service: proto.String("api")},
	}}))

	health := testValue[*compute.HealthChecksClient](t)(compute.NewHealthChecksRESTClient(ctx, e.opts...))
	defer health.Close()
	wait(t)(health.Insert(ctx, &computepb.InsertHealthCheckRequest{Project: project, HealthCheckResource: &computepb.HealthCheck{
		Name: proto.String("health"), HttpHealthCheck: &computepb.HTTPHealthCheck{},
	}}))
	regionalHealth := testValue[*compute.RegionHealthChecksClient](t)(compute.NewRegionHealthChecksRESTClient(ctx, e.opts...))
	defer regionalHealth.Close()
	wait(t)(regionalHealth.Insert(ctx, &computepb.InsertRegionHealthCheckRequest{Project: project, Region: region, HealthCheckResource: &computepb.HealthCheck{
		Name: proto.String("health"), TcpHealthCheck: &computepb.TCPHealthCheck{},
	}}))
	wait(t)(regionalHealth.Patch(ctx, &computepb.PatchRegionHealthCheckRequest{Project: project, Region: region, HealthCheck: "health", HealthCheckResource: &computepb.HealthCheck{
		TcpHealthCheck: &computepb.TCPHealthCheck{Port: proto.Int32(8080)},
	}}))
	h := testValue[*computepb.HealthCheck](t)(regionalHealth.Get(ctx, &computepb.GetRegionHealthCheckRequest{Project: project, Region: region, HealthCheck: "health"}))
	if h.GetType() != "TCP" || h.GetTcpHealthCheck().GetPort() != 8080 || h.GetTimeoutSec() != 5 {
		t.Fatalf("regional health check = %v", h)
	}

	bss := testValue[*compute.RegionBackendServicesClient](t)(compute.NewRegionBackendServicesRESTClient(ctx, e.opts...))
	defer bss.Close()
	backend := &computepb.BackendService{
		Name: proto.String("api"), LoadBalancingScheme: proto.String(scheme),
		Backends:     []*computepb.Backend{{Group: proto.String(regional + "networkEndpointGroups/api-neg")}},
		HealthChecks: []string{regional + "healthChecks/health"},
	}
	backendRequest := &computepb.InsertRegionBackendServiceRequest{Project: project, Region: region, BackendServiceResource: backend}
	_, err := bss.Insert(ctx, backendRequest)
	assertHTTPError(t, err, http.StatusBadRequest, "must not have a health check")
	globalBackends := testValue[*compute.BackendServicesClient](t)(compute.NewBackendServicesRESTClient(ctx, e.opts...))
	defer globalBackends.Close()
	_, err = globalBackends.Insert(ctx, &computepb.InsertBackendServiceRequest{Project: project, BackendServiceResource: backend})
	assertHTTPError(t, err, http.StatusBadRequest, "must not have a health check")
	backend.HealthChecks = nil
	backend.CustomRequestHeaders = []string{"X-From-LB: regional"}
	wait(t)(bss.Insert(ctx, backendRequest))
	groupHealth := testValue[*computepb.BackendServiceGroupHealth](t)(bss.GetHealth(ctx, &computepb.GetHealthRegionBackendServiceRequest{
		Project: project, Region: region, BackendService: "api", ResourceGroupReferenceResource: &computepb.ResourceGroupReference{Group: backend.Backends[0].Group},
	}))
	if len(groupHealth.HealthStatus) != 0 {
		t.Fatalf("unexpected health status: %v", groupHealth)
	}

	maps := testValue[*compute.RegionUrlMapsClient](t)(compute.NewRegionUrlMapsRESTClient(ctx, e.opts...))
	defer maps.Close()
	wait(t)(maps.Insert(ctx, &computepb.InsertRegionUrlMapRequest{Project: project, Region: region, UrlMapResource: &computepb.UrlMap{
		Name: proto.String("web"), DefaultService: proto.String(regional + "backendServices/api"),
	}}))
	globalMaps := testValue[*compute.UrlMapsClient](t)(compute.NewUrlMapsRESTClient(ctx, e.opts...))
	defer globalMaps.Close()
	wait(t)(globalMaps.Insert(ctx, &computepb.InsertUrlMapRequest{Project: project, UrlMapResource: &computepb.UrlMap{
		Name: proto.String("web"), DefaultUrlRedirect: &computepb.HttpRedirectAction{HostRedirect: proto.String("example.com")},
	}}))

	certs := testValue[*compute.RegionSslCertificatesClient](t)(compute.NewRegionSslCertificatesRESTClient(ctx, e.opts...))
	defer certs.Close()
	wait(t)(certs.Insert(ctx, &computepb.InsertRegionSslCertificateRequest{Project: project, Region: region, SslCertificateResource: &computepb.SslCertificate{
		Name: proto.String("web"), Certificate: proto.String(testCertificate(t)), PrivateKey: proto.String("write-only"),
	}}))
	policies := testValue[*compute.RegionSslPoliciesClient](t)(compute.NewRegionSslPoliciesRESTClient(ctx, e.opts...))
	defer policies.Close()
	wait(t)(policies.Insert(ctx, &computepb.InsertRegionSslPolicyRequest{Project: project, Region: region, SslPolicyResource: &computepb.SslPolicy{
		Name: proto.String("web"), Profile: proto.String("CUSTOM"), MinTlsVersion: proto.String("TLS_1_2"),
		CustomFeatures: []string{"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256"},
	}}))
	wait(t)(policies.Patch(ctx, &computepb.PatchRegionSslPolicyRequest{Project: project, Region: region, SslPolicy: "web", SslPolicyResource: &computepb.SslPolicy{
		Profile: proto.String("MODERN"),
	}}))
	features := testValue[*computepb.SslPoliciesListAvailableFeaturesResponse](t)(policies.ListAvailableFeatures(ctx, &computepb.ListAvailableFeaturesRegionSslPoliciesRequest{Project: project, Region: region}))
	if len(features.GetFeatures()) != 15 {
		t.Fatalf("available features: %v", features)
	}

	proxies := testValue[*compute.RegionTargetHttpsProxiesClient](t)(compute.NewRegionTargetHttpsProxiesRESTClient(ctx, e.opts...))
	defer proxies.Close()
	proxy := &computepb.TargetHttpsProxy{
		Name: proto.String("web"), UrlMap: proto.String("global/urlMaps/web"),
		SslPolicy: proto.String(regional + "sslPolicies/web"), SslCertificates: []string{regional + "sslCertificates/web"},
	}
	proxyRequest := &computepb.InsertRegionTargetHttpsProxyRequest{Project: project, Region: region, TargetHttpsProxyResource: proxy}
	_, err = proxies.Insert(ctx, proxyRequest)
	assertHTTPError(t, err, http.StatusBadRequest, "urlMap")
	proxy.UrlMap = proto.String(regional + "urlMaps/web")
	wait(t)(proxies.Insert(ctx, proxyRequest))
	_, err = policies.Delete(ctx, &computepb.DeleteRegionSslPolicyRequest{Project: project, Region: region, SslPolicy: "web"})
	assertHTTPError(t, err, http.StatusBadRequest, "being used")

	rules := testValue[*compute.ForwardingRulesClient](t)(compute.NewForwardingRulesRESTClient(ctx, e.opts...))
	defer rules.Close()
	rule := &computepb.ForwardingRule{
		Name: proto.String("web"), Target: proto.String(regional + "targetHttpsProxies/web"),
		Network: proto.String(network), LoadBalancingScheme: proto.String(scheme), PortRange: proto.String("443"),
	}
	ruleRequest := &computepb.InsertForwardingRuleRequest{Project: project, Region: region, ForwardingRuleResource: rule}
	_, err = rules.Insert(ctx, ruleRequest)
	assertHTTPError(t, err, http.StatusBadRequest, "active proxy-only subnetwork")
	wait(t)(subnets.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: project, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String("proxy"), Network: proto.String(network), IpCidrRange: proto.String("10.20.0.0/24"),
		Purpose: proto.String("REGIONAL_MANAGED_PROXY"), Role: proto.String("ACTIVE"),
	}}))
	wait(t)(rules.Insert(ctx, ruleRequest))
	stored := testValue[*computepb.ForwardingRule](t)(rules.Get(ctx, &computepb.GetForwardingRuleRequest{Project: project, Region: region, ForwardingRule: "web"}))
	if stored.GetIPAddress() != "10.10.0.2" || stored.GetPortRange() != "443-443" || stored.GetSubnetwork() != selfLink(project, scopeOf(region), "subnetworks", "frontend") {
		t.Fatalf("forwarding rule = %v", stored)
	}

	lb := e.lbURL("web")
	for _, restart := range []bool{false, true} {
		if restart {
			e.close()
			e.open()
			if got := e.lbURL("web"); got != lb {
				t.Fatalf("listener moved after restart: %s to %s", lb, got)
			}
		}
		resp, body := get(t, lb+"/users?x=1", "example.com", nil)
		if resp.StatusCode != 200 || body != "run /my-project/europe-west1/api/users" {
			t.Fatalf("backend response: %d %q", resp.StatusCode, body)
		}
		r := <-e.backends.run
		if r.URL.RawQuery != "x=1" || r.Header.Get("X-From-LB") != "regional" || r.Header.Get("X-Forwarded-Proto") != "https" {
			t.Fatalf("backend request: %v %v", r.URL, r.Header)
		}
		summaries := testValue[[]Summary](t)(e.svc.Summaries(project))
		if len(summaries) != 1 || summaries[0].URLMap != "web" || summaries[0].Protocol != "HTTPS" {
			t.Fatalf("summaries: %v", summaries)
		}
	}
}

func testCertificate(t *testing.T) string {
	t.Helper()
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		DNSNames:     []string{"example.com"},
		NotBefore:    time.Unix(0, 0),
		NotAfter:     time.Unix(2_000_000_000, 0),
	}
	der := testValue[[]byte](t)(x509.CreateCertificate(rand.Reader, template, template, key.Public(), key))
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}
