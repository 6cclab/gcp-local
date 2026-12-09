package compute

import (
	"net"
	"net/netip"
	"slices"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

func (s *Service) serviceAttachments() collection[*computepb.ServiceAttachment] {
	return collection[*computepb.ServiceAttachment]{s, "serviceAttachments", "compute#serviceAttachment", "service attachment", func() *computepb.ServiceAttachment { return &computepb.ServiceAttachment{} }, s.prepareServiceAttachmentLocked}
}

func (s *Service) prepareServiceAttachmentLocked(project, scope string, a *computepb.ServiceAttachment) error {
	a.ConnectedEndpoints = nil
	if a.GetTargetService() == "" {
		a.TargetService = a.ProducerForwardingRule
	}
	if err := requireScopedRef(a.GetTargetService(), "forwardingRules", scope, "targetService"); err != nil {
		return err
	}
	target, _ := parseRef(a.GetTargetService())
	if target.Project != project {
		return status.Error(codes.InvalidArgument, "The producer forwarding rule must be in the service attachment's project.")
	}
	db, err := s.db(project)
	if err != nil {
		return err
	}
	producer, err := loadResource(s.rules, db, project, scope, target.Name)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(producer.GetLoadBalancingScheme(), "INTERNAL") {
		return status.Error(codes.InvalidArgument, "The producer forwarding rule must be an internal load balancer.")
	}
	a.ProducerForwardingRule = a.TargetService
	if a.GetConnectionPreference() != "ACCEPT_AUTOMATIC" && a.GetConnectionPreference() != "ACCEPT_MANUAL" {
		return status.Error(codes.InvalidArgument, "Specify ACCEPT_AUTOMATIC or ACCEPT_MANUAL for connectionPreference.")
	}
	if a.GetConnectionPreference() == "ACCEPT_AUTOMATIC" && (len(a.ConsumerAcceptLists) > 0 || len(a.ConsumerRejectLists) > 0) {
		return status.Error(codes.InvalidArgument, "Consumer lists require ACCEPT_MANUAL.")
	}
	if len(a.NatSubnets) == 0 {
		return status.Error(codes.InvalidArgument, "A service attachment needs at least one Private Service Connect NAT subnetwork.")
	}
	for _, link := range a.NatSubnets {
		if err := requireScopedRef(link, "subnetworks", scope, "natSubnets"); err != nil {
			return err
		}
		ref, _ := parseRef(link)
		subDB, err := s.db(ref.Project)
		if err != nil {
			return err
		}
		sub, err := loadResource(s.subnets, subDB, ref.Project, scope, ref.Name)
		if err != nil {
			return err
		}
		if sub.GetPurpose() != "PRIVATE_SERVICE_CONNECT" || sub.GetNetwork() != producer.GetNetwork() {
			return status.Error(codes.InvalidArgument, "A NAT subnetwork must have purpose PRIVATE_SERVICE_CONNECT and use the producer forwarding rule's network.")
		}
	}
	if a.EnableProxyProtocol == nil {
		a.EnableProxyProtocol = proto.Bool(false)
	}
	return nil
}

func isPSCRule(r *computepb.ForwardingRule) bool {
	target, _ := parseRef(r.GetTarget())
	return target.Collection == "serviceAttachments" || r.GetTarget() == "all-apis" || r.GetTarget() == "vpc-sc"
}

func (s *Service) preparePSCRuleLocked(project, scope string, r *computepb.ForwardingRule) error {
	if r.GetLoadBalancingScheme() != "" || r.GetBackendService() != "" ||
		r.GetAllPorts() || r.GetPortRange() != "" || len(r.GetPorts()) != 0 {
		return status.Error(codes.InvalidArgument, "A Private Service Connect endpoint cannot specify a load balancing scheme or ports.")
	}
	r.LoadBalancingScheme = proto.String("")
	if target, ok := parseRef(r.GetTarget()); ok {
		if target.Scope != scope || scope == "global" {
			return status.Error(codes.InvalidArgument, "The forwarding rule and service attachment must be in the same region.")
		}
		if strings.Contains(r.GetIPAddress(), "/") {
			addr, err := s.pscAddressLocked(project, scope, r.GetIPAddress())
			if err != nil {
				return err
			}
			r.IPAddress = addr.Address
			if r.GetSubnetwork() == "" {
				r.Subnetwork = addr.Subnetwork
			}
		}
		// PSC endpoints use a regular frontend subnet and do not need a proxy-only subnet.
		r.LoadBalancingScheme = proto.String("INTERNAL")
		err := s.prepareRegionalFrontendLocked(project, scope, r, true)
		r.LoadBalancingScheme = proto.String("")
		if err != nil {
			return err
		}
		attachment, err := s.pscAttachmentLocked(target)
		if err != nil {
			return err
		}
		r.PscConnectionId = r.Id
		r.PscConnectionStatus = proto.String(pscStatus(project, r.GetNetwork(), attachment))
		return nil
	}
	if scope != "global" || r.GetNetwork() == "" {
		return status.Error(codes.InvalidArgument, "A Google APIs bundle needs a global forwarding rule and a network.")
	}
	if strings.Contains(r.GetIPAddress(), "/") {
		addr, err := s.pscAddressLocked(project, scope, r.GetIPAddress())
		if err != nil {
			return err
		}
		r.IPAddress = addr.Address
	}
	if ip, err := netip.ParseAddr(r.GetIPAddress()); err != nil || !ip.Is4() {
		return status.Error(codes.InvalidArgument, "A Google APIs bundle needs an IPv4 address.")
	}
	r.PscConnectionStatus = proto.String("ACCEPTED")
	return nil
}

func (s *Service) pscAddressLocked(project, scope, link string) (*computepb.Address, error) {
	ref, ok := parseRef(canonical(project, link))
	if !ok || ref.Scope != scope || ref.Collection != "addresses" {
		return nil, status.Error(codes.InvalidArgument, "Use an internal address in the forwarding rule's scope.")
	}
	db, err := s.db(ref.Project)
	if err != nil {
		return nil, err
	}
	c := s.regionAddrs
	if scope == "global" {
		c = s.addresses
	}
	addr, err := loadResource(c, db, ref.Project, scope, ref.Name)
	if err != nil {
		return nil, err
	}
	if addr.GetAddressType() != "INTERNAL" {
		return nil, status.Error(codes.InvalidArgument, "Use an internal address for the Private Service Connect endpoint.")
	}
	return addr, nil
}

func (s *Service) pscAttachmentLocked(target ref) (*computepb.ServiceAttachment, error) {
	db, err := s.db(target.Project)
	if err != nil {
		return nil, err
	}
	return loadResource(s.serviceAttachments(), db, target.Project, target.Scope, target.Name)
}

func pscStatus(project, network string, attachment *computepb.ServiceAttachment) string {
	if attachment.GetConnectionPreference() == "ACCEPT_AUTOMATIC" {
		return "ACCEPTED"
	}
	matches := func(value string) bool {
		return value != "" && (value == project || value == gcplocal.ProjectNumber(project) ||
			value == "projects/"+project || value == network || value == relative(network))
	}
	if slices.ContainsFunc(attachment.ConsumerRejectLists, matches) {
		return "REJECTED"
	}
	for _, consumer := range attachment.ConsumerAcceptLists {
		if matches(consumer.GetProjectIdOrNum()) || matches(consumer.GetNetworkUrl()) {
			return "ACCEPTED"
		}
	}
	return "PENDING"
}

// pscBackend connects the consumer listener to the producer's existing TCP
// listener, preserving the producer's application protocol and TLS session.
func (s *Service) pscBackend(rule *computepb.ForwardingRule, target ref) (lbEndpoint, func(), string) {
	s.mu.Lock()
	attachment, err := s.pscAttachmentLocked(target)
	s.mu.Unlock()
	consumer, _ := parseRef(rule.GetSelfLink())
	if err != nil || pscStatus(consumer.Project, rule.GetNetwork(), attachment) != "ACCEPTED" {
		return lbEndpoint{}, nil, ""
	}
	s.lbMu.Lock()
	producer := s.listeners[attachment.GetTargetService()]
	s.lbMu.Unlock()
	if producer == nil || producer.protocol == "udp" {
		return lbEndpoint{}, nil, ""
	}
	return lbEndpoint{addr: net.JoinHostPort(localIP, portString(int32(producer.port)))}, func() {}, ""
}

func (s *Service) getForwardingRule(project, region, name string) (*computepb.ForwardingRule, error) {
	rule, err := s.rules.get(project, region, name)
	if err != nil {
		return nil, err
	}
	if err := s.refreshPSCStatuses(project, []*computepb.ForwardingRule{rule}); err != nil {
		return nil, err
	}
	return rule, nil
}

func (s *Service) refreshPSCStatuses(project string, rules []*computepb.ForwardingRule) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rule := range rules {
		t, ok := parseRef(rule.GetTarget())
		if !ok || t.Collection != "serviceAttachments" {
			continue
		}
		attachment, err := s.pscAttachmentLocked(t)
		if status.Code(err) == codes.NotFound {
			rule.PscConnectionStatus = proto.String("CLOSED")
		} else if err != nil {
			return err
		} else {
			rule.PscConnectionStatus = proto.String(pscStatus(project, rule.GetNetwork(), attachment))
		}
	}
	return nil
}

func (s *Service) serviceAttachmentEndpoints(a *computepb.ServiceAttachment) error {
	if a == nil {
		return nil
	}
	projects, err := gcplocal.ListProjects(s.stateDir)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, project := range projects {
		db, err := s.db(project)
		if err != nil {
			return err
		}
		rules, err := s.rules.listLocked(db, scopeOf(resourceName(a.GetRegion())))
		if err != nil {
			return err
		}
		for _, rule := range rules {
			if rule.GetTarget() == a.GetSelfLink() {
				a.ConnectedEndpoints = append(a.ConnectedEndpoints, &computepb.ServiceAttachmentConnectedEndpoint{
					Endpoint: rule.SelfLink, PscConnectionId: rule.PscConnectionId,
					Status: proto.String(pscStatus(project, rule.GetNetwork(), a)),
				})
			}
		}
	}
	return nil
}
