package compute

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/protobuf/proto"
)

type probeKey struct {
	backend         uint64
	endpoint, check string
}

type probeState struct {
	next           time.Time
	passed, failed int32
	healthy        bool
}

func (s *Service) checksFor(bs *computepb.BackendService) []*computepb.HealthCheck {
	var checks []*computepb.HealthCheck
	for _, link := range bs.HealthChecks {
		if r, ok := parseRef(link); ok {
			c := s.healthChecks
			if r.Collection == "httpHealthChecks" || r.Collection == "httpsHealthChecks" {
				c = s.classicChecks(r.Collection)
			}
			if check, err := c.get(r.Project, r.region(), r.Name); err == nil {
				checks = append(checks, check)
			}
		}
	}
	return checks
}

func healthKey(bs *computepb.BackendService, ep lbEndpoint, check *computepb.HealthCheck) probeKey {
	ep.addr = ""
	return probeKey{bs.GetId(), ep.key(), check.GetSelfLink() + fingerprint(check)}
}

func (s *Service) tickHealth() {
	s.traffic.tickMu.Lock()
	defer s.traffic.tickMu.Unlock()
	s.mu.Lock()
	closed := s.vm.closed
	projects := make([]string, 0, len(s.dbs))
	for project := range s.dbs {
		projects = append(projects, project)
	}
	s.mu.Unlock()
	if closed {
		return
	}

	now := s.opts.Now()
	type task struct {
		key   probeKey
		check *computepb.HealthCheck
		ep    lbEndpoint
	}
	var due []task
	live := map[probeKey]bool{}
	add := func(bs *computepb.BackendService, endpoints []lbEndpoint, checks []*computepb.HealthCheck) {
		s.traffic.mu.Lock()
		defer s.traffic.mu.Unlock()
		for _, ep := range endpoints {
			for _, check := range checks {
				key := healthKey(bs, ep, check)
				if !live[key] && !now.Before(s.traffic.health[key].next) {
					due = append(due, task{key, check, ep})
				}
				live[key] = true
			}
		}
	}
	for _, project := range projects {
		services, _ := s.backends.listAll(project)
		for _, bs := range services {
			checks := s.checksFor(bs)
			if len(checks) == 0 {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			endpoints := s.endpoints(ctx, bs, true)
			if isPassthroughService(bs) {
				endpoints = s.passthroughProbes(ctx, project, bs, endpoints)
			}
			cancel()
			add(bs, endpoints, checks)
		}
		pools, _ := s.targetPools.listAll(project)
		for _, pool := range pools {
			bs := poolBackend(pool)
			checks := s.checksFor(bs)
			if len(checks) == 0 {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			endpoints := s.poolProbeEndpoints(ctx, pool)
			cancel()
			add(bs, endpoints, checks)
		}
	}

	s.traffic.mu.Lock()
	if s.traffic.health == nil {
		s.traffic.health = make(map[probeKey]probeState)
	}
	for key := range s.traffic.health {
		if !live[key] {
			delete(s.traffic.health, key)
		}
	}
	s.traffic.mu.Unlock()

	var wg sync.WaitGroup
	slots := make(chan struct{}, 16)
	for _, job := range due {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(job.check.GetTimeoutSec())*time.Second)
			defer cancel()
			passed := s.probe(ctx, job.ep, job.check)
			s.traffic.mu.Lock()
			defer s.traffic.mu.Unlock()
			state := s.traffic.health[job.key]
			state.next = now.Add(time.Duration(job.check.GetCheckIntervalSec()) * time.Second)
			if passed {
				state.failed = 0
				state.passed = min(state.passed+1, max(1, job.check.GetHealthyThreshold()))
				if state.passed >= max(1, job.check.GetHealthyThreshold()) {
					state.healthy = true
				}
			} else {
				state.passed = 0
				state.failed = min(state.failed+1, max(1, job.check.GetUnhealthyThreshold()))
				if state.failed >= max(1, job.check.GetUnhealthyThreshold()) {
					state.healthy = false
				}
			}
			s.traffic.health[job.key] = state
		})
	}
	wg.Wait()
}

func (s *Service) endpointHealthy(bs *computepb.BackendService, ep lbEndpoint, checks []*computepb.HealthCheck) bool {
	if ep.addr == "" {
		return false
	}
	s.traffic.mu.Lock()
	defer s.traffic.mu.Unlock()
	for _, check := range checks {
		if !s.traffic.health[healthKey(bs, ep, check)].healthy {
			return false
		}
	}
	return true
}

func (s *Service) probe(ctx context.Context, ep lbEndpoint, check *computepb.HealthCheck) bool {
	var block proto.Message
	switch check.GetType() {
	case "HTTP":
		block = check.GetHttpHealthCheck()
	case "HTTPS":
		block = check.GetHttpsHealthCheck()
	case "HTTP2":
		block = check.GetHttp2HealthCheck()
	case "TCP":
		block = check.GetTcpHealthCheck()
	case "SSL":
		block = check.GetSslHealthCheck()
	case "GRPC":
		block = check.GetGrpcHealthCheck()
	case "GRPC_WITH_TLS":
		block = check.GetGrpcTlsHealthCheck()
	default:
		return false
	}
	fields := block.ProtoReflect().Descriptor().Fields()
	port := ep.port
	if strField(block, "port_specification") == "USE_NAMED_PORT" && ep.instance != "" {
		group, ok := parseRef(ep.group)
		if !ok || group.Collection != "instanceGroups" {
			return false
		}
		g, _, err := s.instanceGroup(group.Project, group.Scope, group.Name)
		if err != nil {
			return false
		}
		port = 0
		for _, named := range g.NamedPorts {
			if named.GetName() == strField(block, "port_name") {
				port = named.GetPort()
				break
			}
		}
	} else if strField(block, "port_specification") != "USE_SERVING_PORT" {
		if field := fields.ByName("port"); field != nil && block.ProtoReflect().Has(field) {
			port = int32(block.ProtoReflect().Get(field).Int())
		}
	}
	addr := ep.addr
	if port != ep.port {
		if ep.instance != "" {
			addr = s.vmAddress(ctx, ep.instance, port)
		} else {
			addr = net.JoinHostPort(ep.ip, portString(port))
		}
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil || (!ep.external && !localAddress(host)) {
		return false
	}
	tlsConfig := &tls.Config{InsecureSkipVerify: true} // Google health probes accept backend certificates without validation.
	switch check.GetType() {
	case "HTTP", "HTTPS", "HTTP2":
		scheme := strings.ToLower(check.GetType())
		if scheme == "http2" {
			scheme = "https"
		}
		var transport http.RoundTripper
		if check.GetType() == "HTTP2" {
			t := &http2.Transport{TLSClientConfig: tlsConfig}
			defer t.CloseIdleConnections()
			transport = t
		} else {
			t := &http.Transport{TLSClientConfig: tlsConfig, DisableKeepAlives: true}
			transport = t
		}
		target := url.URL{Scheme: scheme, Host: addr, Path: strField(block, "request_path")}
		if parsed, err := url.ParseRequestURI(strField(block, "request_path")); err == nil {
			target.Path, target.RawPath, target.RawQuery = parsed.Path, parsed.RawPath, parsed.RawQuery
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
		if err != nil {
			return false
		}
		req.Host = strField(block, "host")
		resp, err := transport.RoundTrip(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return false
		}
		if expected := strField(block, "response"); expected != "" {
			body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
			return err == nil && bytes.Contains(body, []byte(expected))
		}
		return true
	case "GRPC", "GRPC_WITH_TLS":
		var creds credentials.TransportCredentials = insecure.NewCredentials()
		if check.GetType() == "GRPC_WITH_TLS" {
			creds = credentials.NewTLS(tlsConfig)
		}
		conn, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(creds), grpc.WithNoProxy())
		if err != nil {
			return false
		}
		defer conn.Close()
		resp, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{Service: strField(block, "grpc_service_name")})
		return err == nil && resp.GetStatus() == healthpb.HealthCheckResponse_SERVING
	default:
		var d net.Dialer
		var conn net.Conn
		if check.GetType() == "SSL" {
			conn, err = (&tls.Dialer{NetDialer: &d, Config: tlsConfig}).DialContext(ctx, "tcp", addr)
		} else {
			conn, err = d.DialContext(ctx, "tcp", addr)
		}
		if err != nil {
			return false
		}
		defer conn.Close()
		if deadline, ok := ctx.Deadline(); ok {
			conn.SetDeadline(deadline)
		}
		if request := strField(block, "request"); request != "" {
			if _, err := io.WriteString(conn, request); err != nil {
				return false
			}
		}
		expected := strField(block, "response")
		body := make([]byte, len(expected))
		_, err = io.ReadFull(conn, body)
		return err == nil && string(body) == expected
	}
}

func (x *backendServices) GetHealth(ctx context.Context, r *computepb.GetHealthBackendServiceRequest) (*computepb.BackendServiceGroupHealth, error) {
	return x.s.backendHealth(ctx, r.GetProject(), "", r.GetBackendService(), r.GetResourceGroupReferenceResource().GetGroup())
}

func (s *Service) backendHealth(ctx context.Context, project, region, name, groupRef string) (*computepb.BackendServiceGroupHealth, error) {
	bs, err := s.backends.get(project, region, name)

	if err != nil {
		return nil, err
	}
	group := canonical(project, groupRef)
	out := &computepb.BackendServiceGroupHealth{Kind: proto.String("compute#backendServiceGroupHealth")}
	checks := s.checksFor(bs)
	endpoints := s.endpoints(ctx, bs, true)
	if isPassthroughService(bs) {
		endpoints = s.passthroughProbes(ctx, project, bs, endpoints)
	}
	for _, ep := range endpoints {
		if ep.group != group {
			continue
		}
		state := "UNHEALTHY"
		if s.endpointHealthy(bs, ep, checks) {
			state = "HEALTHY"
		}
		item := &computepb.HealthStatus{Port: proto.Int32(ep.port), HealthState: proto.String(state)}
		if ep.instance != "" {
			item.Instance = proto.String(ep.instance)
		}
		if ep.ip != "" {
			item.IpAddress = proto.String(ep.ip)
		}
		out.HealthStatus = append(out.HealthStatus, item)
	}
	return out, nil
}

func (s *Service) passthroughProbes(ctx context.Context, project string, bs *computepb.BackendService, endpoints []lbEndpoint) []lbEndpoint {
	rules, err := s.rules.list(project, resourceName(bs.GetRegion()))
	if err != nil {
		return nil
	}
	var targets []lbEndpoint
	for _, rule := range rules {
		if rule.GetBackendService() != bs.GetSelfLink() {
			continue
		}
		s.lbMu.Lock()
		l := s.listeners[rule.GetSelfLink()]
		s.lbMu.Unlock()
		if l == nil {
			continue
		}
		port := forwardingPort(rule, l.port)
		for _, ep := range endpoints {
			ep.port, ep.addr = port, s.vmAddress(ctx, ep.instance, port)
			targets = append(targets, ep)
		}
	}
	return targets
}

func (s *Service) passthroughHealthy(bs *computepb.BackendService, ep lbEndpoint, checks []*computepb.HealthCheck, port int32) bool {
	ep.port = port
	// Forwarding addresses can use a different protocol or port from probes.
	ep.addr = ""
	s.traffic.mu.Lock()
	defer s.traffic.mu.Unlock()
	for _, check := range checks {
		key := healthKey(bs, ep, check)
		if !s.traffic.health[key].healthy {
			return false
		}
	}
	return true
}

func poolBackend(pool *computepb.TargetPool) *computepb.BackendService {
	return &computepb.BackendService{Id: pool.Id, SessionAffinity: pool.SessionAffinity, HealthChecks: pool.HealthChecks}
}

func (s *Service) poolProbeEndpoints(ctx context.Context, pool *computepb.TargetPool) []lbEndpoint {
	p, _ := parseRef(pool.GetSelfLink())
	rules, _ := s.rules.list(p.Project, p.region())
	var out []lbEndpoint
	for _, rule := range rules {
		if rule.GetTarget() != pool.GetSelfLink() {
			continue
		}
		s.lbMu.Lock()
		listener := s.listeners[rule.GetSelfLink()]
		s.lbMu.Unlock()
		if listener == nil {
			continue
		}
		out = append(out, s.poolEndpoints(ctx, pool, forwardingPort(rule, listener.port), "TCP")...)
	}
	return out
}

func (s *Service) poolEndpoints(ctx context.Context, pool *computepb.TargetPool, port int32, protocol string) []lbEndpoint {
	out := make([]lbEndpoint, 0, len(pool.Instances))
	for _, instance := range pool.Instances {
		ep := lbEndpoint{instance: instance, group: pool.GetSelfLink(), port: port, capacity: 1}
		ep.addr = s.vmProtocolAddress(ctx, instance, port, protocol)
		out = append(out, ep)
	}
	return out
}
