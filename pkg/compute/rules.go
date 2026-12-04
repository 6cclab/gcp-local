package compute

import (
	"fmt"
	"net/netip"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func (s *Service) prepareInternalRuleLocked(project, scope string, r *computepb.ForwardingRule) error {
	if err := requireScopedRef(r.GetNetwork(), "networks", "global", "network"); err != nil {
		return err
	}
	network, _ := parseRef(r.GetNetwork())
	db, err := s.db(network.Project)
	if err != nil {
		return err
	}
	subnets, err := s.subnets.listLocked(db, scope)
	if err != nil {
		return err
	}
	ip, _ := netip.ParseAddr(r.GetIPAddress())
	var activeProxySubnet bool
	var frontend *computepb.Subnetwork
	for _, subnet := range subnets {
		if subnet.GetNetwork() != r.GetNetwork() {
			continue
		}
		switch subnet.GetPurpose() {
		case "REGIONAL_MANAGED_PROXY":
			activeProxySubnet = activeProxySubnet || subnet.GetRole() == "ACTIVE"
		case "PRIVATE":
			if r.GetSubnetwork() == subnet.GetSelfLink() {
				frontend = subnet
			} else if r.GetSubnetwork() == "" && frontend == nil {
				prefix, _ := netip.ParsePrefix(subnet.GetIpCidrRange())
				if r.GetIPAddress() == "" || prefix.Contains(ip) {
					frontend = subnet
				}
			}
		}
	}
	if !activeProxySubnet {
		return status.Error(codes.InvalidArgument, "An active proxy-only subnetwork is required in the same region and VPC as the forwarding rule.")
	}
	if frontend == nil {
		return status.Error(codes.InvalidArgument, "Use a frontend subnetwork in the forwarding rule's region and network.")
	}
	r.Subnetwork = frontend.SelfLink
	if r.GetIPAddress() == "" {
		ip, err := s.freeIPLocked(project, scope, &computepb.Address{Subnetwork: r.Subnetwork})
		if err != nil {
			return err
		}
		r.IPAddress = proto.String(ip)
	} else {
		prefix, _ := netip.ParsePrefix(frontend.GetIpCidrRange())
		if !prefix.Contains(ip) {
			return status.Error(codes.InvalidArgument, "The forwarding rule's IP address must be in its subnetwork's IP range.")
		}
	}
	return nil
}

func (s *Service) insertRule(project, region string, in *computepb.ForwardingRule) (*computepb.Operation, error) {
	s.ruleMu.Lock()
	defer s.ruleMu.Unlock()
	op, err := s.rules.insert(project, region, in)
	if err != nil {
		return nil, err
	}
	rule, err := s.rules.get(project, region, in.GetName())
	if err == nil {
		err = s.openListener(project, rule)
	}
	if err != nil {
		_, cleanupErr := s.rules.delete(project, region, in.GetName())
		if cleanupErr != nil {
			return nil, fmt.Errorf("start forwarding rule listener: %w (cleanup failed: %v)", err, cleanupErr)
		}
		return nil, err
	}
	return op, nil
}

func (s *Service) deleteRule(project, region, name string) (*computepb.Operation, error) {
	s.ruleMu.Lock()
	defer s.ruleMu.Unlock()
	op, err := s.rules.delete(project, region, name)
	if err == nil {
		s.closeListener(selfLink(project, scopeOf(region), "forwardingRules", name))
	}
	return op, err
}

func (s *Service) setRuleTarget(project, region, name, target string) (*computepb.Operation, error) {
	return s.rules.change(project, region, name, "setTarget", func(f *computepb.ForwardingRule) error {
		f.Target = proto.String(target)
		return nil
	})
}

func (s *Service) setRuleLabels(project, region, name string, labels map[string]string) (*computepb.Operation, error) {
	return s.rules.change(project, region, name, "setLabels", func(f *computepb.ForwardingRule) error {
		f.Labels = labels
		return nil
	})
}
