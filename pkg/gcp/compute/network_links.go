package compute

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func (s *Service) prepareVpnGatewayLocked(project, scope string, g *computepb.VpnGateway) error {
	if err := requireScopedRef(g.GetNetwork(), "networks", "global", "network"); err != nil {
		return err
	}
	def(&g.StackType, "IPV4_ONLY")
	def(&g.GatewayIpVersion, "IPV4")
	if len(g.VpnInterfaces) == 0 {
		id := fnvSum(project + "/" + scope + "/" + g.GetName())
		for i := uint32(0); i < 2; i++ {
			ip := fmt.Sprintf("198.18.%d.%d", (id>>8)&255, (id+i)&255)
			g.VpnInterfaces = append(g.VpnInterfaces, &computepb.VpnGatewayVpnGatewayInterface{Id: proto.Uint32(i), IpAddress: proto.String(ip)})
		}
	}
	if len(g.VpnInterfaces) != 2 {
		return status.Error(codes.InvalidArgument, "An HA VPN gateway requires two interfaces.")
	}
	g.LabelFingerprint = proto.String(fingerprint(&computepb.VpnGateway{Labels: g.Labels}))
	return nil
}

func (s *Service) prepareTargetVpnGatewayLocked(_, _ string, g *computepb.TargetVpnGateway) error {
	def(&g.Status, "READY")
	return requireScopedRef(g.GetNetwork(), "networks", "global", "network")
}

func (s *Service) prepareExternalVpnGatewayLocked(_, _ string, g *computepb.ExternalVpnGateway) error {
	count := map[string]int{"SINGLE_IP_INTERNALLY_REDUNDANT": 1, "TWO_IPS_REDUNDANCY": 2, "FOUR_IPS_REDUNDANCY": 4}[g.GetRedundancyType()]
	if count == 0 || len(g.Interfaces) != count {
		return status.Error(codes.InvalidArgument, "The external VPN gateway interfaces must match its redundancy type.")
	}
	seen := make(map[uint32]bool)
	for _, iface := range g.Interfaces {
		ip, err := netip.ParseAddr(iface.GetIpAddress())
		if err != nil || !ip.Is4() || int(iface.GetId()) >= count || seen[iface.GetId()] {
			return status.Error(codes.InvalidArgument, "Invalid external VPN gateway interface.")
		}
		seen[iface.GetId()] = true
	}
	return nil
}

func (s *Service) vpnTunnels() collection[*computepb.VpnTunnel] {
	return collection[*computepb.VpnTunnel]{s, "vpnTunnels", "compute#vpnTunnel", "VPN tunnel", func() *computepb.VpnTunnel { return &computepb.VpnTunnel{} }, s.prepareVpnTunnelLocked}
}

func (s *Service) prepareVpnTunnelLocked(project, scope string, t *computepb.VpnTunnel) error {
	if (t.GetVpnGateway() == "") == (t.GetTargetVpnGateway() == "") {
		return status.Error(codes.InvalidArgument, "Specify exactly one VPN gateway or target VPN gateway.")
	}
	if t.GetSharedSecret() == "" {
		return status.Error(codes.InvalidArgument, "A VPN tunnel requires a shared secret.")
	}
	if t.IkeVersion == nil {
		t.IkeVersion = proto.Int32(2)
	}
	if t.GetIkeVersion() != 1 && t.GetIkeVersion() != 2 {
		return status.Error(codes.InvalidArgument, "IKE version must be 1 or 2.")
	}
	if t.GetVpnGateway() != "" {
		if err := requireScopedRef(t.GetVpnGateway(), "vpnGateways", scope, "vpnGateway"); err != nil {
			return err
		}
		if err := requireScopedRef(t.GetRouter(), "routers", scope, "router"); err != nil {
			return err
		}
		if (t.GetPeerGcpGateway() == "") == (t.GetPeerExternalGateway() == "") || t.GetVpnGatewayInterface() < 0 || t.GetVpnGatewayInterface() > 1 {
			return status.Error(codes.InvalidArgument, "Specify a valid VPN gateway interface and exactly one peer gateway.")
		}
		if err := s.checkVpnPeersLocked(project, scope, t); err != nil {
			return err
		}
	} else {
		if err := requireScopedRef(t.GetTargetVpnGateway(), "targetVpnGateways", scope, "targetVpnGateway"); err != nil {
			return err
		}
		if ip, err := netip.ParseAddr(t.GetPeerIp()); err != nil || !ip.Is4() {
			return status.Error(codes.InvalidArgument, "A classic VPN tunnel requires an IPv4 peer IP.")
		}
	}
	t.SharedSecretHash = proto.String(fmt.Sprintf("%x", sha256.Sum256([]byte(t.GetSharedSecret()))))
	t.SharedSecret = nil
	s.setVpnTunnelStatusLocked(t)
	return nil
}

func (s *Service) checkVpnPeersLocked(project, scope string, tunnel *computepb.VpnTunnel) error {
	gateway, _ := parseRef(tunnel.GetVpnGateway())
	router, _ := parseRef(tunnel.GetRouter())
	if gateway.Project != project || router.Project != project {
		return status.Error(codes.InvalidArgument, "The VPN gateway and Cloud Router must be in the tunnel's project.")
	}
	db, err := s.db(project)
	if err != nil {
		return err
	}
	gateways := collection[*computepb.VpnGateway]{s, "vpnGateways", "compute#vpnGateway", "VPN gateway", func() *computepb.VpnGateway { return &computepb.VpnGateway{} }, s.prepareVpnGatewayLocked}
	gw, err := loadResource(gateways, db, project, scope, gateway.Name)
	if err != nil {
		return err
	}
	cr, err := loadResource(s.routers, db, project, scope, router.Name)
	if err != nil {
		return err
	}
	if gw.GetNetwork() != cr.GetNetwork() {
		return status.Error(codes.InvalidArgument, "The VPN gateway and Cloud Router must use the same network.")
	}
	if target := tunnel.GetPeerGcpGateway(); target != "" {
		if ref, ok := parseRef(target); !ok || ref.Collection != "vpnGateways" || ref.region() == "" {
			return status.Error(codes.InvalidArgument, "The peer GCP gateway must be a regional VPN gateway.")
		}
		if target == tunnel.GetVpnGateway() {
			return status.Error(codes.InvalidArgument, "The peer VPN gateway must differ from the local VPN gateway.")
		}
		return nil
	}
	if err := requireScopedRef(tunnel.GetPeerExternalGateway(), "externalVpnGateways", "global", "peerExternalGateway"); err != nil {
		return err
	}
	ext, _ := parseRef(tunnel.GetPeerExternalGateway())
	extDB, err := s.db(ext.Project)
	if err != nil {
		return err
	}
	externals := collection[*computepb.ExternalVpnGateway]{s, "externalVpnGateways", "compute#externalVpnGateway", "external VPN gateway", func() *computepb.ExternalVpnGateway { return &computepb.ExternalVpnGateway{} }, s.prepareExternalVpnGatewayLocked}
	peer, err := loadResource(externals, extDB, ext.Project, ext.Scope, ext.Name)
	if err != nil {
		return err
	}
	for _, iface := range peer.Interfaces {
		if int32(iface.GetId()) == tunnel.GetPeerExternalGatewayInterface() {
			return nil
		}
	}
	return status.Error(codes.InvalidArgument, "The peer external VPN gateway interface does not exist.")
}

func (s *Service) setVpnTunnelStatusLocked(t *computepb.VpnTunnel) {
	t.Status = proto.String("FIRST_HANDSHAKE")
	t.DetailedStatus = proto.String("Handshake with peer is pending.")
	p, ok := parseRef(t.GetPeerGcpGateway())
	if !ok {
		return
	}
	db, err := s.db(p.Project)
	if err != nil {
		return
	}
	peers, err := s.vpnTunnels().listLocked(db, p.Scope)
	if err != nil {
		return
	}
	for _, peer := range peers {
		if peer.GetVpnGateway() == t.GetPeerGcpGateway() && peer.GetPeerGcpGateway() == t.GetVpnGateway() &&
			peer.GetVpnGatewayInterface() == t.GetVpnGatewayInterface() && peer.GetSharedSecretHash() == t.GetSharedSecretHash() &&
			peer.GetIkeVersion() == t.GetIkeVersion() && peer.GetSelfLink() != t.GetSelfLink() {
			t.Status = proto.String("ESTABLISHED")
			t.DetailedStatus = proto.String("Tunnel is up and running.")
			return
		}
	}
}

func (s *Service) getVpnTunnel(project, region, name string) (*computepb.VpnTunnel, error) {
	t, err := s.vpnTunnels().get(project, region, name)
	if err == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.setVpnTunnelStatusLocked(t)
	}
	return t, err
}

func (s *Service) listVpnTunnels(project, region string) ([]*computepb.VpnTunnel, error) {
	tunnels, err := s.vpnTunnels().list(project, region)
	if err == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, t := range tunnels {
			s.setVpnTunnelStatusLocked(t)
		}
	}
	return tunnels, err
}

func (s *Service) prepareInterconnectLocked(project, _ string, i *computepb.Interconnect) error {
	if i.GetInterconnectType() != "DEDICATED" || i.GetLocation() == "" || i.GetRequestedLinkCount() < 1 {
		return status.Error(codes.InvalidArgument, "A dedicated interconnect needs a location and at least one link.")
	}
	if _, err := interconnectLocation(project, resourceName(i.GetLocation())); err != nil {
		return err
	}
	i.Location = proto.String(canonical(project, i.GetLocation()))
	def(&i.State, "UNPROVISIONED")
	def(&i.OperationalStatus, "OS_UNPROVISIONED")
	if i.AdminEnabled == nil {
		i.AdminEnabled = proto.Bool(true)
	}
	return nil
}

func (s *Service) prepareInterconnectAttachmentLocked(project, scope string, a *computepb.InterconnectAttachment) error {
	if err := requireScopedRef(a.GetRouter(), "routers", scope, "router"); err != nil {
		return err
	}
	def(&a.Type, "DEDICATED")
	def(&a.Encryption, "NONE")
	def(&a.StackType, "IPV4_ONLY")
	defInt(&a.Mtu, 1440)
	if a.AdminEnabled == nil {
		a.AdminEnabled = proto.Bool(true)
	}
	switch a.GetType() {
	case "DEDICATED":
		if err := requireScopedRef(a.GetInterconnect(), "interconnects", "global", "interconnect"); err != nil {
			return err
		}
		def(&a.State, "PENDING_CUSTOMER")
	case "PARTNER", "PARTNER_PROVIDER":
		if a.GetType() == "PARTNER" {
			if a.GetInterconnect() != "" {
				return status.Error(codes.InvalidArgument, "A partner attachment cannot specify an interconnect.")
			}
			def(&a.EdgeAvailabilityDomain, "AVAILABILITY_DOMAIN_1")
			domain := strings.TrimPrefix(a.GetEdgeAvailabilityDomain(), "AVAILABILITY_DOMAIN_")
			if domain != "1" && domain != "2" && domain != "ANY" {
				return status.Error(codes.InvalidArgument, "Invalid edge availability domain.")
			}
			if domain == "ANY" {
				domain = "1"
			}
			hash := sha256.Sum256([]byte(project + "/" + scope + "/" + a.GetName()))
			def(&a.PairingKey, fmt.Sprintf("%x-%x-%x-%x-%x/%s/%s", hash[:4], hash[4:6], hash[6:8], hash[8:10], hash[10:16], strings.TrimPrefix(scope, "regions/"), domain))
			def(&a.State, "PENDING_PARTNER")
		} else if a.GetPairingKey() == "" {
			return status.Error(codes.InvalidArgument, "A partner provider attachment needs a pairing key.")
		}
		def(&a.State, "PENDING_CUSTOMER")
	default:
		return status.Error(codes.InvalidArgument, "Invalid interconnect attachment type.")
	}
	def(&a.OperationalStatus, "OS_UNPROVISIONED")
	return nil
}

type interconnectLocations struct {
	computepb.UnimplementedInterconnectLocationsServer
}

var interconnectLocationNames = []string{"dfw-zone1-4", "iad-zone1-1", "lax-zone1-1", "lhr-zone1-1", "nyc-zone1-1", "sfo-zone1-1"}

func interconnectLocation(project, name string) (*computepb.InterconnectLocation, error) {
	if !slices.Contains(interconnectLocationNames, name) {
		return nil, notFound(project, "global", "interconnectLocations", name)
	}
	return &computepb.InterconnectLocation{
		Name: proto.String(name), Kind: proto.String("compute#interconnectLocation"),
		SelfLink: proto.String(selfLink(project, "global", "interconnectLocations", name)),
		Status:   proto.String("AVAILABLE"), AvailableLinkTypes: []string{"LINK_TYPE_ETHERNET_10G_LR", "LINK_TYPE_ETHERNET_100G_LR"},
	}, nil
}

func (*interconnectLocations) Get(_ context.Context, r *computepb.GetInterconnectLocationRequest) (*computepb.InterconnectLocation, error) {
	return interconnectLocation(r.GetProject(), r.GetInterconnectLocation())
}

func (*interconnectLocations) List(_ context.Context, r *computepb.ListInterconnectLocationsRequest) (*computepb.InterconnectLocationList, error) {
	out := &computepb.InterconnectLocationList{Kind: proto.String("compute#interconnectLocationList")}
	for _, name := range interconnectLocationNames {
		location, _ := interconnectLocation(r.GetProject(), name)
		out.Items = append(out.Items, location)
	}
	return out, nil
}
