package compute

// VPC control-plane resources include networks, peerings, subnetworks,
// classic firewalls, Cloud Routers, routes and regional addresses. Load
// balancer listeners and PSC endpoints use the separate local data plane.

import (
	"context"
	"encoding/binary"
	"hash/fnv"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

func prepareNetwork(_, _ string, n *computepb.Network) error {
	if n.IPv4Range != nil {
		prefix, err := netip.ParsePrefix(n.GetIPv4Range())
		if err != nil || !prefix.Addr().Is4() || prefix != prefix.Masked() || prefix.Bits() > 29 {
			return status.Errorf(codes.InvalidArgument, "Invalid value for field 'resource.IPv4Range': '%s'.", n.GetIPv4Range())
		}
		if n.GetAutoCreateSubnetworks() {
			return status.Error(codes.InvalidArgument, "IPv4Range and autoCreateSubnetworks cannot both be specified.")
		}
		n.AutoCreateSubnetworks = proto.Bool(false)
	}
	if n.AutoCreateSubnetworks == nil {
		n.AutoCreateSubnetworks = proto.Bool(true) // the API's default
	}
	if n.RoutingConfig == nil {
		n.RoutingConfig = &computepb.NetworkRoutingConfig{}
	}
	def(&n.RoutingConfig.RoutingMode, "REGIONAL")
	if n.Mtu == nil || n.GetMtu() == 0 {
		n.Mtu = proto.Int32(1460)
	}
	def(&n.NetworkFirewallPolicyEnforcementOrder, "AFTER_CLASSIC_FIREWALL")
	return nil
}

func prepareSubnetwork(_, _ string, s *computepb.Subnetwork) error {
	if s.GetNetwork() == "" {
		return status.Error(codes.InvalidArgument, "The subnetwork needs a network.")
	}
	prefix, err := netip.ParsePrefix(s.GetIpCidrRange())
	if err != nil || !prefix.Addr().Is4() || prefix.Bits() > 29 {
		return status.Errorf(codes.InvalidArgument, "Invalid IPCidrRange: %q. Use an IPv4 range of /29 or larger, like 10.0.0.0/24.", s.GetIpCidrRange())
	}
	if prefix.Masked() != prefix {
		return status.Errorf(codes.InvalidArgument, "Invalid IPCidrRange: %q has bits set past its prefix length; use %s.", s.GetIpCidrRange(), prefix.Masked())
	}
	s.GatewayAddress = proto.String(prefix.Addr().Next().String())
	for _, r := range s.SecondaryIpRanges {
		if p, err := netip.ParsePrefix(r.GetIpCidrRange()); err != nil || !p.Addr().Is4() || p.Masked() != p {
			return status.Errorf(codes.InvalidArgument, "Invalid secondary range %s: %q.", r.GetRangeName(), r.GetIpCidrRange())
		}
	}
	def(&s.StackType, "IPV4_ONLY")
	def(&s.Purpose, "PRIVATE")
	def(&s.PrivateIpv6GoogleAccess, "DISABLE_GOOGLE_ACCESS")
	if s.PrivateIpGoogleAccess == nil {
		s.PrivateIpGoogleAccess = proto.Bool(false)
	}
	return nil
}

func prepareFirewall(_, _ string, f *computepb.Firewall) error {
	if f.GetNetwork() == "" {
		f.Network = proto.String("global/networks/default")
	}
	if len(f.Allowed) == 0 && len(f.Denied) == 0 {
		return status.Error(codes.InvalidArgument, "The firewall rule needs allowed or denied.")
	}
	if len(f.Allowed) > 0 && len(f.Denied) > 0 {
		return status.Error(codes.InvalidArgument, "A firewall rule takes allowed or denied, not both.")
	}
	def(&f.Direction, "INGRESS")
	if f.Priority == nil {
		f.Priority = proto.Int32(1000)
	}
	if f.Disabled == nil {
		f.Disabled = proto.Bool(false)
	}
	if f.LogConfig == nil {
		f.LogConfig = &computepb.FirewallLogConfig{Enable: proto.Bool(false)}
	}
	switch {
	case f.GetDirection() == "INGRESS" && len(f.SourceRanges) == 0 && len(f.SourceTags) == 0 && len(f.SourceServiceAccounts) == 0:
		f.SourceRanges = []string{"0.0.0.0/0"} // the API's default for ingress
	case f.GetDirection() == "EGRESS" && len(f.DestinationRanges) == 0:
		f.DestinationRanges = []string{"0.0.0.0/0"}
	}
	return nil
}

func prepareRouter(_, _ string, r *computepb.Router) error {
	if r.GetNetwork() == "" {
		return status.Error(codes.InvalidArgument, "The router needs a network.")
	}
	if r.Bgp != nil {
		def(&r.Bgp.AdvertiseMode, "DEFAULT")
		if r.Bgp.KeepaliveInterval == nil {
			r.Bgp.KeepaliveInterval = proto.Uint32(20)
		}
	}
	for _, n := range r.Nats {
		if n.GetName() == "" {
			return status.Error(codes.InvalidArgument, "Each NAT on a router needs a name.")
		}
		def(&n.NatIpAllocateOption, "AUTO_ONLY")
		def(&n.SourceSubnetworkIpRangesToNat, "ALL_SUBNETWORKS_ALL_IP_RANGES")
		defInt(&n.UdpIdleTimeoutSec, 30)
		defInt(&n.IcmpIdleTimeoutSec, 30)
		defInt(&n.TcpEstablishedIdleTimeoutSec, 1200)
		defInt(&n.TcpTransitoryIdleTimeoutSec, 30)
		defInt(&n.TcpTimeWaitTimeoutSec, 120)
		if len(n.EndpointTypes) == 0 {
			n.EndpointTypes = []string{"ENDPOINT_TYPE_VM"}
		}
		if n.EnableEndpointIndependentMapping == nil && !n.GetEnableDynamicPortAllocation() {
			n.EnableEndpointIndependentMapping = proto.Bool(true)
		}
		def(&n.AutoNetworkTier, "PREMIUM")
	}
	return nil
}

func defInt(field **int32, v int32) {
	if *field == nil || **field == 0 {
		*field = proto.Int32(v)
	}
}

func prepareRoute(_, _ string, r *computepb.Route) error {
	if r.GetNetwork() == "" {
		return status.Error(codes.InvalidArgument, "The route needs a network.")
	}
	if _, err := netip.ParsePrefix(r.GetDestRange()); err != nil {
		return status.Errorf(codes.InvalidArgument, "Invalid destRange: %q.", r.GetDestRange())
	}
	if r.Priority == nil {
		r.Priority = proto.Uint32(1000)
	}
	def(&r.RouteType, "STATIC")
	return nil
}

// prepareRegionalAddress gives an internal address an IP from its
// subnetwork, and an external one this machine's.
func (s *Service) prepareRegionalAddress(project, scope string, a *computepb.Address) error {
	def(&a.AddressType, "EXTERNAL")
	def(&a.NetworkTier, "PREMIUM")
	def(&a.IpVersion, "IPV4")
	def(&a.Status, "RESERVED")
	if a.GetAddressType() == "INTERNAL" {
		def(&a.Purpose, "GCE_ENDPOINT")
		if a.Address == nil {
			if a.GetSubnetwork() == "" {
				return status.Error(codes.InvalidArgument, "An internal address needs a subnetwork, or an address.")
			}
			ip, err := s.freeIPLocked(project, scope, a)
			if err != nil {
				return err
			}
			a.Address = proto.String(ip)
		}
	} else if a.Address == nil {
		a.Address = proto.String(localIP)
	}
	a.LabelFingerprint = proto.String(fingerprint(&computepb.Address{Labels: a.Labels}))
	return nil
}

// freeIPLocked picks the first IP in an address's subnetwork that no other
// address or forwarding rule in the region holds, after the gateway.
func (s *Service) freeIPLocked(project, scope string, a *computepb.Address) (string, error) {
	sn, ok := parseRef(canonical(project, a.GetSubnetwork()))
	if !ok {
		return "", status.Errorf(codes.InvalidArgument, "Invalid subnetwork %q.", a.GetSubnetwork())
	}
	db, err := s.db(sn.Project)
	if err != nil {
		return "", err
	}
	subnet, found, err := s.subnets.load(db, sn.Scope, sn.Name)
	if err != nil {
		return "", err
	}
	if !found {
		return "", notFound(sn.Project, sn.Scope, "subnetworks", sn.Name)
	}
	prefix := netip.MustParsePrefix(subnet.GetIpCidrRange())
	db, err = s.db(project)
	if err != nil {
		return "", err
	}
	used := map[string]bool{subnet.GetGatewayAddress(): true}
	if err := s.reserveNetworkIPsLocked(db, scope, used); err != nil {
		return "", err
	}
	if err := s.reserveVMIPsLocked(db, scope, canonical(project, a.GetSubnetwork()), used); err != nil {
		return "", err
	}
	return nextSubnetIP(prefix, used, sn.Name)
}

func (s *Service) reserveNetworkIPsLocked(db resourceReader, scope string, used map[string]bool) error {
	others, err := s.regionAddrs.listLocked(db, scope)
	if err != nil {
		return err
	}
	for _, o := range others {
		used[o.GetAddress()] = true
	}
	rules, err := s.rules.listLocked(db, scope)
	if err != nil {
		return err
	}
	for _, rule := range rules {
		used[rule.GetIPAddress()] = true
	}
	return nil
}

func nextSubnetIP(prefix netip.Prefix, used map[string]bool, subnet string) (string, error) {
	for ip := prefix.Addr().Next(); prefix.Contains(ip); ip = ip.Next() {
		if !used[ip.String()] && prefix.Contains(ip.Next()) { // the last IP is the broadcast one
			return ip.String(), nil
		}
	}
	return "", status.Errorf(codes.ResourceExhausted, "The subnetwork %s has no free addresses.", subnet)
}

// peeringRange is the internal range a global address for VPC peering (the
// range Google's services use, for private Cloud SQL say) is given.
func peeringRange(project, name string, prefixLength int32) string {
	h := fnv.New32a()
	h.Write([]byte(project + "/" + name))
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, h.Sum32())
	if prefixLength <= 0 || prefixLength > 24 {
		prefixLength = 16
	}
	addr := netip.AddrFrom4([4]byte{10, 64 + b[0]%64, b[1], 0})
	p, _ := addr.Prefix(int(prefixLength))
	return p.Addr().String()
}

// ---- Peering ----

// updatePeeringsLocked marks each peering ACTIVE when the other network has
// one back, and INACTIVE otherwise, as Compute does.
func (s *Service) updatePeeringsLocked(project string, n *computepb.Network) error {
	for _, p := range n.Peerings {
		state, detail := "INACTIVE", "Peering is waiting for the other network to peer back."
		if peer, ok := parseRef(canonical(project, p.GetNetwork())); ok {
			if db, err := s.db(peer.Project); err == nil {
				if other, found, err := s.networks.load(db, peer.Scope, peer.Name); err == nil && found {
					for _, back := range other.Peerings {
						if canonical(peer.Project, back.GetNetwork()) == n.GetSelfLink() {
							if err := s.validatePeeringLocked(project, n, other, p, back); err != nil {
								return err
							}
							state, detail = "ACTIVE", "[2026-01-01T00:00:00.000-00:00]: Connected."
						}
					}
				}
			}
		}
		p.State, p.StateDetails = proto.String(state), proto.String(detail)
	}
	return nil
}

// syncPeer refreshes the other side of a peering after this side changed.
func (s *Service) syncPeer(project, peerRef string) {
	peer, ok := parseRef(canonical(project, peerRef))
	if !ok || peer.Collection != "networks" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(peer.Project)
	if err != nil {
		return
	}
	other, found, err := s.networks.load(db, peer.Scope, peer.Name)
	if err != nil || !found {
		return
	}
	s.updatePeeringsLocked(peer.Project, other)
	s.networks.save(db, peer.Scope, other)
}

// ---- Services ----

type networks struct {
	computepb.UnimplementedNetworksServer
	s *Service
}

func (x *networks) Insert(_ context.Context, r *computepb.InsertNetworkRequest) (*computepb.Operation, error) {
	return x.s.insertNetwork(r.GetProject(), r.GetNetworkResource())
}
func (x *networks) Get(_ context.Context, r *computepb.GetNetworkRequest) (*computepb.Network, error) {
	items, err := x.s.readNetworks(r.GetProject(), r.GetNetwork())
	if err != nil {
		return nil, err
	}
	return items[0], nil
}
func (x *networks) List(_ context.Context, r *computepb.ListNetworksRequest) (*computepb.NetworkList, error) {
	items, err := x.s.readNetworks(r.GetProject(), "")
	return &computepb.NetworkList{Kind: proto.String("compute#networkList"), Items: items}, err
}
func (x *networks) Delete(_ context.Context, r *computepb.DeleteNetworkRequest) (*computepb.Operation, error) {
	return x.s.deleteNetwork(r.GetProject(), r.GetNetwork())
}
func (x *networks) Patch(_ context.Context, r *computepb.PatchNetworkRequest) (*computepb.Operation, error) {
	return x.s.networks.change(r.GetProject(), "", r.GetNetwork(), "patch", func(n *computepb.Network) error {
		in := r.GetNetworkResource()
		if in == nil {
			return status.Error(codes.InvalidArgument, "The request needs a network.")
		}
		if in.AutoCreateSubnetworks != nil && in.GetAutoCreateSubnetworks() != n.GetAutoCreateSubnetworks() {
			return status.Error(codes.InvalidArgument, "Use switchToCustomMode to change the subnet creation mode.")
		}
		if in.IPv4Range != nil && in.GetIPv4Range() != n.GetIPv4Range() {
			return status.Error(codes.InvalidArgument, "The network IPv4Range cannot be changed.")
		}
		if in.Description != nil {
			n.Description = in.Description
		}
		if in.RoutingConfig != nil {
			if n.RoutingConfig == nil {
				n.RoutingConfig = &computepb.NetworkRoutingConfig{}
			}
			mergePatch(n.RoutingConfig.ProtoReflect(), in.RoutingConfig.ProtoReflect())
		}
		if in.Mtu != nil {
			n.Mtu = in.Mtu
		}
		if in.NetworkFirewallPolicyEnforcementOrder != nil {
			n.NetworkFirewallPolicyEnforcementOrder = in.NetworkFirewallPolicyEnforcementOrder
		}
		return nil
	})
}
func (x *networks) AddPeering(_ context.Context, r *computepb.AddPeeringNetworkRequest) (*computepb.Operation, error) {
	req := r.GetNetworksAddPeeringRequestResource()
	p := req.GetNetworkPeering()
	if p == nil { // the older form: name and peerNetwork at the top
		p = &computepb.NetworkPeering{Name: req.Name, Network: req.PeerNetwork, ExchangeSubnetRoutes: proto.Bool(true)}
	}
	if p.GetName() == "" || p.GetNetwork() == "" {
		return nil, status.Error(codes.InvalidArgument, "A peering needs a name and a network.")
	}
	op, err := x.s.networks.change(r.GetProject(), "", r.GetNetwork(), "addPeering", func(n *computepb.Network) error {
		for _, existing := range n.Peerings {
			if existing.GetName() == p.GetName() {
				return status.Errorf(codes.AlreadyExists, "The network %s already has a peering named %s.", n.GetName(), p.GetName())
			}
		}
		peering := proto.Clone(p).(*computepb.NetworkPeering)
		if peering.ExchangeSubnetRoutes == nil {
			peering.ExchangeSubnetRoutes = proto.Bool(true)
		}
		for _, f := range []**bool{&peering.ImportCustomRoutes, &peering.ExportCustomRoutes, &peering.ImportSubnetRoutesWithPublicIp} {
			if *f == nil {
				*f = proto.Bool(false)
			}
		}
		if peering.ExportSubnetRoutesWithPublicIp == nil {
			peering.ExportSubnetRoutesWithPublicIp = proto.Bool(true)
		}
		def(&peering.StackType, "IPV4_ONLY")
		def(&peering.UpdateStrategy, "INDEPENDENT")
		n.Peerings = append(n.Peerings, peering)
		return x.s.updatePeeringsLocked(r.GetProject(), n)
	})
	if err == nil {
		x.s.syncPeer(r.GetProject(), p.GetNetwork())
	}
	return op, err
}
func (x *networks) RemovePeering(_ context.Context, r *computepb.RemovePeeringNetworkRequest) (*computepb.Operation, error) {
	var peer string
	op, err := x.s.networks.change(r.GetProject(), "", r.GetNetwork(), "removePeering", func(n *computepb.Network) error {
		name := r.GetNetworksRemovePeeringRequestResource().GetName()
		for i, p := range n.Peerings {
			if p.GetName() == name {
				peer = p.GetNetwork()
				n.Peerings = append(n.Peerings[:i], n.Peerings[i+1:]...)
				return nil
			}
		}
		return status.Errorf(codes.NotFound, "The network %s has no peering named %s.", n.GetName(), name)
	})
	if err == nil {
		x.s.syncPeer(r.GetProject(), peer)
	}
	return op, err
}
func (x *networks) UpdatePeering(_ context.Context, r *computepb.UpdatePeeringNetworkRequest) (*computepb.Operation, error) {
	var peer string
	op, err := x.s.networks.change(r.GetProject(), "", r.GetNetwork(), "updatePeering", func(n *computepb.Network) error {
		upd := r.GetNetworksUpdatePeeringRequestResource().GetNetworkPeering()
		for _, p := range n.Peerings {
			if p.GetName() == upd.GetName() {
				peer = p.GetNetwork()
				if upd.Network != nil && canonical(r.GetProject(), upd.GetNetwork()) != peer {
					return status.Error(codes.InvalidArgument, "The peer network cannot be changed.")
				}
				mergePatch(p.ProtoReflect(), upd.ProtoReflect())
				return x.s.updatePeeringsLocked(r.GetProject(), n)
			}
		}
		return status.Errorf(codes.NotFound, "The network %s has no peering named %s.", n.GetName(), upd.GetName())
	})
	if err == nil {
		x.s.syncPeer(r.GetProject(), peer)
	}
	return op, err
}

type subnetworks struct {
	computepb.UnimplementedSubnetworksServer
	s *Service
}

func (x *subnetworks) Insert(_ context.Context, r *computepb.InsertSubnetworkRequest) (*computepb.Operation, error) {
	return x.s.subnets.insert(r.GetProject(), r.GetRegion(), r.GetSubnetworkResource())
}
func (x *subnetworks) Get(_ context.Context, r *computepb.GetSubnetworkRequest) (*computepb.Subnetwork, error) {
	return x.s.subnets.get(r.GetProject(), r.GetRegion(), r.GetSubnetwork())
}
func (x *subnetworks) List(_ context.Context, r *computepb.ListSubnetworksRequest) (*computepb.SubnetworkList, error) {
	items, err := x.s.subnets.list(r.GetProject(), r.GetRegion())
	return &computepb.SubnetworkList{Kind: proto.String("compute#subnetworkList"), Items: items}, err
}
func (x *subnetworks) Delete(_ context.Context, r *computepb.DeleteSubnetworkRequest) (*computepb.Operation, error) {
	return x.s.subnets.delete(r.GetProject(), r.GetRegion(), r.GetSubnetwork())
}
func (x *subnetworks) Patch(ctx context.Context, r *computepb.PatchSubnetworkRequest) (*computepb.Operation, error) {
	return x.s.subnets.patch(ctx, r.GetProject(), r.GetRegion(), r.GetSubnetwork(), r.GetSubnetworkResource())
}
func (x *subnetworks) SetPrivateIpGoogleAccess(_ context.Context, r *computepb.SetPrivateIpGoogleAccessSubnetworkRequest) (*computepb.Operation, error) {
	return x.s.subnets.change(r.GetProject(), r.GetRegion(), r.GetSubnetwork(), "setPrivateIpGoogleAccess", func(sn *computepb.Subnetwork) error {
		sn.PrivateIpGoogleAccess = proto.Bool(r.GetSubnetworksSetPrivateIpGoogleAccessRequestResource().GetPrivateIpGoogleAccess())
		return nil
	})
}
func (x *subnetworks) ExpandIpCidrRange(_ context.Context, r *computepb.ExpandIpCidrRangeSubnetworkRequest) (*computepb.Operation, error) {
	return x.s.subnets.change(r.GetProject(), r.GetRegion(), r.GetSubnetwork(), "expandIpCidrRange", func(sn *computepb.Subnetwork) error {
		old := netip.MustParsePrefix(sn.GetIpCidrRange())
		wider, err := netip.ParsePrefix(r.GetSubnetworksExpandIpCidrRangeRequestResource().GetIpCidrRange())
		if err != nil || !wider.Addr().Is4() || wider != wider.Masked() || wider.Bits() >= old.Bits() || !wider.Contains(old.Addr()) {
			return status.Errorf(codes.InvalidArgument, "The new range must be wider than %s and contain it.", old)
		}
		sn.IpCidrRange = proto.String(wider.String())
		return nil
	})
}

type firewalls struct {
	computepb.UnimplementedFirewallsServer
	s *Service
}

func (x *firewalls) Insert(_ context.Context, r *computepb.InsertFirewallRequest) (*computepb.Operation, error) {
	return x.s.firewalls.insert(r.GetProject(), "", r.GetFirewallResource())
}
func (x *firewalls) Get(_ context.Context, r *computepb.GetFirewallRequest) (*computepb.Firewall, error) {
	return x.s.firewalls.get(r.GetProject(), "", r.GetFirewall())
}
func (x *firewalls) List(_ context.Context, r *computepb.ListFirewallsRequest) (*computepb.FirewallList, error) {
	items, err := x.s.firewalls.list(r.GetProject(), "")
	return &computepb.FirewallList{Kind: proto.String("compute#firewallList"), Items: items}, err
}
func (x *firewalls) Delete(_ context.Context, r *computepb.DeleteFirewallRequest) (*computepb.Operation, error) {
	return x.s.firewalls.delete(r.GetProject(), "", r.GetFirewall())
}
func (x *firewalls) Patch(ctx context.Context, r *computepb.PatchFirewallRequest) (*computepb.Operation, error) {
	return x.s.firewalls.patch(ctx, r.GetProject(), "", r.GetFirewall(), r.GetFirewallResource())
}
func (x *firewalls) Update(_ context.Context, r *computepb.UpdateFirewallRequest) (*computepb.Operation, error) {
	return x.s.firewalls.update(r.GetProject(), "", r.GetFirewall(), r.GetFirewallResource(), false)
}

type routers struct {
	computepb.UnimplementedRoutersServer
	s *Service
}

func (x *routers) Insert(_ context.Context, r *computepb.InsertRouterRequest) (*computepb.Operation, error) {
	return x.s.routers.insert(r.GetProject(), r.GetRegion(), r.GetRouterResource())
}
func (x *routers) Get(_ context.Context, r *computepb.GetRouterRequest) (*computepb.Router, error) {
	return x.s.routers.get(r.GetProject(), r.GetRegion(), r.GetRouter())
}
func (x *routers) List(_ context.Context, r *computepb.ListRoutersRequest) (*computepb.RouterList, error) {
	items, err := x.s.routers.list(r.GetProject(), r.GetRegion())
	return &computepb.RouterList{Kind: proto.String("compute#routerList"), Items: items}, err
}
func (x *routers) Delete(_ context.Context, r *computepb.DeleteRouterRequest) (*computepb.Operation, error) {
	return x.s.routers.delete(r.GetProject(), r.GetRegion(), r.GetRouter())
}
func (x *routers) Patch(ctx context.Context, r *computepb.PatchRouterRequest) (*computepb.Operation, error) {
	return x.s.routers.patch(ctx, r.GetProject(), r.GetRegion(), r.GetRouter(), r.GetRouterResource())
}
func (x *routers) Update(_ context.Context, r *computepb.UpdateRouterRequest) (*computepb.Operation, error) {
	return x.s.routers.update(r.GetProject(), r.GetRegion(), r.GetRouter(), r.GetRouterResource(), false)
}

type routes struct {
	computepb.UnimplementedRoutesServer
	s *Service
}

func (x *routes) Insert(_ context.Context, r *computepb.InsertRouteRequest) (*computepb.Operation, error) {
	return x.s.routes.insert(r.GetProject(), "", r.GetRouteResource())
}
func (x *routes) Get(_ context.Context, r *computepb.GetRouteRequest) (*computepb.Route, error) {
	return x.s.routes.get(r.GetProject(), "", r.GetRoute())
}
func (x *routes) List(_ context.Context, r *computepb.ListRoutesRequest) (*computepb.RouteList, error) {
	items, err := x.s.routes.list(r.GetProject(), "")
	return &computepb.RouteList{Kind: proto.String("compute#routeList"), Items: items}, err
}
func (x *routes) Delete(_ context.Context, r *computepb.DeleteRouteRequest) (*computepb.Operation, error) {
	return x.s.routes.delete(r.GetProject(), "", r.GetRoute())
}

type addresses struct {
	computepb.UnimplementedAddressesServer
	s *Service
}

func (x *addresses) Insert(_ context.Context, r *computepb.InsertAddressRequest) (*computepb.Operation, error) {
	return x.s.regionAddrs.insert(r.GetProject(), r.GetRegion(), r.GetAddressResource())
}
func (x *addresses) Get(_ context.Context, r *computepb.GetAddressRequest) (*computepb.Address, error) {
	return x.s.regionAddrs.get(r.GetProject(), r.GetRegion(), r.GetAddress())
}
func (x *addresses) List(_ context.Context, r *computepb.ListAddressesRequest) (*computepb.AddressList, error) {
	items, err := x.s.regionAddrs.list(r.GetProject(), r.GetRegion())
	return &computepb.AddressList{Kind: proto.String("compute#addressList"), Items: items}, err
}
func (x *addresses) Delete(_ context.Context, r *computepb.DeleteAddressRequest) (*computepb.Operation, error) {
	return x.s.regionAddrs.delete(r.GetProject(), r.GetRegion(), r.GetAddress())
}
func (x *addresses) SetLabels(_ context.Context, r *computepb.SetLabelsAddressRequest) (*computepb.Operation, error) {
	return x.s.regionAddrs.change(r.GetProject(), r.GetRegion(), r.GetResource(), "setLabels", func(a *computepb.Address) error {
		a.Labels = r.GetRegionSetLabelsRequestResource().GetLabels()
		a.LabelFingerprint = proto.String(fingerprint(&computepb.Address{Labels: a.Labels}))
		return nil
	})
}

// ---- Regions, zones and the project ----

// regionZones lists Google Cloud's regions and their zones.
var regionZones = map[string][]string{
	"africa-south1": {"a", "b", "c"}, "asia-east1": {"a", "b", "c"}, "asia-east2": {"a", "b", "c"},
	"asia-northeast1": {"a", "b", "c"}, "asia-northeast2": {"a", "b", "c"}, "asia-northeast3": {"a", "b", "c"},
	"asia-south1": {"a", "b", "c"}, "asia-south2": {"a", "b", "c"}, "asia-southeast1": {"a", "b", "c"},
	"asia-southeast2": {"a", "b", "c"}, "australia-southeast1": {"a", "b", "c"}, "australia-southeast2": {"a", "b", "c"},
	"europe-central2": {"a", "b", "c"}, "europe-north1": {"a", "b", "c"}, "europe-north2": {"a", "b", "c"},
	"europe-southwest1": {"a", "b", "c"}, "europe-west1": {"b", "c", "d"}, "europe-west2": {"a", "b", "c"},
	"europe-west3": {"a", "b", "c"}, "europe-west4": {"a", "b", "c"}, "europe-west6": {"a", "b", "c"},
	"europe-west8": {"a", "b", "c"}, "europe-west9": {"a", "b", "c"}, "europe-west10": {"a", "b", "c"},
	"europe-west12": {"a", "b", "c"}, "me-central1": {"a", "b", "c"}, "me-central2": {"a", "b", "c"},
	"me-west1": {"a", "b", "c"}, "northamerica-northeast1": {"a", "b", "c"}, "northamerica-northeast2": {"a", "b", "c"},
	"northamerica-south1": {"a", "b", "c"}, "southamerica-east1": {"a", "b", "c"}, "southamerica-west1": {"a", "b", "c"},
	"us-central1": {"a", "b", "c", "f"}, "us-east1": {"b", "c", "d"}, "us-east4": {"a", "b", "c"},
	"us-east5": {"a", "b", "c"}, "us-south1": {"a", "b", "c"}, "us-west1": {"a", "b", "c"},
	"us-west2": {"a", "b", "c"}, "us-west3": {"a", "b", "c"}, "us-west4": {"a", "b", "c"},
}

func regionResource(project, name string) *computepb.Region {
	r := &computepb.Region{
		Kind: proto.String("compute#region"), Name: proto.String(name), Status: proto.String("UP"),
		Id:       proto.Uint64(uint64(fnvSum(name))),
		SelfLink: proto.String(linkPrefix + "projects/" + project + "/regions/" + name),
	}
	for _, z := range regionZones[name] {
		r.Zones = append(r.Zones, linkPrefix+"projects/"+project+"/zones/"+name+"-"+z)
	}
	return r
}

func zoneResource(project, region, zone string) *computepb.Zone {
	name := region + "-" + zone
	return &computepb.Zone{
		Kind: proto.String("compute#zone"), Name: proto.String(name), Status: proto.String("UP"),
		Id:       proto.Uint64(uint64(fnvSum(name))),
		Region:   proto.String(linkPrefix + "projects/" + project + "/regions/" + region),
		SelfLink: proto.String(linkPrefix + "projects/" + project + "/zones/" + name),
	}
}

func fnvSum(s string) uint32 {
	h := fnv.New32a()
	h.Write([]byte(s))
	return h.Sum32()
}

func sortedRegions() []string {
	var names []string
	for r := range regionZones {
		names = append(names, r)
	}
	sort.Strings(names)
	return names
}

type regions struct {
	computepb.UnimplementedRegionsServer
}

func (regions) Get(_ context.Context, r *computepb.GetRegionRequest) (*computepb.Region, error) {
	if err := checkProject(r.GetProject()); err != nil {
		return nil, err
	}
	if _, ok := regionZones[r.GetRegion()]; !ok {
		return nil, notFound(r.GetProject(), "regions", "", r.GetRegion())
	}
	return regionResource(r.GetProject(), r.GetRegion()), nil
}
func (regions) List(_ context.Context, r *computepb.ListRegionsRequest) (*computepb.RegionList, error) {
	if err := checkProject(r.GetProject()); err != nil {
		return nil, err
	}
	out := &computepb.RegionList{Kind: proto.String("compute#regionList")}
	for _, name := range sortedRegions() {
		out.Items = append(out.Items, regionResource(r.GetProject(), name))
	}
	return out, nil
}

type zones struct {
	computepb.UnimplementedZonesServer
}

func (zones) Get(_ context.Context, r *computepb.GetZoneRequest) (*computepb.Zone, error) {
	if err := checkProject(r.GetProject()); err != nil {
		return nil, err
	}
	i := strings.LastIndex(r.GetZone(), "-")
	if i > 0 {
		for _, z := range regionZones[r.GetZone()[:i]] {
			if z == r.GetZone()[i+1:] {
				return zoneResource(r.GetProject(), r.GetZone()[:i], z), nil
			}
		}
	}
	return nil, notFound(r.GetProject(), "zones", "", r.GetZone())
}

// List lists every zone. A filter (data "google_compute_zones" sends
// status = UP and region = ...) narrows it by region.
func (zones) List(_ context.Context, r *computepb.ListZonesRequest) (*computepb.ZoneList, error) {
	if err := checkProject(r.GetProject()); err != nil {
		return nil, err
	}
	out := &computepb.ZoneList{Kind: proto.String("compute#zoneList")}
	only := ""
	if m := regionInFilter.FindStringSubmatch(r.GetFilter()); m != nil {
		only = m[1]
	}
	for _, region := range sortedRegions() {
		if only != "" && region != only {
			continue
		}
		for _, z := range regionZones[region] {
			out.Items = append(out.Items, zoneResource(r.GetProject(), region, z))
		}
	}
	return out, nil
}

// regionInFilter finds the region in a zone list filter, which names it by
// URL: region eq ".*/regions/europe-west1" or (region = "…/regions/x").
var regionInFilter = regexp.MustCompile(`regions/([a-z0-9-]+)`)

type projects struct {
	computepb.UnimplementedProjectsServer
	s *Service
}

// Get returns the project's Compute settings: data
// "google_compute_default_service_account" reads its default service account.
func (x projects) Get(_ context.Context, r *computepb.GetProjectRequest) (*computepb.Project, error) {
	if err := checkProject(r.GetProject()); err != nil {
		return nil, err
	}
	// Opening the project's state makes its number known, so the default
	// service account it names can be looked up next.
	x.s.mu.Lock()
	db, err := x.s.db(r.GetProject())
	var isHost bool
	if err == nil {
		isHost, _, err = sharedVPC(db)
	}
	x.s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	xpnStatus := "UNSPECIFIED_XPN_PROJECT_STATUS"
	if isHost {
		xpnStatus = "HOST"
	}
	number := gcplocal.ProjectNumber(r.GetProject())
	id, _ := strconv.ParseUint(number, 10, 64)
	return &computepb.Project{
		Kind: proto.String("compute#project"), Name: proto.String(r.GetProject()), Id: proto.Uint64(id),
		DefaultServiceAccount: proto.String(number + "-compute@developer.gserviceaccount.com"),
		DefaultNetworkTier:    proto.String("PREMIUM"),
		XpnProjectStatus:      proto.String(xpnStatus),
		SelfLink:              proto.String(linkPrefix + "projects/" + r.GetProject()),
		CommonInstanceMetadata: &computepb.Metadata{Kind: proto.String("compute#metadata"),
			Fingerprint: proto.String(fingerprint(&computepb.Metadata{}))},
	}, nil
}
