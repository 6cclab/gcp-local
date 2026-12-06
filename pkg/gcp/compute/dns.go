package compute

import (
	"context"
	"net"
	"slices"
	"strconv"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"
)

// DNSNetworkExists resolves the network reference used in Cloud DNS settings.
func (s *Service) DNSNetworkExists(link string) bool {
	network, ok := parseRef(link)
	if !ok || network.Scope != "global" || network.Collection != "networks" {
		return false
	}
	_, err := s.networks.get(network.Project, "", network.Name)
	return err == nil
}

// DNSClientNetwork identifies visible source IPs of running Compute guests.
func (s *Service) DNSClientNetwork(ip net.IP) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result string
	for _, vm := range s.vm.running {
		for i, nic := range vm.metadata.Load().GetNetworkInterfaces() {
			if !ip.Equal(net.ParseIP(nic.GetNetworkIP())) && !(i == 0 && ip.Equal(vm.sourceIP)) {
				continue
			}
			network := nic.GetNetwork()
			if result != "" && result != network {
				return ""
			}
			result = network
		}
	}
	return result
}

// DNSLoadBalancerHealthy uses the same endpoint health state as the data plane.
func (s *Service) DNSLoadBalancerHealthy(project, region, address, port, protocol, network string) bool {
	if checkProject(project) != nil {
		return false
	}
	rules, err := s.rules.list(project, strings.TrimPrefix(region, "regions/"))
	if err != nil {
		return false
	}
	for _, rule := range rules {
		if !strings.HasPrefix(rule.GetLoadBalancingScheme(), "INTERNAL") || !net.ParseIP(address).Equal(net.ParseIP(rule.GetIPAddress())) {
			continue
		}
		if network != "" && relative(network) != relative(rule.GetNetwork()) {
			continue
		}
		if protocol != "" && !strings.EqualFold(protocol, "undefined") && !strings.EqualFold(protocol, rule.GetIPProtocol()) {
			continue
		}
		if port != "" && !rule.GetAllPorts() && !slices.Contains(rule.GetPorts(), port) {
			lo, hi, _ := strings.Cut(rule.GetPortRange(), "-")
			first, _ := strconv.Atoi(lo)
			last, _ := strconv.Atoi(hi)
			p, _ := strconv.Atoi(port)
			if p == 0 || p < first || p > last {
				continue
			}
		}
		for _, backend := range s.dnsBackends(rule) {
			ref, ok := parseRef(backend)
			if !ok || ref.Collection != "backendServices" {
				continue
			}
			bs, err := s.backends.get(ref.Project, ref.region(), ref.Name)
			if err != nil {
				continue
			}
			checks := s.checksFor(bs)
			for _, endpoint := range s.endpoints(context.Background(), bs, false) {
				if s.endpointHealthy(bs, endpoint, checks) {
					return true
				}
			}
		}
	}
	return false
}

func (s *Service) dnsBackends(rule *computepb.ForwardingRule) []string {
	if backend := rule.GetBackendService(); backend != "" {
		return []string{backend}
	}
	target, ok := parseRef(rule.GetTarget())
	if !ok {
		return nil
	}
	var link string
	switch target.Collection {
	case "targetHttpProxies":
		p, err := s.httpProxies.get(target.Project, target.region(), target.Name)
		if err != nil {
			return nil
		}
		link = p.GetUrlMap()
	case "targetHttpsProxies":
		p, err := s.tlsProxies.get(target.Project, target.region(), target.Name)
		if err != nil {
			return nil
		}
		link = p.GetUrlMap()
	}
	ref, ok := parseRef(link)
	if !ok {
		return nil
	}
	m, err := s.urlMaps.get(ref.Project, ref.region(), ref.Name)
	if err != nil {
		return nil
	}
	links := []string{m.GetDefaultService()}
	add := func(action *computepb.HttpRouteAction) {
		for _, b := range action.GetWeightedBackendServices() {
			links = append(links, b.GetBackendService())
		}
	}
	add(m.GetDefaultRouteAction())
	for _, matcher := range m.GetPathMatchers() {
		links = append(links, matcher.GetDefaultService())
		add(matcher.GetDefaultRouteAction())
		for _, path := range matcher.GetPathRules() {
			links = append(links, path.GetService())
			add(path.GetRouteAction())
		}
		for _, route := range matcher.GetRouteRules() {
			links = append(links, route.GetService())
			add(route.GetRouteAction())
		}
	}
	return links
}
