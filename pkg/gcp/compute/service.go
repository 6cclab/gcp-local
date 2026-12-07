// Package compute emulates Compute Engine VMs, VPC networking, and HTTP
// load balancers. Forwarding rules route requests on local ports to Cloud
// Run services, functions and Cloud Storage buckets.
package compute

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/pem"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/6cclab/stackyard/pkg/gcp/certmanager"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/oidc"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
)

const migrationKey = "compute"

// migrations is the Compute schema. Append new steps; never edit old ones.
var migrations = []string{`
CREATE TABLE compute_resources (
	collection TEXT NOT NULL,
	scope      TEXT NOT NULL,
	name       TEXT NOT NULL,
	spec       TEXT NOT NULL,
	PRIMARY KEY (collection, scope, name)
);
CREATE TABLE compute_operations (
	scope   TEXT NOT NULL,
	name    TEXT NOT NULL,
	spec    TEXT NOT NULL,
	created INTEGER NOT NULL,
	PRIMARY KEY (scope, name)
);
CREATE TABLE compute_ports (
	forwarding_rule TEXT PRIMARY KEY,
	port            INTEGER NOT NULL
);
`, vmSchema, negEndpointsMigration, lbPolicyMigration, sharedVPCMigration}

// Backends are the gcp-local services a load balancer sends requests to.
// Each serves its resources at /{project}/{region}/{name}/..., and Cloud
// Storage at /{bucket}/{object}. A nil one isn't running.
type Backends struct {
	Run, Functions, Storage http.Handler
	// Website reads a bucket's website settings (main page, 404 page).
	Website func(bucket string) (mainPage, notFound string, err error)
}

// Options wires the service to the rest of gcp-local.
type Options struct {
	FirewallAncestors func(resource string) []string
	HierarchyExists   func(resource string) bool
	Identity          *oidc.Signer
	Metrics           gcplocal.MetricRecorder
	VM                VMOptions
	Backends          Backends
	// ListenHost is the interface load balancer ports listen on.
	ListenHost string
	// PortBase is the first port load balancers take; 0 means any free port.
	PortBase int
	// Now is the clock; nil means time.Now.
	Now            func() time.Time
	Random         func(int) int
	Sleep          func(context.Context, time.Duration) error
	CertificateMap func(link, host string) ([]certmanager.TLSMaterial, error)
}

// Service serves the Compute API and manages VM containers and load balancers.
type Service struct {
	securityPolicies collection[*computepb.SecurityPolicy]
	targetPools      collection[*computepb.TargetPool]
	grpcProxies      collection[*computepb.TargetGrpcProxy]
	sslProxies       collection[*computepb.TargetSslProxy]
	tcpProxies       collection[*computepb.TargetTcpProxy]
	opts             Options
	stateDir         string
	vm               vmState
	seq              atomic.Uint64
	certMu           sync.Mutex
	managedCerts     map[string]*tls.Certificate
	traffic          lbTraffic

	mu                   sync.Mutex
	dbs                  map[string]*sql.DB
	hierarchicalFirewall *sql.DB

	ruleMu    sync.Mutex // serializes rule creation and deletion with listener changes
	lbMu      sync.Mutex
	listeners map[string]*listener // by forwarding rule self link

	addresses    collection[*computepb.Address]
	rules        collection[*computepb.ForwardingRule]
	httpProxies  collection[*computepb.TargetHttpProxy]
	tlsProxies   collection[*computepb.TargetHttpsProxy]
	urlMaps      collection[*computepb.UrlMap]
	backends     collection[*computepb.BackendService]
	buckets      collection[*computepb.BackendBucket]
	negs         collection[*computepb.NetworkEndpointGroup]
	certs        collection[*computepb.SslCertificate]
	healthChecks collection[*computepb.HealthCheck]
	sslPolicies  collection[*computepb.SslPolicy]

	networks    collection[*computepb.Network]
	subnets     collection[*computepb.Subnetwork]
	firewalls   collection[*computepb.Firewall]
	routers     collection[*computepb.Router]
	routes      collection[*computepb.Route]
	regionAddrs collection[*computepb.Address]
}

// Open opens the service and starts the load balancers stored in stateDir.
func Open(stateDir string, opts Options) (*Service, error) {
	if opts.Random == nil {
		opts.Random = rand.IntN
	}
	if opts.Sleep == nil {
		opts.Sleep = sleepRequest
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.ListenHost == "" {
		opts.ListenHost = "127.0.0.1"
	}
	s := &Service{opts: opts, stateDir: stateDir, dbs: map[string]*sql.DB{}, listeners: map[string]*listener{}, managedCerts: map[string]*tls.Certificate{}}
	s.addresses = collection[*computepb.Address]{s, "addresses", "compute#address", "address", func() *computepb.Address { return &computepb.Address{} }, prepareAddress}
	s.rules = collection[*computepb.ForwardingRule]{s, "forwardingRules", "compute#forwardingRule", "forwarding rule", func() *computepb.ForwardingRule { return &computepb.ForwardingRule{} }, s.prepareRule}
	s.httpProxies = collection[*computepb.TargetHttpProxy]{s, "targetHttpProxies", "compute#targetHttpProxy", "target HTTP proxy", func() *computepb.TargetHttpProxy { return &computepb.TargetHttpProxy{} }, prepareHTTPProxy}
	s.tlsProxies = collection[*computepb.TargetHttpsProxy]{s, "targetHttpsProxies", "compute#targetHttpsProxy", "target HTTPS proxy", func() *computepb.TargetHttpsProxy { return &computepb.TargetHttpsProxy{} }, prepareHTTPSProxy}
	s.urlMaps = collection[*computepb.UrlMap]{s, "urlMaps", "compute#urlMap", "URL map", func() *computepb.UrlMap { return &computepb.UrlMap{} }, prepareURLMap}
	s.backends = collection[*computepb.BackendService]{s, "backendServices", "compute#backendService", "backend service", func() *computepb.BackendService { return &computepb.BackendService{} }, s.prepareBackendService}
	s.buckets = collection[*computepb.BackendBucket]{s, "backendBuckets", "compute#backendBucket", "backend bucket", func() *computepb.BackendBucket { return &computepb.BackendBucket{} }, prepareBackendBucket}
	s.tcpProxies = collection[*computepb.TargetTcpProxy]{s, "targetTcpProxies", "compute#targetTcpProxy", "TargetTcpProxy", func() *computepb.TargetTcpProxy { return &computepb.TargetTcpProxy{} }, prepareTCPProxy}
	s.sslProxies = collection[*computepb.TargetSslProxy]{s, "targetSslProxies", "compute#targetSslProxy", "TargetSslProxy", func() *computepb.TargetSslProxy { return &computepb.TargetSslProxy{} }, prepareSSLProxy}
	s.grpcProxies = collection[*computepb.TargetGrpcProxy]{s, "targetGrpcProxies", "compute#targetGrpcProxy", "TargetGrpcProxy", func() *computepb.TargetGrpcProxy { return &computepb.TargetGrpcProxy{} }, prepareGRPCProxy}
	s.targetPools = collection[*computepb.TargetPool]{s, "targetPools", "compute#targetPool", "TargetPool", func() *computepb.TargetPool { return &computepb.TargetPool{} }, preparePool}
	s.securityPolicies = collection[*computepb.SecurityPolicy]{s, "securityPolicies", "compute#securityPolicy", "SecurityPolicy", func() *computepb.SecurityPolicy { return &computepb.SecurityPolicy{} }, prepareArmor}
	s.negs = collection[*computepb.NetworkEndpointGroup]{s, "networkEndpointGroups", "compute#networkEndpointGroup", "network endpoint group", func() *computepb.NetworkEndpointGroup { return &computepb.NetworkEndpointGroup{} }, prepareNEG}
	s.certs = collection[*computepb.SslCertificate]{s, "sslCertificates", "compute#sslCertificate", "SSL certificate", func() *computepb.SslCertificate { return &computepb.SslCertificate{} }, prepareCert}
	s.healthChecks = collection[*computepb.HealthCheck]{s, "healthChecks", "compute#healthCheck", "health check", func() *computepb.HealthCheck { return &computepb.HealthCheck{} }, prepareHealthCheck}
	s.sslPolicies = collection[*computepb.SslPolicy]{s, "sslPolicies", "compute#sslPolicy", "SSL policy", func() *computepb.SslPolicy { return &computepb.SslPolicy{} }, prepareSSLPolicy}

	s.networks = collection[*computepb.Network]{s, "networks", "compute#network", "network", func() *computepb.Network { return &computepb.Network{} }, prepareNetwork}
	s.subnets = collection[*computepb.Subnetwork]{s, "subnetworks", "compute#subnetwork", "subnetwork", func() *computepb.Subnetwork { return &computepb.Subnetwork{} }, s.prepareSubnetLocked}
	s.firewalls = collection[*computepb.Firewall]{s, "firewalls", "compute#firewall", "firewall", func() *computepb.Firewall { return &computepb.Firewall{} }, prepareFirewall}
	s.routers = collection[*computepb.Router]{s, "routers", "compute#router", "router", func() *computepb.Router { return &computepb.Router{} }, prepareRouter}
	s.routes = collection[*computepb.Route]{s, "routes", "compute#route", "route", func() *computepb.Route { return &computepb.Route{} }, prepareRoute}
	s.regionAddrs = collection[*computepb.Address]{s, "addresses", "compute#address", "address", func() *computepb.Address { return &computepb.Address{} }, s.prepareRegionalAddress}

	s.initVMs()
	projects, err := gcplocal.ListProjects(stateDir)
	if err != nil {
		return nil, err
	}
	for _, p := range projects {
		s.vm.projects[p] = true
		rules, err := s.rules.listAll(p)
		if err != nil {
			s.Close()
			return nil, fmt.Errorf("load Compute state for %s: %w", p, err)
		}
		for _, r := range rules {
			if err := s.openListener(p, r); err != nil {
				s.Close()
				return nil, err
			}
		}
	}
	return s, nil
}

// Close stops the load balancers and closes the databases.
func (s *Service) Close() error {
	s.traffic.tickMu.Lock()
	defer s.traffic.tickMu.Unlock()
	s.closeVMs()
	s.lbMu.Lock()
	for _, l := range s.listeners {
		l.stop()
	}
	s.listeners = map[string]*listener{}
	s.lbMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	if s.hierarchicalFirewall != nil {
		errs = append(errs, s.hierarchicalFirewall.Close())
		s.hierarchicalFirewall = nil
	}
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	s.dbs = map[string]*sql.DB{}
	return errors.Join(errs...)
}

// db returns a project's database. Callers hold s.mu.
func (s *Service) db(project string) (*sql.DB, error) {
	if db, ok := s.dbs[project]; ok {
		return db, nil
	}
	db, err := gcplocal.OpenProjectDB(s.stateDir, project)
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, migrationKey, migrations); err != nil {
		db.Close()
		return nil, err
	}
	s.dbs[project] = db
	return db, nil
}

// Handler serves the Compute REST API.
func (s *Service) Handler() (http.Handler, error) {
	r := &rest.Handler{}
	sds := computepb.File_google_cloud_compute_v1_compute_proto.Services()
	for name, impl := range map[string]any{
		"HealthChecks": &healthChecks{s: s}, "RegionHealthChecks": &regionHealthChecks{s: s},
		"SslPolicies": &sslPolicies{s: s}, "RegionSslPolicies": &regionSslPolicies{s: s},
		"RegionSslCertificates": &regionSSLCertificates{s: s}, "RegionBackendServices": &regionBackendServices{s: s},
		"RegionUrlMaps": &regionURLMaps{s: s}, "RegionTargetHttpProxies": &regionHTTPProxies{s: s},
		"RegionTargetHttpsProxies": &regionHTTPSProxies{s: s}, "ForwardingRules": &regionalRules{s: s},
		"GlobalAddresses": &globalAddresses{s: s}, "GlobalForwardingRules": &globalRules{s: s},
		"TargetHttpProxies": &httpProxies{s: s}, "TargetHttpsProxies": &httpsProxies{s: s},
		"UrlMaps": &urlMaps{s: s}, "BackendServices": &backendServices{s: s}, "BackendBuckets": &backendBuckets{s: s},
		"NetworkEndpointGroups": &zonalNEGs{s: s}, "RegionNetworkEndpointGroups": &regionNEGs{s: s}, "SslCertificates": &sslCertificates{s: s},
		"GlobalOperations": &globalOperations{s: s}, "RegionOperations": &regionOperations{s: s},
		"Networks": &networks{s: s}, "Subnetworks": &subnetworks{s: s}, "Firewalls": &firewalls{s: s},
		"Routers": &routers{s: s}, "Routes": &routes{s: s}, "Addresses": &addresses{s: s},
		"Regions": regions{}, "Zones": zones{}, "Projects": projects{s: s},
	} {
		sd := sds.ByName(protoreflect.Name(name))
		// The literal features endpoint must match before Get's policy-name parameter.
		if method := sd.Methods().ByName("ListAvailableFeatures"); method != nil {
			rule := proto.GetExtension(method.Options().(*descriptorpb.MethodOptions), annotations.E_Http).(*annotations.HttpRule)
			if err := r.AddRule(method, rule, impl); err != nil {
				return nil, err
			}
		}
		if err := r.Register(sd, impl); err != nil {
			return nil, err
		}
	}
	if err := s.registerLoadBalancing(r); err != nil {
		return nil, err
	}
	if err := s.registerNetworking(r); err != nil {
		return nil, err
	}
	if err := s.registerVMs(r); err != nil {
		return nil, err
	}
	lb := s.lbCompatibilityHandler(r)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/_gcp-local/load-balancers" {
			s.serveLoadBalancers(w, req)
			return
		}
		lb.ServeHTTP(w, req)
	}), nil
}

// ---- Defaults and checks, per kind ----

// External addresses default to loopback because load balancers run locally.
const localIP = "127.0.0.1"

func prepareAddress(project, _ string, a *computepb.Address) error {
	if a.GetPurpose() == "VPC_PEERING" || a.GetPurpose() == "PRIVATE_SERVICE_CONNECT" {
		def(&a.AddressType, "INTERNAL")
		if a.Address == nil {
			a.Address = proto.String(peeringRange(project, a.GetName(), a.GetPrefixLength()))
		}
	}
	if a.Address == nil {
		a.Address = proto.String(localIP)
	}
	def(&a.AddressType, "EXTERNAL")
	def(&a.NetworkTier, "PREMIUM")
	def(&a.IpVersion, "IPV4")
	def(&a.Status, "RESERVED")
	a.LabelFingerprint = proto.String(fingerprint(&computepb.Address{Labels: a.Labels}))
	return nil
}

// def sets *field to v when it's unset.
func def(field **string, v string) {
	if *field == nil || **field == "" {
		*field = proto.String(v)
	}
}

func (s *Service) prepareRule(project, scope string, r *computepb.ForwardingRule) error {
	if isPSCRule(r) {
		return s.preparePSCRuleLocked(project, scope, r)
	}
	if (r.GetTarget() == "") == (r.GetBackendService() == "") {
		return status.Error(codes.InvalidArgument, "Specify exactly one forwarding rule target or backend service.")
	}
	def(&r.IPProtocol, "TCP")
	def(&r.LoadBalancingScheme, "EXTERNAL")
	def(&r.NetworkTier, "PREMIUM")
	t, _ := parseRef(r.GetTarget())
	switch t.Collection {
	case "targetVpnGateways":
		if scope == "global" || t.Scope != scope || r.GetLoadBalancingScheme() != "EXTERNAL" {
			return status.Error(codes.InvalidArgument, "A classic VPN forwarding rule needs a regional target VPN gateway and an external address.")
		}
		if r.GetIPProtocol() != "UDP" && r.GetIPProtocol() != "ESP" && r.GetIPProtocol() != "AH" {
			return status.Error(codes.InvalidArgument, "A VPN forwarding rule must use UDP, ESP, or AH.")
		}

	case "targetHttpProxies", "targetHttpsProxies", "targetTcpProxies", "targetSslProxies", "targetGrpcProxies", "targetPools":
		if err := requireScopedRef(r.GetTarget(), t.Collection, scope, "target"); err != nil {
			return err
		}
	case "":
		if scope == "global" || requireScopedRef(r.GetBackendService(), "backendServices", scope, "backendService") != nil {
			return status.Error(codes.InvalidArgument, "Use a backend service in the forwarding rule's region.")
		}
	default:
		return status.Error(codes.InvalidArgument, "Unsupported forwarding rule target.")
	}
	internal := r.GetLoadBalancingScheme() == "INTERNAL_MANAGED" || r.GetLoadBalancingScheme() == "INTERNAL"
	if r.GetPortRange() == "" && len(r.GetPorts()) == 0 && !r.GetAllPorts() && t.Collection != "targetVpnGateways" {
		r.PortRange = proto.String("80-80")
		if t, _ := parseRef(r.GetTarget()); t.Collection == "targetHttpsProxies" {
			r.PortRange = proto.String("443-443")
		}
	} else if r.GetPortRange() != "" && !strings.Contains(r.GetPortRange(), "-") {
		r.PortRange = proto.String(r.GetPortRange() + "-" + r.GetPortRange())
	}
	// An address resource's IP, or an IP.
	switch ip := r.GetIPAddress(); {
	case ip == "" && (scope == "global" || !internal):
		r.IPAddress = proto.String(localIP)
	case strings.Contains(ip, "/"):
		a, ok := parseRef(canonical(project, ip))
		if !ok || a.Collection != "addresses" {
			return status.Errorf(codes.InvalidArgument, "Invalid value for field 'resource.IPAddress': %q.", ip)
		}
		db, err := s.db(a.Project)
		if err != nil {
			return err
		}
		addr, found, err := s.addresses.load(db, a.Scope, a.Name)
		if err != nil {
			return err
		}
		if !found {
			return notFound(a.Project, a.Scope, "addresses", a.Name)
		}
		wantAddressType := "EXTERNAL"
		if internal {
			wantAddressType = "INTERNAL"
		}
		if scope != "global" && (a.Scope != scope || addr.GetAddressType() != wantAddressType) {
			return status.Error(codes.InvalidArgument, "Use an address in the forwarding rule's region with an address type that matches its load balancing scheme.")
		}
		if scope != "global" && internal {
			if r.GetSubnetwork() == "" {
				r.Subnetwork = addr.Subnetwork
			} else if addr.GetSubnetwork() != "" && addr.GetSubnetwork() != r.GetSubnetwork() {
				return status.Error(codes.InvalidArgument, "The internal address must belong to the forwarding rule's subnetwork.")
			}
		}
		r.IPAddress = proto.String(addr.GetAddress())
	}
	if scope != "global" && (internal || r.GetLoadBalancingScheme() == "EXTERNAL_MANAGED") {
		if err := s.prepareRegionalFrontendLocked(project, scope, r, internal); err != nil {
			return err
		}
	}
	r.LabelFingerprint = proto.String(fingerprint(&computepb.ForwardingRule{Labels: r.Labels}))
	return nil
}

func prepareHTTPProxy(_, scope string, p *computepb.TargetHttpProxy) error {
	if p.GetUrlMap() == "" {
		return status.Error(codes.InvalidArgument, "The target HTTP proxy needs a URL map.")
	}
	if scope != "global" {
		return requireScopedRef(p.GetUrlMap(), "urlMaps", scope, "urlMap")
	}
	return nil
}

// certificateManagerLocation returns the location of a Certificate Manager
// certificate reference, which a regional HTTPS proxy accepts in sslCertificates
// in either form: //certificatemanager.googleapis.com/projects/P/locations/L/certificates/C
// or projects/P/locations/L/certificates/C.
func certificateManagerLocation(ref string) (string, bool) {
	p := strings.Split(strings.TrimPrefix(ref, "//certificatemanager.googleapis.com/"), "/")
	if len(p) == 6 && p[0] == "projects" && p[2] == "locations" && p[4] == "certificates" {
		return p[3], true
	}
	return "", false
}

func prepareHTTPSProxy(_, scope string, p *computepb.TargetHttpsProxy) error {
	if p.GetUrlMap() == "" {
		return status.Error(codes.InvalidArgument, "The target HTTPS proxy needs a URL map.")
	}
	if scope != "global" {
		if err := requireScopedRef(p.GetUrlMap(), "urlMaps", scope, "urlMap"); err != nil {
			return err
		}
		for _, cert := range p.SslCertificates {
			if location, ok := certificateManagerLocation(cert); ok {
				if "regions/"+location != scope {
					return status.Errorf(codes.InvalidArgument, "Invalid value for field 'resource.sslCertificates': %q. It must name a resource that's in %s, like the one referring to it.", cert, strings.TrimPrefix(scope, "regions/"))
				}
				continue
			}
			if err := requireScopedRef(cert, "sslCertificates", scope, "sslCertificates"); err != nil {
				return err
			}
		}
	}
	if p.GetSslPolicy() != "" {
		if err := requireScopedRef(p.GetSslPolicy(), "sslPolicies", scope, "sslPolicy"); err != nil {
			return err
		}
	}
	def(&p.QuicOverride, "NONE")
	def(&p.TlsEarlyData, "DISABLED")
	return nil
}

func prepareURLMap(_, scope string, m *computepb.UrlMap) error {
	if m.GetDefaultService() == "" && m.DefaultUrlRedirect == nil && m.DefaultRouteAction.GetWeightedBackendServices() == nil {
		return status.Error(codes.InvalidArgument, "The URL map needs a default service or a default redirect.")
	}
	if scope != "global" {
		var err error
		walkRefs(m.ProtoReflect(), func(get func() string, _ func(string)) {
			if r, ok := parseRef(get()); err == nil && ok && (r.Collection == "backendServices" || r.Collection == "backendBuckets") && r.Scope != scope {
				err = status.Errorf(codes.InvalidArgument, "Use a backend in %s for the regional URL map: %q.", scope, get())
			}
		})
		if err != nil {
			return err
		}
	}
	matchers := map[string]bool{}
	for _, pm := range m.PathMatchers {
		matchers[pm.GetName()] = true
		for _, pr := range pm.PathRules {
			for _, p := range pr.Paths {
				if !strings.HasPrefix(p, "/") || strings.Contains(strings.TrimSuffix(p, "*"), "*") || strings.HasSuffix(p, "*") && !strings.HasSuffix(p, "/*") {
					return status.Errorf(codes.InvalidArgument, "Invalid path %q in path matcher %s: paths start with / and can end with /*.", p, pm.GetName())
				}
			}
		}
		for _, rr := range pm.RouteRules {
			for _, mr := range rr.MatchRules {
				if mr.RegexMatch != nil {
					if _, err := regexp.Compile(mr.GetRegexMatch()); err != nil {
						return status.Errorf(codes.InvalidArgument, "Invalid regex_match %q: %v.", mr.GetRegexMatch(), err)
					}
				}
				rewrite := rr.GetRouteAction().GetUrlRewrite().GetPathTemplateRewrite()
				if mr.PathTemplateMatch != nil {
					if scope != "global" {
						return status.Error(codes.Unimplemented, "Path template matches are supported on global URL maps.")
					}
					re, err := pathTemplate(mr.GetPathTemplateMatch())
					if err == nil {
						err = validateTemplateRewrite(re, rewrite)
					}
					if err != nil {
						return status.Error(codes.InvalidArgument, err.Error())
					}
				} else if rewrite != "" {
					return status.Error(codes.InvalidArgument, "A path template rewrite requires a path template match.")
				}
			}
		}
	}
	for _, hr := range m.HostRules {
		if !matchers[hr.GetPathMatcher()] {
			return status.Errorf(codes.InvalidArgument, "Host rule %v names path matcher %q, which the URL map doesn't have.", hr.Hosts, hr.GetPathMatcher())
		}
	}
	return nil
}

func (s *Service) prepareBackendService(project, scope string, b *computepb.BackendService) error {
	def(&b.Protocol, "HTTP")
	def(&b.PortName, "http")
	def(&b.LoadBalancingScheme, "EXTERNAL")
	def(&b.SessionAffinity, "NONE")
	if b.TimeoutSec == nil {
		b.TimeoutSec = proto.Int32(30)
	}
	if b.ConnectionDraining == nil {
		b.ConnectionDraining = &computepb.ConnectionDraining{DrainingTimeoutSec: proto.Int32(0)}
	}
	if iap := b.GetIap(); iap.GetOauth2ClientSecret() != "" {
		digest := sha256.Sum256([]byte(iap.GetOauth2ClientSecret()))
		iap.Oauth2ClientSecretSha256 = proto.String(fmt.Sprintf("%x", digest))
		iap.Oauth2ClientSecret = nil
	}

	for _, be := range b.Backends {
		g, ok := parseRef(be.GetGroup())
		if !ok || (g.Collection != "networkEndpointGroups" && g.Collection != "instanceGroups") {
			return status.Error(codes.InvalidArgument, "A backend must reference an instance group or network endpoint group.")
		}
		if scope != "global" && (g.Project != project || (g.Scope != scope && !strings.HasPrefix(g.Scope, "zones/"+strings.TrimPrefix(scope, "regions/")+"-"))) {
			return status.Error(codes.InvalidArgument, "Use a backend group in the same project and region.")
		}
		if g.Collection == "networkEndpointGroups" && len(b.HealthChecks) != 0 {
			db, err := s.db(g.Project)
			if err != nil {
				return err
			}
			neg, found, err := s.negs.load(db, g.Scope, g.Name)
			if err != nil {
				return err
			}
			if found && neg.GetNetworkEndpointType() == "SERVERLESS" {
				return status.Error(codes.InvalidArgument, "Backend services with serverless NEG backends must not have a health check.")
			}
		}
		def(&be.BalancingMode, "UTILIZATION")
		if be.CapacityScaler == nil && !(scope != "global" && (b.GetLoadBalancingScheme() == "INTERNAL" || b.GetLoadBalancingScheme() == "EXTERNAL")) {
			be.CapacityScaler = proto.Float32(1)
		}
	}
	return nil
}

func prepareBackendBucket(_, _ string, b *computepb.BackendBucket) error {
	if b.GetBucketName() == "" {
		return status.Error(codes.InvalidArgument, "The backend bucket needs a bucket_name.")
	}
	return nil
}

func prepareNEG(_, scope string, n *computepb.NetworkEndpointGroup) error {
	if strings.HasPrefix(scope, "zones/") {
		def(&n.NetworkEndpointType, "GCE_VM_IP_PORT")
	}
	if (strings.HasPrefix(scope, "zones/") && (n.GetNetworkEndpointType() == "GCE_VM_IP_PORT" || n.GetNetworkEndpointType() == "NON_GCP_PRIVATE_IP_PORT")) ||
		n.GetNetworkEndpointType() == "INTERNET_IP_PORT" || n.GetNetworkEndpointType() == "INTERNET_FQDN_PORT" {
		if n.Size == nil {
			n.Size = proto.Int32(0)
		}
		return nil
	}
	def(&n.NetworkEndpointType, "SERVERLESS")
	switch {
	case n.GetNetworkEndpointType() != "SERVERLESS":
		return status.Errorf(codes.Unimplemented, "gcp-local routes to serverless network endpoint groups (Cloud Run, functions), not %s.", n.GetNetworkEndpointType())
	case n.CloudRun != nil && (n.CloudRun.GetService() != "" || n.CloudRun.GetUrlMask() != ""):
	case n.CloudFunction != nil && (n.CloudFunction.GetFunction() != "" || n.CloudFunction.GetUrlMask() != ""):
	case n.CloudRun != nil || n.CloudFunction != nil:
		return status.Error(codes.InvalidArgument, "A serverless network endpoint group needs a service name or URL mask.")
	case n.AppEngine != nil:
		return status.Error(codes.Unimplemented, "gcp-local doesn't emulate App Engine.")
	default:
		return status.Error(codes.InvalidArgument, "A serverless network endpoint group needs cloud_run or cloud_function.")
	}
	if n.Size == nil {
		n.Size = proto.Int32(0)
	}
	return nil
}

func prepareCert(_, scope string, c *computepb.SslCertificate) error {
	switch {
	case scope != "global" && (c.Managed != nil || c.GetType() == "MANAGED"):
		return status.Error(codes.InvalidArgument, "Regional SSL certificates must be self-managed.")
	case c.Managed != nil:
		def(&c.Type, "MANAGED")
		c.Managed.Status = proto.String("ACTIVE")
		c.Managed.DomainStatus = map[string]string{}
		for _, d := range c.Managed.Domains {
			c.Managed.DomainStatus[d] = "ACTIVE"
		}
		c.SubjectAlternativeNames = c.Managed.Domains
	case c.GetCertificate() != "":
		def(&c.Type, "SELF_MANAGED")
		block, _ := pem.Decode([]byte(c.GetCertificate()))
		if block == nil {
			return status.Error(codes.InvalidArgument, "The certificate isn't PEM.")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "The certificate can't be read: %v.", err)
		}
		c.ExpireTime = proto.String(cert.NotAfter.Format(timeFormat))
		c.SubjectAlternativeNames = cert.DNSNames
		if _, err := tls.X509KeyPair([]byte(c.GetCertificate()), []byte(c.GetPrivateKey())); err != nil {
			return status.Errorf(codes.InvalidArgument, "Invalid SSL certificate or private key: %v.", err)
		}
	default:
		return status.Error(codes.InvalidArgument, "The SSL certificate needs a certificate and private key, or managed domains.")
	}
	return nil
}

// ---- Services ----

type globalAddresses struct {
	computepb.UnimplementedGlobalAddressesServer
	s *Service
}

func (x *globalAddresses) Insert(_ context.Context, r *computepb.InsertGlobalAddressRequest) (*computepb.Operation, error) {
	return x.s.addresses.insert(r.GetProject(), "", r.GetAddressResource())
}
func (x *globalAddresses) Get(_ context.Context, r *computepb.GetGlobalAddressRequest) (*computepb.Address, error) {
	return x.s.addresses.get(r.GetProject(), "", r.GetAddress())
}
func (x *globalAddresses) List(_ context.Context, r *computepb.ListGlobalAddressesRequest) (*computepb.AddressList, error) {
	items, err := x.s.addresses.list(r.GetProject(), "")
	return &computepb.AddressList{Kind: proto.String("compute#addressList"), Items: items}, err
}
func (x *globalAddresses) Delete(_ context.Context, r *computepb.DeleteGlobalAddressRequest) (*computepb.Operation, error) {
	return x.s.addresses.delete(r.GetProject(), "", r.GetAddress())
}
func (x *globalAddresses) SetLabels(_ context.Context, r *computepb.SetLabelsGlobalAddressRequest) (*computepb.Operation, error) {
	return x.s.addresses.change(r.GetProject(), "", r.GetResource(), "setLabels", func(a *computepb.Address) error {
		a.Labels = r.GetGlobalSetLabelsRequestResource().GetLabels()
		return nil
	})
}

type globalRules struct {
	computepb.UnimplementedGlobalForwardingRulesServer
	s *Service
}

func (x *globalRules) Insert(_ context.Context, r *computepb.InsertGlobalForwardingRuleRequest) (*computepb.Operation, error) {
	return x.s.insertRule(r.GetProject(), "", r.GetForwardingRuleResource())
}
func (x *globalRules) Get(_ context.Context, r *computepb.GetGlobalForwardingRuleRequest) (*computepb.ForwardingRule, error) {
	return x.s.rules.get(r.GetProject(), "", r.GetForwardingRule())
}
func (x *globalRules) List(_ context.Context, r *computepb.ListGlobalForwardingRulesRequest) (*computepb.ForwardingRuleList, error) {
	items, err := x.s.rules.list(r.GetProject(), "")
	return &computepb.ForwardingRuleList{Kind: proto.String("compute#forwardingRuleList"), Items: items}, err
}
func (x *globalRules) Delete(_ context.Context, r *computepb.DeleteGlobalForwardingRuleRequest) (*computepb.Operation, error) {
	return x.s.deleteRule(r.GetProject(), "", r.GetForwardingRule())
}
func (x *globalRules) Patch(ctx context.Context, r *computepb.PatchGlobalForwardingRuleRequest) (*computepb.Operation, error) {
	return x.s.rules.patch(ctx, r.GetProject(), "", r.GetForwardingRule(), r.GetForwardingRuleResource())
}
func (x *globalRules) SetTarget(_ context.Context, r *computepb.SetTargetGlobalForwardingRuleRequest) (*computepb.Operation, error) {
	return x.s.setRuleTarget(r.GetProject(), "", r.GetForwardingRule(), r.GetTargetReferenceResource().GetTarget())
}
func (x *globalRules) SetLabels(_ context.Context, r *computepb.SetLabelsGlobalForwardingRuleRequest) (*computepb.Operation, error) {
	return x.s.setRuleLabels(r.GetProject(), "", r.GetResource(), r.GetGlobalSetLabelsRequestResource().GetLabels())
}

type httpProxies struct {
	computepb.UnimplementedTargetHttpProxiesServer
	s *Service
}

func (x *httpProxies) Insert(_ context.Context, r *computepb.InsertTargetHttpProxyRequest) (*computepb.Operation, error) {
	return x.s.httpProxies.insert(r.GetProject(), "", r.GetTargetHttpProxyResource())
}
func (x *httpProxies) Get(_ context.Context, r *computepb.GetTargetHttpProxyRequest) (*computepb.TargetHttpProxy, error) {
	return x.s.httpProxies.get(r.GetProject(), "", r.GetTargetHttpProxy())
}
func (x *httpProxies) List(_ context.Context, r *computepb.ListTargetHttpProxiesRequest) (*computepb.TargetHttpProxyList, error) {
	items, err := x.s.httpProxies.list(r.GetProject(), "")
	return &computepb.TargetHttpProxyList{Kind: proto.String("compute#targetHttpProxyList"), Items: items}, err
}
func (x *httpProxies) Delete(_ context.Context, r *computepb.DeleteTargetHttpProxyRequest) (*computepb.Operation, error) {
	return x.s.httpProxies.delete(r.GetProject(), "", r.GetTargetHttpProxy())
}
func (x *httpProxies) Patch(ctx context.Context, r *computepb.PatchTargetHttpProxyRequest) (*computepb.Operation, error) {
	return x.s.httpProxies.patch(ctx, r.GetProject(), "", r.GetTargetHttpProxy(), r.GetTargetHttpProxyResource())
}
func (x *httpProxies) SetUrlMap(_ context.Context, r *computepb.SetUrlMapTargetHttpProxyRequest) (*computepb.Operation, error) {
	return x.s.httpProxies.change(r.GetProject(), "", r.GetTargetHttpProxy(), "setUrlMap", func(p *computepb.TargetHttpProxy) error {
		p.UrlMap = proto.String(r.GetUrlMapReferenceResource().GetUrlMap())
		return nil
	})
}

type httpsProxies struct {
	computepb.UnimplementedTargetHttpsProxiesServer
	s *Service
}

func (x *httpsProxies) Insert(_ context.Context, r *computepb.InsertTargetHttpsProxyRequest) (*computepb.Operation, error) {
	return x.s.tlsProxies.insert(r.GetProject(), "", r.GetTargetHttpsProxyResource())
}
func (x *httpsProxies) Get(_ context.Context, r *computepb.GetTargetHttpsProxyRequest) (*computepb.TargetHttpsProxy, error) {
	return x.s.tlsProxies.get(r.GetProject(), "", r.GetTargetHttpsProxy())
}
func (x *httpsProxies) List(_ context.Context, r *computepb.ListTargetHttpsProxiesRequest) (*computepb.TargetHttpsProxyList, error) {
	items, err := x.s.tlsProxies.list(r.GetProject(), "")
	return &computepb.TargetHttpsProxyList{Kind: proto.String("compute#targetHttpsProxyList"), Items: items}, err
}
func (x *httpsProxies) Delete(_ context.Context, r *computepb.DeleteTargetHttpsProxyRequest) (*computepb.Operation, error) {
	return x.s.tlsProxies.delete(r.GetProject(), "", r.GetTargetHttpsProxy())
}
func (x *httpsProxies) Patch(ctx context.Context, r *computepb.PatchTargetHttpsProxyRequest) (*computepb.Operation, error) {
	return x.s.tlsProxies.patch(ctx, r.GetProject(), "", r.GetTargetHttpsProxy(), r.GetTargetHttpsProxyResource())
}
func (x *httpsProxies) SetUrlMap(_ context.Context, r *computepb.SetUrlMapTargetHttpsProxyRequest) (*computepb.Operation, error) {
	return x.s.tlsProxies.change(r.GetProject(), "", r.GetTargetHttpsProxy(), "setUrlMap", func(p *computepb.TargetHttpsProxy) error {
		p.UrlMap = proto.String(r.GetUrlMapReferenceResource().GetUrlMap())
		return nil
	})
}
func (x *httpsProxies) SetSslCertificates(_ context.Context, r *computepb.SetSslCertificatesTargetHttpsProxyRequest) (*computepb.Operation, error) {
	return x.s.tlsProxies.change(r.GetProject(), "", r.GetTargetHttpsProxy(), "setSslCertificates", func(p *computepb.TargetHttpsProxy) error {
		p.SslCertificates = r.GetTargetHttpsProxiesSetSslCertificatesRequestResource().GetSslCertificates()
		return nil
	})
}
func (x *httpsProxies) SetCertificateMap(_ context.Context, r *computepb.SetCertificateMapTargetHttpsProxyRequest) (*computepb.Operation, error) {
	return x.s.tlsProxies.change(r.GetProject(), "", r.GetTargetHttpsProxy(), "setCertificateMap", func(p *computepb.TargetHttpsProxy) error {
		p.CertificateMap = proto.String(r.GetTargetHttpsProxiesSetCertificateMapRequestResource().GetCertificateMap())
		return nil
	})
}
func (x *httpsProxies) SetSslPolicy(_ context.Context, r *computepb.SetSslPolicyTargetHttpsProxyRequest) (*computepb.Operation, error) {
	return x.s.tlsProxies.change(r.GetProject(), "", r.GetTargetHttpsProxy(), "setSslPolicy", func(p *computepb.TargetHttpsProxy) error {
		p.SslPolicy = proto.String(r.GetSslPolicyReferenceResource().GetSslPolicy())
		return nil
	})
}

type urlMaps struct {
	computepb.UnimplementedUrlMapsServer
	s *Service
}

func (x *urlMaps) Insert(_ context.Context, r *computepb.InsertUrlMapRequest) (*computepb.Operation, error) {
	return x.s.urlMaps.insert(r.GetProject(), "", r.GetUrlMapResource())
}
func (x *urlMaps) Get(_ context.Context, r *computepb.GetUrlMapRequest) (*computepb.UrlMap, error) {
	return x.s.urlMaps.get(r.GetProject(), "", r.GetUrlMap())
}
func (x *urlMaps) List(_ context.Context, r *computepb.ListUrlMapsRequest) (*computepb.UrlMapList, error) {
	items, err := x.s.urlMaps.list(r.GetProject(), "")
	return &computepb.UrlMapList{Kind: proto.String("compute#urlMapList"), Items: items}, err
}
func (x *urlMaps) Delete(_ context.Context, r *computepb.DeleteUrlMapRequest) (*computepb.Operation, error) {
	return x.s.urlMaps.delete(r.GetProject(), "", r.GetUrlMap())
}
func (x *urlMaps) Update(_ context.Context, r *computepb.UpdateUrlMapRequest) (*computepb.Operation, error) {
	return x.s.urlMaps.update(r.GetProject(), "", r.GetUrlMap(), r.GetUrlMapResource(), false)
}
func (x *urlMaps) Patch(ctx context.Context, r *computepb.PatchUrlMapRequest) (*computepb.Operation, error) {
	return x.s.urlMaps.patch(ctx, r.GetProject(), "", r.GetUrlMap(), r.GetUrlMapResource())
}

type backendServices struct {
	computepb.UnimplementedBackendServicesServer
	s *Service
}

func (x *backendServices) Insert(_ context.Context, r *computepb.InsertBackendServiceRequest) (*computepb.Operation, error) {
	return x.s.backends.insert(r.GetProject(), "", r.GetBackendServiceResource())
}
func (x *backendServices) Get(_ context.Context, r *computepb.GetBackendServiceRequest) (*computepb.BackendService, error) {
	return x.s.backends.get(r.GetProject(), "", r.GetBackendService())
}
func (x *backendServices) List(_ context.Context, r *computepb.ListBackendServicesRequest) (*computepb.BackendServiceList, error) {
	items, err := x.s.backends.list(r.GetProject(), "")
	return &computepb.BackendServiceList{Kind: proto.String("compute#backendServiceList"), Items: items}, err
}
func (x *backendServices) Delete(_ context.Context, r *computepb.DeleteBackendServiceRequest) (*computepb.Operation, error) {
	return x.s.backends.delete(r.GetProject(), "", r.GetBackendService())
}
func (x *backendServices) Update(_ context.Context, r *computepb.UpdateBackendServiceRequest) (*computepb.Operation, error) {
	return x.s.backends.update(r.GetProject(), "", r.GetBackendService(), r.GetBackendServiceResource(), false)
}
func (x *backendServices) Patch(ctx context.Context, r *computepb.PatchBackendServiceRequest) (*computepb.Operation, error) {
	return x.s.backends.patch(ctx, r.GetProject(), "", r.GetBackendService(), r.GetBackendServiceResource())
}

type backendBuckets struct {
	computepb.UnimplementedBackendBucketsServer
	s *Service
}

func (x *backendBuckets) Insert(_ context.Context, r *computepb.InsertBackendBucketRequest) (*computepb.Operation, error) {
	return x.s.buckets.insert(r.GetProject(), "", r.GetBackendBucketResource())
}
func (x *backendBuckets) Get(_ context.Context, r *computepb.GetBackendBucketRequest) (*computepb.BackendBucket, error) {
	return x.s.buckets.get(r.GetProject(), "", r.GetBackendBucket())
}
func (x *backendBuckets) List(_ context.Context, r *computepb.ListBackendBucketsRequest) (*computepb.BackendBucketList, error) {
	items, err := x.s.buckets.list(r.GetProject(), "")
	return &computepb.BackendBucketList{Kind: proto.String("compute#backendBucketList"), Items: items}, err
}
func (x *backendBuckets) Delete(_ context.Context, r *computepb.DeleteBackendBucketRequest) (*computepb.Operation, error) {
	return x.s.buckets.delete(r.GetProject(), "", r.GetBackendBucket())
}
func (x *backendBuckets) Update(_ context.Context, r *computepb.UpdateBackendBucketRequest) (*computepb.Operation, error) {
	return x.s.buckets.update(r.GetProject(), "", r.GetBackendBucket(), r.GetBackendBucketResource(), false)
}
func (x *backendBuckets) Patch(ctx context.Context, r *computepb.PatchBackendBucketRequest) (*computepb.Operation, error) {
	return x.s.buckets.patch(ctx, r.GetProject(), "", r.GetBackendBucket(), r.GetBackendBucketResource())
}

type regionNEGs struct {
	computepb.UnimplementedRegionNetworkEndpointGroupsServer
	s *Service
}

func (x *regionNEGs) Insert(_ context.Context, r *computepb.InsertRegionNetworkEndpointGroupRequest) (*computepb.Operation, error) {
	return x.s.negs.insert(r.GetProject(), r.GetRegion(), r.GetNetworkEndpointGroupResource())
}
func (x *regionNEGs) Get(_ context.Context, r *computepb.GetRegionNetworkEndpointGroupRequest) (*computepb.NetworkEndpointGroup, error) {
	return x.s.negs.get(r.GetProject(), r.GetRegion(), r.GetNetworkEndpointGroup())
}
func (x *regionNEGs) List(_ context.Context, r *computepb.ListRegionNetworkEndpointGroupsRequest) (*computepb.NetworkEndpointGroupList, error) {
	items, err := x.s.negs.list(r.GetProject(), r.GetRegion())
	return &computepb.NetworkEndpointGroupList{Kind: proto.String("compute#networkEndpointGroupList"), Items: items}, err
}
func (x *regionNEGs) Delete(_ context.Context, r *computepb.DeleteRegionNetworkEndpointGroupRequest) (*computepb.Operation, error) {
	return x.s.negs.delete(r.GetProject(), r.GetRegion(), r.GetNetworkEndpointGroup())
}

type sslCertificates struct {
	computepb.UnimplementedSslCertificatesServer
	s *Service
}

func (x *sslCertificates) Insert(_ context.Context, r *computepb.InsertSslCertificateRequest) (*computepb.Operation, error) {
	return x.s.certs.insert(r.GetProject(), "", r.GetSslCertificateResource())
}
func (x *sslCertificates) Get(_ context.Context, r *computepb.GetSslCertificateRequest) (*computepb.SslCertificate, error) {
	cert, err := x.s.certs.get(r.GetProject(), "", r.GetSslCertificate())
	if cert != nil {
		cert.PrivateKey = nil
	}
	return cert, err
}
func (x *sslCertificates) List(_ context.Context, r *computepb.ListSslCertificatesRequest) (*computepb.SslCertificateList, error) {
	items, err := x.s.certs.list(r.GetProject(), "")
	for _, cert := range items {
		cert.PrivateKey = nil
	}
	return &computepb.SslCertificateList{Kind: proto.String("compute#sslCertificateList"), Items: items}, err
}
func (x *sslCertificates) Delete(_ context.Context, r *computepb.DeleteSslCertificateRequest) (*computepb.Operation, error) {
	return x.s.certs.delete(r.GetProject(), "", r.GetSslCertificate())
}

type globalOperations struct {
	computepb.UnimplementedGlobalOperationsServer
	s *Service
}

func (x *globalOperations) Get(_ context.Context, r *computepb.GetGlobalOperationRequest) (*computepb.Operation, error) {
	return x.s.getOp(r.GetProject(), "", r.GetOperation())
}
func (x *globalOperations) Wait(_ context.Context, r *computepb.WaitGlobalOperationRequest) (*computepb.Operation, error) {
	return x.s.getOp(r.GetProject(), "", r.GetOperation()) // every operation is done
}

type regionOperations struct {
	computepb.UnimplementedRegionOperationsServer
	s *Service
}

func (x *regionOperations) Get(_ context.Context, r *computepb.GetRegionOperationRequest) (*computepb.Operation, error) {
	return x.s.getOp(r.GetProject(), r.GetRegion(), r.GetOperation())
}
func (x *regionOperations) Wait(_ context.Context, r *computepb.WaitRegionOperationRequest) (*computepb.Operation, error) {
	return x.s.getOp(r.GetProject(), r.GetRegion(), r.GetOperation())
}
