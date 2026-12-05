package compute

import (
	"fmt"
	"net/netip"
)

// SQLPrivateRange returns the reserved service networking range for a VPC.
func (s *Service) SQLPrivateRange(project, network, name string) (netip.Prefix, error) {
	ref, ok := parseRef(network)
	if !ok {
		ref, ok = parseRef("projects/" + project + "/" + network)
	}
	if !ok || ref.Collection != "networks" {
		return netip.Prefix{}, fmt.Errorf("invalid private network %q", network)
	}
	items, err := s.addresses.list(ref.Project, "")
	if err != nil {
		return netip.Prefix{}, err
	}
	for _, address := range items {
		if address.GetPurpose() != "VPC_PEERING" || name != "" && address.GetName() != name {
			continue
		}
		link := address.GetNetwork()
		other, ok := parseRef(link)
		if !ok {
			other, ok = parseRef("projects/" + ref.Project + "/" + link)
		}
		if !ok || other != ref {
			continue
		}
		ip, err := netip.ParseAddr(address.GetAddress())
		if err != nil || !ip.Is4() {
			continue
		}
		bits := int(address.GetPrefixLength())
		if bits == 0 {
			bits = 16
		}
		prefix := netip.PrefixFrom(ip, bits)
		if prefix.IsValid() {
			return prefix.Masked(), nil
		}
	}
	return netip.Prefix{}, fmt.Errorf("no VPC peering range is reserved for %q", network)
}
