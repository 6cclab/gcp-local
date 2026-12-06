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
}

func (e lbEndpoint) key() string {
	return e.group + "|" + e.instance + "|" + e.ip + "|" + portString(e.port) + "|" + e.addr
}

func (s *Service) vmAddress(ctx context.Context, instance string, port int32) string {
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
	if addr, ok := vm.ports.Load(port); ok {
		return addr.(string)
	}
	addr, err := runtime.HostPort(ctx, vm.name, portString(port))
	host, service, splitErr := net.SplitHostPort(addr)
	if err != nil || splitErr != nil || !localAddress(host) {
		return ""
	}
	if p, err := strconv.ParseUint(service, 10, 16); err != nil || p == 0 {
		return ""
	}
	vm.ports.Store(port, addr)
	return addr
}

func (s *Service) endpoints(ctx context.Context, bs *computepb.BackendService, includeDrained bool) []lbEndpoint {
	var out []lbEndpoint
	for _, backend := range bs.Backends {
		if backend.GetCapacityScaler() <= 0 && !includeDrained {
			continue
		}
		g, ok := parseRef(backend.GetGroup())
		if !ok {
			continue
		}
		base := lbEndpoint{group: backend.GetGroup(), capacity: float64(backend.GetCapacityScaler()), mode: backend.GetBalancingMode()}
		switch {
		case g.Collection == "instanceGroups":
			group, members, err := s.instanceGroup(g.Project, g.Scope, g.Name)
			if err != nil {
				continue
			}
			for _, named := range group.NamedPorts {
				if named.GetName() != bs.GetPortName() {
					continue
				}
				for _, instance := range members {
					ep := base
					ep.instance, ep.port = instance.GetSelfLink(), named.GetPort()
					if nics := instance.GetNetworkInterfaces(); len(nics) > 0 {
						ep.ip = nics[0].GetNetworkIP()
					}
					ep.addr = s.vmAddress(ctx, ep.instance, ep.port)
					out = append(out, ep)
				}
			}
		case g.Collection == "networkEndpointGroups" && strings.HasPrefix(g.Scope, "zones/"):
			neg, err := s.negs.get(g.Project, g.Scope, g.Name)
			if err != nil || neg.GetNetworkEndpointType() != "GCE_VM_IP_PORT" {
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
				} else if localAddress(ep.ip) {
					ep.addr = net.JoinHostPort(ep.ip, portString(ep.port))
				}
				out = append(out, ep)
			}
		}
	}
	return out
}
