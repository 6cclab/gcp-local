package compute

import (
	"context"
	"net"
	"strconv"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"
)

type lbEndpoint struct {
	group, instance, ip, addr string
	port                      int32
	capacity                  float64
	mode                      string
	external                  bool
	hybrid                    bool
	tls                       bool
}

func (e lbEndpoint) key() string {
	return e.group + "|" + e.instance + "|" + e.ip + "|" + portString(e.port) + "|" + e.addr
}

func (s *Service) vmAddress(ctx context.Context, instance string, port int32) string {
	return s.vmProtocolAddress(ctx, instance, port, "TCP")
}

func (s *Service) vmProtocolAddress(ctx context.Context, instance string, port int32, protocol string) string {
	if port < 1 || port > 65535 {
		return ""
	}
	runtime, ok := s.opts.VM.Runtime.(interface {
		HostPort(context.Context, string, string) (string, error)
	})
	if !ok {
		return ""
	}
	s.mu.Lock()
	vm := s.vm.running[instance]
	s.mu.Unlock()
	if vm == nil {
		return ""
	}
	key := portString(port)
	if protocol == "UDP" {
		key += "/udp"
	}
	if addr, ok := vm.ports.Load(key); ok {
		return addr.(string)
	}
	addr, err := runtime.HostPort(ctx, vm.name, key)
	host, service, splitErr := net.SplitHostPort(addr)
	if err != nil || splitErr != nil || !localAddress(host) {
		return ""
	}
	if p, err := strconv.ParseUint(service, 10, 16); err != nil || p == 0 {
		return ""
	}
	vm.ports.Store(key, addr)
	return addr
}

func (s *Service) endpoints(ctx context.Context, bs *computepb.BackendService, includeDrained bool) []lbEndpoint {
	var out []lbEndpoint
	for _, backend := range bs.Backends {
		capacity := backendCapacityScaler(backend)
		if capacity <= 0 && !includeDrained {
			continue
		}
		g, ok := parseRef(backend.GetGroup())
		if !ok {
			continue
		}
		base := lbEndpoint{group: backend.GetGroup(), capacity: capacity, mode: backend.GetBalancingMode()}
		switch {
		case g.Collection == "instanceGroups":
			group, members, err := s.instanceGroup(g.Project, g.Scope, g.Name)
			if err != nil {
				continue
			}
			var ports []int32
			for _, named := range group.NamedPorts {
				if named.GetName() == bs.GetPortName() {
					ports = append(ports, named.GetPort())
				}
			}
			if isPassthroughService(bs) {
				ports = []int32{0}
			}
			for _, port := range ports {
				for _, instance := range members {
					ep := base
					ep.instance, ep.port = instance.GetSelfLink(), port
					if nics := instance.GetNetworkInterfaces(); len(nics) > 0 {
						ep.ip = nics[0].GetNetworkIP()
					}
					ep.addr = s.vmAddress(ctx, ep.instance, ep.port)
					out = append(out, ep)
				}
			}
		case g.Collection == "networkEndpointGroups":
			neg, err := s.negs.get(g.Project, negScope(g), g.Name)
			if err != nil || neg.GetNetworkEndpointType() == "SERVERLESS" {
				continue
			}
			items, err := s.negEndpoints(g)
			if err != nil {
				continue
			}
			for _, item := range items {
				ep := base
				ep.instance, ep.ip, ep.port = item.GetInstance(), item.GetIpAddress(), item.GetPort()
				if ep.instance != "" {
					ep.addr = s.vmAddress(ctx, ep.instance, ep.port)
				} else if typ := neg.GetNetworkEndpointType(); typ != "GCE_VM_IP_PORT" {
					ep.external = true
					ep.hybrid = typ == "NON_GCP_PRIVATE_IP_PORT"
					if item.GetFqdn() != "" {
						ep.ip = item.GetFqdn()
					}
					if ep.port == 0 {
						ep.port = 80
						if bs.GetProtocol() == "HTTPS" || bs.GetProtocol() == "HTTP2" || bs.GetProtocol() == "SSL" {
							ep.port = 443
						}
					}
					ep.addr = net.JoinHostPort(ep.ip, portString(ep.port))
				} else if localAddress(ep.ip) {
					ep.addr = net.JoinHostPort(ep.ip, portString(ep.port))
				}
				out = append(out, ep)
			}
		}
	}
	return out
}

func negScope(g ref) string {
	if strings.HasPrefix(g.Scope, "zones/") {
		return g.Scope
	}
	return g.region()
}

func isPassthroughService(bs *computepb.BackendService) bool {
	return bs.GetRegion() != "" && (bs.GetLoadBalancingScheme() == "INTERNAL" || bs.GetLoadBalancingScheme() == "EXTERNAL")
}
