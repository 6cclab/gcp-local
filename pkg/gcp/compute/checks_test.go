package compute

import (
	"slices"
	"testing"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestPrepareHealthCheck(t *testing.T) {
	for _, tt := range []struct {
		name     string
		check    *computepb.HealthCheck
		wantPort int32
	}{
		{"TCP", &computepb.HealthCheck{TcpHealthCheck: &computepb.TCPHealthCheck{}}, 80},
		{"SSL", &computepb.HealthCheck{SslHealthCheck: &computepb.SSLHealthCheck{}}, 443},
		{"HTTP", &computepb.HealthCheck{HttpHealthCheck: &computepb.HTTPHealthCheck{}}, 80},
		{"HTTPS", &computepb.HealthCheck{HttpsHealthCheck: &computepb.HTTPSHealthCheck{}}, 443},
		{"HTTP2", &computepb.HealthCheck{Http2HealthCheck: &computepb.HTTP2HealthCheck{}}, 443},
		{"GRPC", &computepb.HealthCheck{GrpcHealthCheck: &computepb.GRPCHealthCheck{Port: proto.Int32(50051)}}, 50051},
		{"GRPC_WITH_TLS", &computepb.HealthCheck{GrpcTlsHealthCheck: &computepb.GRPCTLSHealthCheck{Port: proto.Int32(50052)}}, 50052},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := tt.check
			if err := prepareHealthCheck(project, "global", h); err != nil {
				t.Fatal(err)
			}
			if h.GetType() != tt.name || h.GetTimeoutSec() != 5 || h.GetCheckIntervalSec() != 5 ||
				h.GetHealthyThreshold() != 2 || h.GetUnhealthyThreshold() != 2 {
				t.Fatalf("health check defaults: %v", h)
			}
			port := h.GetTcpHealthCheck().GetPort() + h.GetSslHealthCheck().GetPort() +
				h.GetHttpHealthCheck().GetPort() + h.GetHttpsHealthCheck().GetPort() + h.GetHttp2HealthCheck().GetPort() +
				h.GetGrpcHealthCheck().GetPort() + h.GetGrpcTlsHealthCheck().GetPort()
			if port != tt.wantPort {
				t.Fatalf("port = %d, want %d", port, tt.wantPort)
			}
		})
	}
	for _, tt := range []struct {
		name  string
		check *computepb.HealthCheck
	}{
		{"missing protocol", &computepb.HealthCheck{}},
		{"multiple protocols", &computepb.HealthCheck{TcpHealthCheck: &computepb.TCPHealthCheck{}, SslHealthCheck: &computepb.SSLHealthCheck{}}},
		{"type mismatch", &computepb.HealthCheck{Type: proto.String("HTTP"), TcpHealthCheck: &computepb.TCPHealthCheck{}}},
		{"timeout exceeds interval", &computepb.HealthCheck{TcpHealthCheck: &computepb.TCPHealthCheck{}, CheckIntervalSec: proto.Int32(4)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := prepareHealthCheck(project, "global", tt.check); status.Code(err) != codes.InvalidArgument {
				t.Fatalf("expected invalid argument, got %v", err)
			}
		})
	}
}

func TestPrepareSSLPolicy(t *testing.T) {
	const feature = "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256"
	for _, tt := range []struct {
		name   string
		policy *computepb.SslPolicy
		want   codes.Code
	}{
		{"defaults", &computepb.SslPolicy{EnabledFeatures: []string{"ignored"}}, codes.OK},
		{"custom", &computepb.SslPolicy{Profile: proto.String("CUSTOM"), CustomFeatures: []string{feature}}, codes.OK},
		{"custom without features", &computepb.SslPolicy{Profile: proto.String("CUSTOM")}, codes.InvalidArgument},
		{"features with predefined profile", &computepb.SslPolicy{CustomFeatures: []string{feature}}, codes.InvalidArgument},
		{"unknown feature", &computepb.SslPolicy{Profile: proto.String("CUSTOM"), CustomFeatures: []string{"unknown"}}, codes.InvalidArgument},
		{"unknown profile", &computepb.SslPolicy{Profile: proto.String("unknown")}, codes.InvalidArgument},
		{"unknown TLS version", &computepb.SslPolicy{MinTlsVersion: proto.String("unknown")}, codes.InvalidArgument},
		{"TLS 1.3 with MODERN", &computepb.SslPolicy{Profile: proto.String("MODERN"), MinTlsVersion: proto.String("TLS_1_3")}, codes.InvalidArgument},
		{"FIPS with TLS 1.0", &computepb.SslPolicy{Profile: proto.String("FIPS_202205")}, codes.InvalidArgument},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := tt.policy
			if err := prepareSSLPolicy(project, "global", p); status.Code(err) != tt.want {
				t.Fatalf("want %s, got %v", tt.want, err)
			}
			switch tt.name {
			case "defaults":
				if p.GetProfile() != "COMPATIBLE" || p.GetMinTlsVersion() != "TLS_1_0" || len(p.EnabledFeatures) != 15 {
					t.Fatalf("default policy: %v", p)
				}
			case "custom":
				if !slices.Equal(p.EnabledFeatures, []string{feature}) {
					t.Fatalf("custom features: %v", p.EnabledFeatures)
				}
			}
		})
	}
}

func TestSSLProfileFeatures(t *testing.T) {
	for _, tt := range []struct {
		profile, minimum string
		count            int
		first, last      string
	}{
		{"COMPATIBLE", "TLS_1_0", 15, "TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256", "TLS_RSA_WITH_3DES_EDE_CBC_SHA"},
		{"COMPATIBLE", "TLS_1_2", 15, "TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256", "TLS_RSA_WITH_3DES_EDE_CBC_SHA"},
		{"MODERN", "TLS_1_1", 10, "TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256", "TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA"},
		{"RESTRICTED", "TLS_1_2", 6, "TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256", "TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384"},
		{"RESTRICTED", "TLS_1_3", 6, "TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256", "TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384"},
		{"FIPS_202205", "TLS_1_2", 4, "TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256", "TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384"},
	} {
		t.Run(tt.profile+"/"+tt.minimum, func(t *testing.T) {
			got := sslProfileFeatures(tt.profile)
			if len(got) != tt.count || got[0] != tt.first || got[len(got)-1] != tt.last {
				t.Fatalf("features: %v", got)
			}
		})
	}
}

func TestPrepareRegionalCert(t *testing.T) {
	cert, key := testCertificatePair(t)
	for _, tt := range []struct {
		name string
		cert *computepb.SslCertificate
		want codes.Code
	}{
		{"self-managed", &computepb.SslCertificate{Certificate: proto.String(cert), PrivateKey: proto.String(key)}, codes.OK},
		{"managed block", &computepb.SslCertificate{Managed: &computepb.SslCertificateManagedSslCertificate{}}, codes.InvalidArgument},
		{"managed type", &computepb.SslCertificate{Type: proto.String("MANAGED")}, codes.InvalidArgument},
		{"invalid PEM", &computepb.SslCertificate{Certificate: proto.String("invalid")}, codes.InvalidArgument},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := prepareCert(project, "regions/europe-west1", tt.cert); status.Code(err) != tt.want {
				t.Fatalf("want %s, got %v", tt.want, err)
			}
			if tt.want == codes.OK && (tt.cert.GetType() != "SELF_MANAGED" || tt.cert.GetPrivateKey() != key || tt.cert.GetExpireTime() == "") {
				t.Fatalf("certificate defaults: %v", tt.cert)
			}
		})
	}
}

func TestPrepareRegionalBackendService(t *testing.T) {
	const scope = "regions/europe-west1"
	regionalNEG := selfLink(project, scope, "networkEndpointGroups", "neg")
	for _, tt := range []struct {
		name, loadBalancingScheme, group string
		healthChecks                     []string
		want                             codes.Code
	}{
		{"internal managed", "INTERNAL_MANAGED", regionalNEG, nil, codes.OK},
		{"external managed", "EXTERNAL_MANAGED", regionalNEG, nil, codes.OK},
		{"passthrough", "INTERNAL", regionalNEG, nil, codes.OK},
		{"other region", "INTERNAL_MANAGED", selfLink(project, "regions/us-central1", "networkEndpointGroups", "neg"), nil, codes.InvalidArgument},
		{"instance group", "INTERNAL_MANAGED", selfLink(project, scope, "instanceGroups", "group"), nil, codes.OK},
		{"health check", "INTERNAL_MANAGED", regionalNEG, []string{"global/healthChecks/check"}, codes.OK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := &computepb.BackendService{
				LoadBalancingScheme: proto.String(tt.loadBalancingScheme),
				Backends:            []*computepb.Backend{{Group: proto.String(tt.group)}},
				HealthChecks:        tt.healthChecks,
			}
			svc, err := Open(t.TempDir(), Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Close()
			if err := svc.prepareBackendService(project, scope, b); status.Code(err) != tt.want {
				t.Fatalf("want %s, got %v", tt.want, err)
			}
			if tt.want == codes.OK && (b.GetProtocol() != "HTTP" || b.GetTimeoutSec() != 30 || b.GetSessionAffinity() != "NONE") {
				t.Fatalf("backend defaults: %v", b)
			}
		})
	}
}

func TestPrepareHTTPSProxyReferences(t *testing.T) {
	const scope = "regions/europe-west1"
	for _, tt := range []struct {
		name, scope, mapScope, certScope, policyScope string
		want                                          codes.Code
	}{
		{"regional", scope, scope, scope, scope, codes.OK},
		{"global", "global", "global", "global", "global", codes.OK},
		{"global map", scope, "global", scope, scope, codes.InvalidArgument},
		{"global certificate", scope, scope, "global", scope, codes.InvalidArgument},
		{"global policy", scope, scope, scope, "global", codes.InvalidArgument},
		{"regional policy on global proxy", "global", "global", "global", scope, codes.InvalidArgument},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := &computepb.TargetHttpsProxy{
				UrlMap:          proto.String(selfLink(project, tt.mapScope, "urlMaps", "map")),
				SslCertificates: []string{selfLink(project, tt.certScope, "sslCertificates", "cert")},
				SslPolicy:       proto.String(selfLink(project, tt.policyScope, "sslPolicies", "policy")),
			}
			if err := prepareHTTPSProxy(project, tt.scope, p); status.Code(err) != tt.want {
				t.Fatalf("want %s, got %v", tt.want, err)
			}
			if tt.want == codes.OK && (p.GetQuicOverride() != "NONE" || p.GetTlsEarlyData() != "DISABLED") {
				t.Fatalf("proxy defaults: %v", p)
			}
		})
	}
}

func TestPrepareHTTPSProxyCertificateManagerCertificates(t *testing.T) {
	const scope = "regions/us-central1"
	for _, tt := range []struct {
		name, cert string
		want       codes.Code
	}{
		{"prefixed, same region", "//certificatemanager.googleapis.com/projects/" + project + "/locations/us-central1/certificates/cert", codes.OK},
		{"bare, same region", "projects/" + project + "/locations/us-central1/certificates/cert", codes.OK},
		{"other region", "//certificatemanager.googleapis.com/projects/" + project + "/locations/europe-west1/certificates/cert", codes.InvalidArgument},
		{"global", "//certificatemanager.googleapis.com/projects/" + project + "/locations/global/certificates/cert", codes.InvalidArgument},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := &computepb.TargetHttpsProxy{
				UrlMap:          proto.String(selfLink(project, scope, "urlMaps", "map")),
				SslCertificates: []string{tt.cert},
			}
			if err := prepareHTTPSProxy(project, scope, p); status.Code(err) != tt.want {
				t.Fatalf("want %s, got %v", tt.want, err)
			}
		})
	}
}

func TestPrepareRegionalForwardingRule(t *testing.T) {
	const region = "europe-west1"
	scope := scopeOf(region)
	network := selfLink(project, "global", "networks", "web")
	frontend := selfLink(project, scope, "subnetworks", "frontend")
	target := selfLink(project, scope, "targetHttpsProxies", "web")
	s := testValue[*Service](t)(Open(t.TempDir(), Options{}))
	t.Cleanup(func() { s.Close() })
	testValue[*computepb.Operation](t)(s.networks.insert(project, "", &computepb.Network{Name: proto.String("web")}))
	for _, subnet := range []*computepb.Subnetwork{
		{Name: proto.String("frontend"), Network: &network, IpCidrRange: proto.String("10.0.0.0/24")},
		{Name: proto.String("proxy"), Network: &network, IpCidrRange: proto.String("10.1.0.0/24"), Purpose: proto.String("REGIONAL_MANAGED_PROXY"), Role: proto.String("ACTIVE")},
	} {
		testValue[*computepb.Operation](t)(s.subnets.insert(project, region, subnet))
	}
	testValue[*computepb.Operation](t)(s.regionAddrs.insert(project, region, &computepb.Address{
		Name: proto.String("vip"), AddressType: proto.String("INTERNAL"), Subnetwork: &frontend,
	}))
	for _, tt := range []struct {
		name, network, target, ip, wantIP string
		want                              codes.Code
	}{
		{"ephemeral IP", network, target, "", "10.0.0.3", codes.OK},
		{"reserved IP", network, target, selfLink(project, scope, "addresses", "vip"), "10.0.0.2", codes.OK},
		{"missing network", "", target, "", "", codes.InvalidArgument},
		{"global target", network, selfLink(project, "global", "targetHttpsProxies", "web"), "", "", codes.InvalidArgument},
		{"IP outside frontend subnet", network, target, "10.1.0.2", "", codes.InvalidArgument},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &computepb.ForwardingRule{
				Network: proto.String(tt.network), Target: proto.String(tt.target),
				LoadBalancingScheme: proto.String("INTERNAL_MANAGED"), IPAddress: proto.String(tt.ip),
			}
			s.mu.Lock()
			err := s.prepareRule(project, scope, r)
			s.mu.Unlock()
			if status.Code(err) != tt.want {
				t.Fatalf("want %s, got %v", tt.want, err)
			}
			if tt.want == codes.OK && (r.GetIPAddress() != tt.wantIP || r.GetSubnetwork() != frontend ||
				r.GetPortRange() != "443-443" || r.GetIPProtocol() != "TCP") {
				t.Fatalf("forwarding rule defaults: %v", r)
			}
		})
	}
}
