package compute

import (
	"context"
	"database/sql"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// Second octets of the published auto-mode /20 ranges.
// https://cloud.google.com/vpc/docs/subnets#ip-ranges
var autoSubnetOctet = map[string]uint8{
	"africa-south1": 218,
	"asia-east1":    140, "asia-east2": 170,
	"asia-northeast1": 146, "asia-northeast2": 174, "asia-northeast3": 178,
	"asia-south1": 160, "asia-south2": 190, "asia-southeast1": 148, "asia-southeast2": 184,
	"australia-southeast1": 152, "australia-southeast2": 192,
	"europe-central2": 186, "europe-north1": 166, "europe-north2": 226, "europe-southwest1": 204,
	"europe-west1": 132, "europe-west2": 154, "europe-west3": 156, "europe-west4": 164,
	"europe-west6": 172, "europe-west8": 198, "europe-west9": 200, "europe-west10": 214, "europe-west12": 210,
	"me-central1": 212, "me-central2": 216, "me-west1": 208,
	"northamerica-northeast1": 162, "northamerica-northeast2": 188, "northamerica-south1": 224,
	"southamerica-east1": 158, "southamerica-west1": 194,
	"us-central1": 128, "us-east1": 142, "us-east4": 150, "us-east5": 202, "us-south1": 206,
	"us-west1": 138, "us-west2": 168, "us-west3": 180, "us-west4": 182,
}

func (s *Service) insertNetwork(project string, in *computepb.Network) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "The request needs a network.")
	}
	n := proto.Clone(in).(*computepb.Network)
	n.Subnetworks = nil
	if err := prepareNetwork(project, "global", n); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	return runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
		if err := s.networks.initResource(tx, project, "global", n); err != nil {
			return nil, err
		}
		if n.GetAutoCreateSubnetworks() {
			for _, region := range sortedRegions() {
				subnet := &computepb.Subnetwork{
					Name: n.Name, Network: n.SelfLink,
					IpCidrRange: proto.String(fmt.Sprintf("10.%d.0.0/20", autoSubnetOctet[region])),
				}
				scope := scopeOf(region)
				if err := s.subnets.initResource(tx, project, scope, subnet); err != nil {
					return nil, err
				}
				if err := prepareSubnetwork(project, scope, subnet); err != nil {
					return nil, err
				}
				subnet.Fingerprint = proto.String(fingerprint(subnet))
				if err := s.subnets.save(tx, scope, subnet); err != nil {
					return nil, err
				}
			}
		}
		if err := s.networks.save(tx, "global", n); err != nil {
			return nil, err
		}
		return s.opLocked(tx, project, "", "insert", n.GetSelfLink(), n.GetId())
	})
}

func (s *Service) deleteNetwork(project, name string) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	n, found, err := s.networks.load(db, "global", name)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, notFound(project, "global", "networks", name)
	}
	subnets, err := s.subnets.listLocked(db, "")
	if err != nil {
		return nil, err
	}
	var auto []*computepb.Subnetwork
	for _, sn := range subnets {
		if n.GetAutoCreateSubnetworks() && sn.GetNetwork() == n.GetSelfLink() && sn.GetName() == name {
			auto = append(auto, sn)
		}
	}
	ignored := make(map[string]bool)
	for _, sn := range auto {
		ignored[sn.GetSelfLink()] = true
		if err := s.checkUnusedNetworkResource(db, sn.GetSelfLink(), nil); err != nil {
			return nil, err
		}
	}
	if err := s.checkUnusedNetworkResource(db, n.GetSelfLink(), ignored); err != nil {
		return nil, err
	}
	return runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
		for _, sn := range auto {
			r, _ := parseRef(sn.GetSelfLink())
			if err := s.subnets.remove(tx, r.Scope, r.Name); err != nil {
				return nil, err
			}
		}
		if err := s.networks.remove(tx, "global", name); err != nil {
			return nil, err
		}
		return s.opLocked(tx, project, "", "delete", n.GetSelfLink(), n.GetId())
	})
}

func (s *Service) checkUnusedNetworkResource(db *sql.DB, link string, ignored map[string]bool) error {
	user, err := s.userOfExceptLocked(db, link, ignored)
	if err == nil && user != "" {
		return status.Errorf(codes.FailedPrecondition, "The resource '%s' is already being used by '%s'", relative(link), relative(user))
	}
	return err
}

func (x *networks) SwitchToCustomMode(_ context.Context, r *computepb.SwitchToCustomModeNetworkRequest) (*computepb.Operation, error) {
	return x.s.networks.change(r.GetProject(), "", r.GetNetwork(), "switchToCustomMode", func(n *computepb.Network) error {
		if n.IPv4Range != nil {
			return status.Error(codes.InvalidArgument, "Legacy networks cannot be switched to custom subnet mode.")
		}
		n.AutoCreateSubnetworks = proto.Bool(false)
		return nil
	})
}

func subnetRanges(sn *computepb.Subnetwork) []netip.Prefix {
	ranges := []netip.Prefix{}
	for _, cidr := range append([]string{sn.GetIpCidrRange()}, secondaryRanges(sn)...) {
		if p, err := netip.ParsePrefix(cidr); err == nil {
			ranges = append(ranges, p)
		}
	}
	return ranges
}

func secondaryRanges(sn *computepb.Subnetwork) []string {
	ranges := make([]string, 0, len(sn.GetSecondaryIpRanges()))
	for _, secondary := range sn.GetSecondaryIpRanges() {
		ranges = append(ranges, secondary.GetIpCidrRange())
	}
	return ranges
}

// checkSubnetOverlap compares a candidate with itself and with the subnet
// ranges reachable from its network. Replacing an existing subnet skips its old ranges.
func checkSubnetOverlap(candidate *computepb.Subnetwork, existing []*computepb.Subnetwork) error {
	ranges := subnetRanges(candidate)
	for i, p := range ranges {
		for _, q := range ranges[:i] {
			if p.Overlaps(q) {
				return overlapError(p, i, candidate)
			}
		}
		for _, sn := range existing {
			if sn.GetSelfLink() != "" && sn.GetSelfLink() == candidate.GetSelfLink() {
				continue
			}
			for _, q := range subnetRanges(sn) {
				if p.Overlaps(q) {
					return overlapError(p, i, sn)
				}
			}
		}
	}
	return nil
}

func overlapError(p netip.Prefix, index int, subnet *computepb.Subnetwork) error {
	field := "resource.ipCidrRange"
	if index > 0 {
		field = fmt.Sprintf("resource.secondaryIpRanges[%d].ipCidrRange", index-1)
	}
	return status.Errorf(codes.InvalidArgument, "Invalid value for field '%s': '%s'. Invalid IPCidrRange: %s conflicts with existing subnetwork '%s' in region '%s'.",
		field, p, p, subnet.GetName(), resourceName(subnet.GetRegion()))
}

func (s *Service) prepareSubnetLocked(project, scope string, sn *computepb.Subnetwork) error {
	if err := prepareSubnetwork(project, scope, sn); err != nil {
		return err
	}
	network := sn.GetNetwork()
	if !strings.Contains(network, "/") {
		network = "global/networks/" + network
	}
	nr, ok := parseRef(canonical(project, network))
	if !ok || nr.Collection != "networks" || nr.Scope != "global" || nr.Project != project {
		return status.Errorf(codes.InvalidArgument, "Invalid value for field 'resource.network': '%s'.", sn.GetNetwork())
	}
	sn.Network = proto.String(selfLink(nr.Project, nr.Scope, nr.Collection, nr.Name))
	db, err := s.db(project)
	if err != nil {
		return err
	}
	n, found, err := s.networks.load(db, nr.Scope, nr.Name)
	if err != nil {
		return err
	}
	if !found {
		return notFound(nr.Project, nr.Scope, nr.Collection, nr.Name)
	}
	if n.IPv4Range != nil {
		return status.Error(codes.InvalidArgument, "Subnetworks cannot be created in a legacy network.")
	}
	others, err := s.subnetRangesForNetworkLocked(nr.Project, n.GetSelfLink())
	if err != nil {
		return err
	}
	if err := checkSubnetOverlap(sn, others); err != nil {
		return err
	}
	for _, peer := range n.GetPeerings() {
		ref, ok := parseRef(canonical(project, peer.GetNetwork()))
		if !ok {
			continue
		}
		db, err := s.db(ref.Project)
		if err != nil {
			return err
		}
		other, found, err := s.networks.load(db, ref.Scope, ref.Name)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		for _, back := range other.GetPeerings() {
			if canonical(ref.Project, back.GetNetwork()) != n.GetSelfLink() {
				continue
			}
			subnets, err := s.subnetRangesForNetworkLocked(ref.Project, other.GetSelfLink())
			if err != nil {
				return err
			}
			if err := checkPeeredSubnetOverlap(sn, subnets, peer, back); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) subnetRangesForNetworkLocked(project, network string) ([]*computepb.Subnetwork, error) {
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	subnets, err := s.subnets.listLocked(db, "")
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(subnets, func(sn *computepb.Subnetwork) bool { return sn.GetNetwork() != network }), nil
}

func (s *Service) readNetworks(project, name string) ([]*computepb.Network, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	var networks []*computepb.Network
	if name == "" {
		networks, err = s.networks.listLocked(db, "global")
	} else {
		n, found, loadErr := s.networks.load(db, "global", name)
		if loadErr != nil {
			return nil, loadErr
		}
		if !found {
			return nil, notFound(project, "global", "networks", name)
		}
		networks = []*computepb.Network{n}
	}
	if err != nil {
		return nil, err
	}
	subnets, err := s.subnets.listLocked(db, "")
	if err != nil {
		return nil, err
	}
	byNetwork := make(map[string][]string)
	for _, sn := range subnets {
		byNetwork[sn.GetNetwork()] = append(byNetwork[sn.GetNetwork()], sn.GetSelfLink())
	}
	for _, n := range networks {
		n.Subnetworks = byNetwork[n.GetSelfLink()]
	}
	return networks, nil
}

var privatePeeringRanges = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("100.64.0.0/10"),
}

func importsSubnetRange(p netip.Prefix, importer, exporter *computepb.NetworkPeering) bool {
	for _, private := range privatePeeringRanges {
		if p.Bits() >= private.Bits() && private.Contains(p.Addr()) {
			return true
		}
	}
	return importer.GetImportSubnetRoutesWithPublicIp() && (exporter.ExportSubnetRoutesWithPublicIp == nil || exporter.GetExportSubnetRoutesWithPublicIp())
}

func checkPeeredSubnetOverlap(sn *computepb.Subnetwork, others []*computepb.Subnetwork, peer, back *computepb.NetworkPeering) error {
	for i, p := range subnetRanges(sn) {
		for _, other := range others {
			for _, q := range subnetRanges(other) {
				if p.Overlaps(q) && (importsSubnetRange(p, back, peer) || importsSubnetRange(q, peer, back)) {
					return overlapError(p, i, other)
				}
			}
		}
	}
	return nil
}

func (s *Service) validatePeeringLocked(project string, n, other *computepb.Network, peer, back *computepb.NetworkPeering) error {
	if n.IPv4Range != nil || other.IPv4Range != nil {
		return status.Error(codes.InvalidArgument, "Legacy networks do not support VPC Network Peering.")
	}
	local, err := s.subnetRangesForNetworkLocked(project, n.GetSelfLink())
	if err != nil {
		return err
	}
	ref, _ := parseRef(other.GetSelfLink())
	remote, err := s.subnetRangesForNetworkLocked(ref.Project, other.GetSelfLink())
	if err != nil {
		return err
	}
	for _, sn := range local {
		if err := checkPeeredSubnetOverlap(sn, remote, peer, back); err != nil {
			return err
		}
	}
	return nil
}

func (x *subnetworks) AggregatedList(_ context.Context, r *computepb.AggregatedListSubnetworksRequest) (*computepb.SubnetworkAggregatedList, error) {
	items, err := x.s.subnets.listAll(r.GetProject())
	if err != nil {
		return nil, err
	}
	out := &computepb.SubnetworkAggregatedList{
		Kind:  proto.String("compute#subnetworkAggregatedList"),
		Items: map[string]*computepb.SubnetworksScopedList{},
	}
	for _, sn := range items {
		scope := scopeOf(resourceName(sn.GetRegion()))
		if out.Items[scope] == nil {
			out.Items[scope] = &computepb.SubnetworksScopedList{}
		}
		out.Items[scope].Subnetworks = append(out.Items[scope].Subnetworks, sn)
	}
	return out, nil
}
