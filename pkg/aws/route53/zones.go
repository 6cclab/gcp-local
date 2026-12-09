package route53

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/miekg/dns"
)

func findZone(st *accountState, id string) (*zoneState, error) {
	z, ok := st.Zones[shortID(id)]
	if !ok {
		return nil, protocol.NotFound("NoSuchHostedZone", "No hosted zone found with ID: %s", shortID(id))
	}
	return z, nil
}

func zoneInfo(z *zoneState) HostedZone {
	out := z.Zone
	out.ResourceRecordSetCount = int64(len(z.Records))
	return out
}

func defaultDelegation() DelegationSet {
	return DelegationSet{NameServers: []string{
		"ns-123.awsdns-15.com", "ns-678.awsdns-20.net",
		"ns-1234.awsdns-37.org", "ns-1777.awsdns-30.co.uk",
	}}
}

func (s *Service) createHostedZone(st *accountState, in *CreateHostedZoneRequest) (*CreateHostedZoneResponse, error) {
	name := fqdn(in.Name)
	if _, ok := dns.IsDomainName(name); name == "" || !ok || strings.ContainsAny(name, "* \t\r\n") || in.CallerReference == "" {
		return nil, protocol.Errorf(400, "InvalidInput", "A valid Name and CallerReference are required.")
	}
	for _, z := range st.Zones {
		if z.Zone.CallerReference == in.CallerReference {
			return nil, protocol.Conflict("HostedZoneAlreadyExists", "A hosted zone has already been created with the specified caller reference.")
		}
	}
	config := HostedZoneConfig{}
	if in.HostedZoneConfig != nil {
		config = *in.HostedZoneConfig
	}
	if in.VPC != nil {
		config.PrivateZone = true
	}
	if config.PrivateZone && (in.VPC == nil || in.VPC.VPCId == "" || in.VPC.VPCRegion == "") {
		return nil, protocol.Errorf(400, "InvalidVPCId", "A private hosted zone requires a VPC ID and region.")
	}
	d := defaultDelegation()
	if in.DelegationSetId != "" {
		var ok bool
		d, ok = st.Delegations[shortID(in.DelegationSetId)]
		if !ok {
			return nil, noDelegation(in.DelegationSetId)
		}
	}
	if config.PrivateZone {
		if in.DelegationSetId != "" {
			return nil, protocol.Errorf(400, "InvalidInput", "Private hosted zones cannot use a reusable delegation set.")
		}
		d.NameServers = []string{"ns-0.awsdns-00.com", "ns-512.awsdns-00.net", "ns-1024.awsdns-00.org", "ns-1536.awsdns-00.co.uk"}
	}
	zoneID := id("Z")
	z := &zoneState{
		Zone:       HostedZone{Id: "/hostedzone/" + zoneID, Name: name, CallerReference: in.CallerReference, Config: &config},
		Delegation: d, Keys: map[string]KeySigningKey{},
	}
	if in.VPC != nil {
		z.VPCs = []VPC{*in.VPC}
	}
	records := []ResourceRecordSet{
		{Name: name, Type: "SOA", TTL: new(int64(900)), ResourceRecords: []ResourceRecord{{Value: fqdn(d.NameServers[0]) + " awsdns-hostmaster.amazon.com. 1 7200 900 1209600 86400"}}},
		{Name: name, Type: "NS", TTL: new(int64(172800))},
	}
	for _, server := range d.NameServers {
		records[1].ResourceRecords = append(records[1].ResourceRecords, ResourceRecord{Value: fqdn(server)})
	}
	z.Records = records
	st.Zones[zoneID] = z
	return &CreateHostedZoneResponse{
		HostedZone: zoneInfo(z), VPC: in.VPC, DelegationSet: d,
		ChangeInfo: s.newChange(st, config.Comment), Location: PathPrefix + "hostedzone/" + zoneID,
	}, nil
}

func (s *Service) getHostedZone(st *accountState, in *GetHostedZoneRequest) (*GetHostedZoneResponse, error) {
	z, err := findZone(st, in.Id)
	if err != nil {
		return nil, err
	}
	out := &GetHostedZoneResponse{HostedZone: zoneInfo(z), VPCs: z.VPCs}
	if !z.Zone.Config.PrivateZone {
		out.DelegationSet = &z.Delegation
	}
	return out, nil
}

func (s *Service) listHostedZones(st *accountState, in *ListHostedZonesRequest) (*ListHostedZonesResponse, error) {
	var zones []HostedZone
	for _, key := range slices.Sorted(maps.Keys(st.Zones)) {
		z := st.Zones[key]
		if in.HostedZoneType == "PrivateHostedZone" && !z.Zone.Config.PrivateZone ||
			in.DelegationSetId != "" && shortID(in.DelegationSetId) != shortID(z.Delegation.Id) {
			continue
		}
		zones = append(zones, zoneInfo(z))
	}
	n := limit(in.MaxItems, 100)
	zones, next := page(zones, shortID(in.Marker), n, func(z HostedZone) string { return shortID(z.Id) })
	return &ListHostedZonesResponse{HostedZones: zones, Marker: in.Marker, MaxItems: n, IsTruncated: next != "", NextMarker: next}, nil
}

func reverseName(n string) string {
	labels := strings.Split(strings.TrimSuffix(n, "."), ".")
	slices.Reverse(labels)
	return strings.Join(labels, ".") + "."
}

func (s *Service) listHostedZonesByName(st *accountState, in *ListHostedZonesByNameRequest) (*ListHostedZonesByNameResponse, error) {
	zones := make([]HostedZone, 0, len(st.Zones))
	for _, z := range st.Zones {
		zones = append(zones, zoneInfo(z))
	}
	key := func(z HostedZone) string { return reverseName(z.Name) + "\x00" + shortID(z.Id) }
	slices.SortFunc(zones, func(a, b HostedZone) int { return cmp.Compare(key(a), key(b)) })
	marker := ""
	if in.DNSName != "" {
		marker = reverseName(fqdn(in.DNSName)) + "\x00" + shortID(in.HostedZoneId)
	}
	n := limit(in.MaxItems, 100)
	zones, next := page(zones, marker, n, key)
	out := &ListHostedZonesByNameResponse{HostedZones: zones, DNSName: in.DNSName, HostedZoneId: in.HostedZoneId, MaxItems: n, IsTruncated: next != ""}
	if next != "" {
		_, nextID, _ := strings.Cut(next, "\x00")
		out.NextDNSName = st.Zones[nextID].Zone.Name
		out.NextHostedZoneId = nextID
	}
	return out, nil
}

func (s *Service) getHostedZoneCount(st *accountState, _ *GetHostedZoneCountRequest) (*GetHostedZoneCountResponse, error) {
	return &GetHostedZoneCountResponse{HostedZoneCount: int64(len(st.Zones))}, nil
}

func (s *Service) deleteHostedZone(st *accountState, in *DeleteHostedZoneRequest) (*DeleteHostedZoneResponse, error) {
	z, err := findZone(st, in.Id)
	if err != nil {
		return nil, err
	}
	if z.DNSSEC {
		return nil, protocol.Errorf(400, "HostedZoneNotEmpty", "The specified hosted zone has DNSSEC signing enabled and so cannot be deleted.")
	}

	for _, r := range z.Records {
		if r.Name != z.Zone.Name || (r.Type != "NS" && r.Type != "SOA") || r.SetIdentifier != "" {
			return nil, protocol.Errorf(400, "HostedZoneNotEmpty", "The specified hosted zone contains non-required resource record sets and so cannot be deleted.")
		}
	}
	delete(st.Zones, shortID(in.Id))
	delete(st.Tags, "hostedzone/"+shortID(in.Id))
	for key, config := range st.Logs {
		if shortID(config.HostedZoneId) == shortID(in.Id) {
			delete(st.Logs, key)
		}
	}
	return &DeleteHostedZoneResponse{ChangeInfo: s.newChange(st, "")}, nil
}

func (s *Service) updateHostedZoneComment(st *accountState, in *UpdateHostedZoneCommentRequest) (*UpdateHostedZoneCommentResponse, error) {
	z, err := findZone(st, in.Id)
	if err != nil {
		return nil, err
	}
	z.Zone.Config.Comment = in.Comment
	return &UpdateHostedZoneCommentResponse{HostedZone: zoneInfo(z)}, nil
}

func (s *Service) associateVPCWithHostedZone(st *accountState, in *AssociateVPCWithHostedZoneRequest) (*AssociateVPCWithHostedZoneResponse, error) {
	z, err := findZone(st, in.HostedZoneId)
	if err != nil {
		return nil, err
	}
	if !z.Zone.Config.PrivateZone {
		return nil, protocol.Errorf(400, "PublicZoneVPCAssociation", "The specified hosted zone is public and cannot be associated with a VPC.")
	}
	if !slices.Contains(z.VPCs, in.VPC) {
		z.VPCs = append(z.VPCs, in.VPC)
	}
	return &AssociateVPCWithHostedZoneResponse{ChangeInfo: s.newChange(st, in.Comment)}, nil
}

func (s *Service) disassociateVPCFromHostedZone(st *accountState, in *DisassociateVPCFromHostedZoneRequest) (*DisassociateVPCFromHostedZoneResponse, error) {
	z, err := findZone(st, in.HostedZoneId)
	if err != nil {
		return nil, err
	}
	i := slices.Index(z.VPCs, in.VPC)
	if i < 0 {
		return nil, protocol.NotFound("VPCAssociationNotFound", "The specified VPC is not associated with the hosted zone.")
	}
	if len(z.VPCs) == 1 {
		return nil, protocol.Errorf(400, "LastVPCAssociation", "The specified VPC is the last VPC associated with the hosted zone.")
	}
	z.VPCs = slices.Delete(z.VPCs, i, i+1)
	return &DisassociateVPCFromHostedZoneResponse{ChangeInfo: s.newChange(st, in.Comment)}, nil
}

func noDelegation(id string) error {
	return protocol.NotFound("NoSuchDelegationSet", "No delegation set found with ID: %s", shortID(id))
}

func (s *Service) createReusableDelegationSet(st *accountState, in *CreateReusableDelegationSetRequest) (*CreateReusableDelegationSetResponse, error) {
	d := defaultDelegation()
	if in.HostedZoneId != "" {
		z, err := findZone(st, in.HostedZoneId)
		if err != nil {
			return nil, err
		}
		d = z.Delegation
	}
	for _, existing := range st.Delegations {
		if existing.CallerReference == in.CallerReference {
			return nil, protocol.Conflict("DelegationSetAlreadyCreated", "A delegation set has already been created with the specified caller reference.")
		}
	}
	key := id("N")
	d.Id, d.CallerReference = "/delegationset/"+key, in.CallerReference
	st.Delegations[key] = d
	return &CreateReusableDelegationSetResponse{DelegationSet: d, Location: PathPrefix + "delegationset/" + key}, nil
}

func (s *Service) getReusableDelegationSet(st *accountState, in *GetReusableDelegationSetRequest) (*GetReusableDelegationSetResponse, error) {
	d, ok := st.Delegations[shortID(in.Id)]
	if !ok {
		return nil, noDelegation(in.Id)
	}
	return &GetReusableDelegationSetResponse{DelegationSet: d}, nil
}

func (s *Service) listReusableDelegationSets(st *accountState, in *ListReusableDelegationSetsRequest) (*ListReusableDelegationSetsResponse, error) {
	var items []DelegationSet
	for _, key := range slices.Sorted(maps.Keys(st.Delegations)) {
		items = append(items, st.Delegations[key])
	}
	n := limit(in.MaxItems, 100)
	items, next := page(items, shortID(in.Marker), n, func(d DelegationSet) string { return shortID(d.Id) })
	return &ListReusableDelegationSetsResponse{DelegationSets: items, MaxItems: n, Marker: in.Marker, NextMarker: next, IsTruncated: next != ""}, nil
}

func (s *Service) deleteReusableDelegationSet(st *accountState, in *DeleteReusableDelegationSetRequest) (*DeleteReusableDelegationSetResponse, error) {
	key := shortID(in.Id)
	if _, ok := st.Delegations[key]; !ok {
		return nil, noDelegation(key)
	}
	for _, z := range st.Zones {
		if shortID(z.Delegation.Id) == key {
			return nil, protocol.Conflict("DelegationSetInUse", "The delegation set is associated with a hosted zone.")
		}
	}
	delete(st.Delegations, key)
	return &DeleteReusableDelegationSetResponse{}, nil
}
