package ec2

import (
	"fmt"
	"net/netip"
	"slices"
	"time"
)

var (
	endpoints   = resource{"vpc-endpoint", "InvalidVpcEndpointId.NotFound"}
	peerings    = resource{"vpc-peering-connection", "InvalidVpcPeeringConnectionID.NotFound"}
	prefixLists = resource{"prefix-list", "InvalidPrefixListId.NotFound"}
	flowLogs    = resource{"vpc-flow-log", "InvalidFlowLogId.NotFound"}
)

func (s *Service) registerNetworkOptions() {
	s.registerACLs()
	s.registerDHCP()
	s.registerEndpoints()
	s.registerPeerings()
	s.registerPrefixLists()
	s.registerFlowLogs()
}

func (s *Service) registerACLs() {
	register(s, "CreateNetworkAcl", func(r request, in *CreateNetworkAclRequest) (*CreateNetworkAclResult, error) {
		if _, err := get[vpcRecord](r, vpcs, in.VpcId); err != nil {
			return nil, err
		}
		a := NetworkAcl{NetworkAclId: id("acl"), VpcId: in.VpcId, OwnerId: r.account, IsDefault: ptr(false), Tags: tagged(in.TagSpecifications, "network-acl")}
		for _, egress := range []bool{false, true} {
			a.Entries = append(a.Entries, NetworkAclEntry{RuleNumber: ptr(32767), Protocol: "-1", RuleAction: "deny", Egress: ptr(egress), CidrBlock: "0.0.0.0/0"})
		}
		return &CreateNetworkAclResult{NetworkAcl: &a}, put(r, acls, a.NetworkAclId, a)
	})
	register(s, "DescribeNetworkAcls", func(r request, in *DescribeNetworkAclsRequest) (*DescribeNetworkAclsResult, error) {
		items, err := selectRecords(r, acls, in.NetworkAclIds, func(a NetworkAcl) bool {
			f := fields{"network-acl-id": {a.NetworkAclId}, "vpc-id": {a.VpcId}, "default": {fmt.Sprint(val(a.IsDefault))}, "owner-id": {a.OwnerId}}
			for _, x := range a.Associations {
				f["association.subnet-id"] = append(f["association.subnet-id"], x.SubnetId)
				f["association.association-id"] = append(f["association.association-id"], x.NetworkAclAssociationId)
			}
			return matches(in.Filters, a.Tags, f)
		})
		return &DescribeNetworkAclsResult{NetworkAcls: items}, err
	})
	register(s, "DeleteNetworkAcl", func(r request, in *DeleteNetworkAclRequest) (*success, error) {
		a, err := get[NetworkAcl](r, acls, in.NetworkAclId)
		if err != nil {
			return nil, err
		}
		if val(a.IsDefault) || len(a.Associations) > 0 {
			return nil, dependency("Network ACL '%s' has dependencies.", a.NetworkAclId)
		}
		return done(erase(r, acls, a.NetworkAclId))
	})
	register(s, "ReplaceNetworkAclAssociation", func(r request, in *ReplaceNetworkAclAssociationRequest) (*ReplaceNetworkAclAssociationResult, error) {
		all, err := records[NetworkAcl](r, acls)
		if err != nil {
			return nil, err
		}
		for _, item := range all {
			a := item.data
			for i, x := range a.Associations {
				if x.NetworkAclAssociationId != in.AssociationId {
					continue
				}
				a.Associations = slices.Delete(a.Associations, i, i+1)
				if err := put(r, acls, item.id, a); err != nil {
					return nil, err
				}
				newACL, err := get[NetworkAcl](r, acls, in.NetworkAclId)
				if err != nil {
					return nil, err
				}
				if newACL.VpcId != a.VpcId {
					return nil, invalid("Network ACLs belong to different VPCs.")
				}
				x.NetworkAclAssociationId = id("aclassoc")
				x.NetworkAclId = newACL.NetworkAclId
				newACL.Associations = append(newACL.Associations, x)
				return &ReplaceNetworkAclAssociationResult{NewAssociationId: x.NetworkAclAssociationId}, put(r, acls, newACL.NetworkAclId, newACL)
			}
		}
		return nil, fault("InvalidAssociationID.NotFound", "The association '%s' does not exist.", in.AssociationId)
	})
	register(s, "CreateNetworkAclEntry", func(r request, in *CreateNetworkAclEntryRequest) (*success, error) {
		e, err := project[NetworkAclEntry](in)
		if err != nil {
			return nil, err
		}
		return done(changeACLEntry(r, in.NetworkAclId, e, "create"))
	})
	register(s, "ReplaceNetworkAclEntry", func(r request, in *ReplaceNetworkAclEntryRequest) (*success, error) {
		e, err := project[NetworkAclEntry](in)
		if err != nil {
			return nil, err
		}
		return done(changeACLEntry(r, in.NetworkAclId, e, "replace"))
	})
	register(s, "DeleteNetworkAclEntry", func(r request, in *DeleteNetworkAclEntryRequest) (*success, error) {
		return done(changeACLEntry(r, in.NetworkAclId, NetworkAclEntry{RuleNumber: in.RuleNumber, Egress: in.Egress}, "delete"))
	})
}

func changeACLEntry(r request, id string, e NetworkAclEntry, action string) error {
	a, err := get[NetworkAcl](r, acls, id)
	if err != nil {
		return err
	}
	if val(e.RuleNumber) < 1 || val(e.RuleNumber) > 32766 {
		return invalid("Invalid rule number: %d", val(e.RuleNumber))
	}
	i := slices.IndexFunc(a.Entries, func(x NetworkAclEntry) bool {
		return val(x.RuleNumber) == val(e.RuleNumber) && val(x.Egress) == val(e.Egress)
	})
	switch action {
	case "create":
		if i >= 0 {
			return fault("NetworkAclEntryAlreadyExists", "The network ACL entry already exists.")
		}
		a.Entries = append(a.Entries, e)
	case "replace":
		if i < 0 {
			return fault("InvalidNetworkAclEntry.NotFound", "The network ACL entry does not exist.")
		}
		a.Entries[i] = e
	case "delete":
		if i >= 0 {
			a.Entries = slices.Delete(a.Entries, i, i+1)
		}
	}
	return put(r, acls, id, a)
}

func (s *Service) registerDHCP() {
	register(s, "CreateDhcpOptions", func(r request, in *CreateDhcpOptionsRequest) (*CreateDhcpOptionsResult, error) {
		d := DhcpOptions{DhcpOptionsId: id("dopt"), OwnerId: r.account, Tags: tagged(in.TagSpecifications, "dhcp-options")}
		for _, c := range in.DhcpConfigurations {
			item := DhcpConfiguration{Key: c.Key}
			for _, v := range c.Values {
				item.Values = append(item.Values, AttributeValue{Value: v})
			}
			d.DhcpConfigurations = append(d.DhcpConfigurations, item)
		}
		return &CreateDhcpOptionsResult{DhcpOptions: &d}, put(r, dhcps, d.DhcpOptionsId, d)
	})
	register(s, "DescribeDhcpOptions", func(r request, in *DescribeDhcpOptionsRequest) (*DescribeDhcpOptionsResult, error) {
		items, err := selectRecords(r, dhcps, in.DhcpOptionsIds, func(d DhcpOptions) bool {
			f := fields{"dhcp-options-id": {d.DhcpOptionsId}, "owner-id": {d.OwnerId}}
			for _, c := range d.DhcpConfigurations {
				f["key"] = append(f["key"], c.Key)
				for _, v := range c.Values {
					f["value"] = append(f["value"], v.Value)
				}
			}
			return matches(in.Filters, d.Tags, f)
		})
		return &DescribeDhcpOptionsResult{DhcpOptions: items}, err
	})
	register(s, "AssociateDhcpOptions", func(r request, in *AssociateDhcpOptionsRequest) (*success, error) {
		v, err := get[vpcRecord](r, vpcs, in.VpcId)
		if err != nil {
			return nil, err
		}
		dhcp := in.DhcpOptionsId
		if dhcp == "default" {
			dhcp, err = get[string](r, defaults, "initialized")
		} else {
			_, err = get[DhcpOptions](r, dhcps, dhcp)
		}
		if err != nil {
			return nil, err
		}
		v.DhcpOptionsId = dhcp
		return done(put(r, vpcs, v.VpcId, v))
	})
	register(s, "DeleteDhcpOptions", func(r request, in *DeleteDhcpOptionsRequest) (*success, error) {
		if _, err := get[DhcpOptions](r, dhcps, in.DhcpOptionsId); err != nil {
			return nil, err
		}
		all, err := records[vpcRecord](r, vpcs)
		if err != nil {
			return nil, err
		}
		for _, v := range all {
			if v.data.DhcpOptionsId == in.DhcpOptionsId {
				return nil, dependency("The DHCP options are associated with a VPC.")
			}
		}
		return done(erase(r, dhcps, in.DhcpOptionsId))
	})
}

func (s *Service) registerEndpoints() {
	register(s, "CreateVpcEndpoint", func(r request, in *CreateVpcEndpointRequest) (*CreateVpcEndpointResult, error) {
		if _, err := get[vpcRecord](r, vpcs, in.VpcId); err != nil {
			return nil, err
		}
		if in.ServiceName == "" && in.ServiceNetworkArn == "" && in.ResourceConfigurationArn == "" {
			return nil, invalid("A service name is required.")
		}
		v, err := project[VpcEndpoint](in)
		if err != nil {
			return nil, err
		}
		v.VpcEndpointId = id("vpce")
		v.VpcEndpointType = fallback(v.VpcEndpointType, "Gateway")
		v.State = "available"
		v.OwnerId = r.account
		v.IpAddressType = fallback(v.IpAddressType, "ipv4")
		v.ServiceRegion = fallback(v.ServiceRegion, r.region)
		v.Tags = tagged(in.TagSpecifications, "vpc-endpoint")
		v.RequesterManaged = ptr(false)
		v.CreationTimestamp = stamp(r.s.now())
		v.PrivateDnsEnabled = ptr(val(in.PrivateDnsEnabled))
		if v.VpcEndpointType == "Interface" {
			gs, err := groupIdentifiers(r, v.VpcId, in.SecurityGroupIds, nil)
			if err != nil {
				return nil, err
			}
			v.Groups, err = project[[]SecurityGroupIdentifier](gs)
			if err != nil {
				return nil, err
			}
			v.DnsEntries = []DnsEntry{{DnsName: v.VpcEndpointId + "." + v.ServiceName, HostedZoneId: "ZLOCAL"}}
		}
		if err := validateEndpoint(r, v); err != nil {
			return nil, err
		}
		return &CreateVpcEndpointResult{VpcEndpoint: &v, ClientToken: in.ClientToken}, put(r, endpoints, v.VpcEndpointId, v)
	})
	register(s, "DescribeVpcEndpoints", func(r request, in *DescribeVpcEndpointsRequest) (*DescribeVpcEndpointsResult, error) {
		items, err := selectRecords(r, endpoints, in.VpcEndpointIds, func(v VpcEndpoint) bool {
			return matches(in.Filters, v.Tags, fields{
				"vpc-endpoint-id": {v.VpcEndpointId}, "vpc-id": {v.VpcId}, "service-name": {v.ServiceName}, "vpc-endpoint-state": {v.State}, "vpc-endpoint-type": {v.VpcEndpointType}, "subnet-id": v.SubnetIds,
			})
		})
		return &DescribeVpcEndpointsResult{VpcEndpoints: items}, err
	})
	register(s, "ModifyVpcEndpoint", func(r request, in *ModifyVpcEndpointRequest) (*ModifyVpcEndpointResult, error) {
		v, err := get[VpcEndpoint](r, endpoints, in.VpcEndpointId)
		if err != nil {
			return nil, err
		}
		v.RouteTableIds = updateSet(v.RouteTableIds, in.AddRouteTableIds, in.RemoveRouteTableIds)
		v.SubnetIds = updateSet(v.SubnetIds, in.AddSubnetIds, in.RemoveSubnetIds)
		v.Groups = slices.DeleteFunc(v.Groups, func(g SecurityGroupIdentifier) bool { return slices.Contains(in.RemoveSecurityGroupIds, g.GroupId) })
		for _, id := range in.AddSecurityGroupIds {
			g, err := get[SecurityGroup](r, groups, id)
			if err != nil {
				return nil, err
			}
			if g.VpcId != v.VpcId {
				return nil, invalid("Security group belongs to a different VPC.")
			}
			if !slices.ContainsFunc(v.Groups, func(x SecurityGroupIdentifier) bool { return x.GroupId == id }) {
				v.Groups = append(v.Groups, SecurityGroupIdentifier{GroupId: id, GroupName: g.GroupName})
			}
		}
		if val(in.ResetPolicy) {
			v.PolicyDocument = ""
		}
		v.PolicyDocument = fallback(in.PolicyDocument, v.PolicyDocument)
		v.IpAddressType = fallback(in.IpAddressType, v.IpAddressType)
		if in.PrivateDnsEnabled != nil {
			v.PrivateDnsEnabled = in.PrivateDnsEnabled
		}
		if in.DnsOptions != nil {
			opts, err := project[DnsOptions](in.DnsOptions)
			if err != nil {
				return nil, err
			}
			v.DnsOptions = &opts
		}
		if err := validateEndpoint(r, v); err != nil {
			return nil, err
		}
		return &ModifyVpcEndpointResult{Return: ptr(true)}, put(r, endpoints, v.VpcEndpointId, v)
	})
	register(s, "DeleteVpcEndpoints", func(r request, in *DeleteVpcEndpointsRequest) (*DeleteVpcEndpointsResult, error) {
		for _, id := range in.VpcEndpointIds {
			if err := erase(r, endpoints, id); err != nil {
				return nil, err
			}
		}
		return &DeleteVpcEndpointsResult{}, nil
	})
	register(s, "DescribeVpcEndpointServices", func(r request, in *DescribeVpcEndpointServicesRequest) (*DescribeVpcEndpointServicesResult, error) {
		out := &DescribeVpcEndpointServicesResult{}
		for _, service := range []string{"s3", "dynamodb", "ec2", "sqs", "sns", "kms", "ssm", "logs", "sts", "ecr.api", "ecr.dkr"} {
			name := "com.amazonaws." + r.region + "." + service
			if len(in.ServiceNames) > 0 && !slices.Contains(in.ServiceNames, name) {
				continue
			}
			kind := "Interface"
			if service == "s3" || service == "dynamodb" {
				kind = "Gateway"
			}
			if !matches(in.Filters, nil, fields{"service-name": {name}, "service-type": {kind}, "owner": {"amazon"}}) {
				continue
			}
			out.ServiceNames = append(out.ServiceNames, name)
			out.ServiceDetails = append(out.ServiceDetails, ServiceDetail{ServiceName: name, ServiceType: []ServiceTypeDetail{{ServiceType: kind}}, AvailabilityZones: zones(r.region), Owner: "amazon", AcceptanceRequired: ptr(false), VpcEndpointPolicySupported: ptr(true), ServiceRegion: r.region})
		}
		return out, nil
	})
}

func updateSet(base, add, remove []string) []string {
	base = slices.DeleteFunc(base, func(v string) bool { return slices.Contains(remove, v) })
	for _, v := range add {
		if !slices.Contains(base, v) {
			base = append(base, v)
		}
	}
	return base
}

func validateEndpoint(r request, v VpcEndpoint) error {
	for _, id := range v.SubnetIds {
		sub, err := get[Subnet](r, subnets, id)
		if err != nil {
			return err
		}
		if sub.VpcId != v.VpcId {
			return invalid("Subnet belongs to a different VPC.")
		}
	}
	for _, id := range v.RouteTableIds {
		rt, err := get[RouteTable](r, routeTables, id)
		if err != nil {
			return err
		}
		if rt.VpcId != v.VpcId {
			return invalid("Route table belongs to a different VPC.")
		}
	}
	return nil
}

func (s *Service) registerPeerings() {
	register(s, "CreateVpcPeeringConnection", func(r request, in *CreateVpcPeeringConnectionRequest) (*CreateVpcPeeringConnectionResult, error) {
		a, err := get[vpcRecord](r, vpcs, in.VpcId)
		if err != nil {
			return nil, err
		}
		peer := r
		peer.region = fallback(in.PeerRegion, r.region)
		peer.account = fallback(in.PeerOwnerId, r.account)
		var b vpcRecord
		if peer.account == r.account {
			b, err = get[vpcRecord](peer, vpcs, in.PeerVpcId)
		} else {
			var ref *vpcRecord
			ref, err = transact(r.s, peer.scope, func(x request) (*vpcRecord, error) { v, err := get[vpcRecord](x, vpcs, in.PeerVpcId); return &v, err })
			if err == nil {
				b = *ref
			}
		}
		if err != nil {
			return nil, err
		}
		p1, _ := netip.ParsePrefix(a.CidrBlock)
		p2, _ := netip.ParsePrefix(b.CidrBlock)
		if p1.Overlaps(p2) {
			return nil, invalid("The VPC CIDR blocks overlap.")
		}
		p := VpcPeeringConnection{VpcPeeringConnectionId: id("pcx"), RequesterVpcInfo: peeringInfo(a, r.region), AccepterVpcInfo: peeringInfo(b, peer.region),
			ExpirationTime: stamp(r.s.now().Add(7 * 24 * time.Hour)), Status: &VpcPeeringConnectionStateReason{Code: "pending-acceptance"}, Tags: tagged(in.TagSpecifications, "vpc-peering-connection")}
		return &CreateVpcPeeringConnectionResult{VpcPeeringConnection: &p}, put(r, peerings, p.VpcPeeringConnectionId, p)
	})
	register(s, "DescribeVpcPeeringConnections", func(r request, in *DescribeVpcPeeringConnectionsRequest) (*DescribeVpcPeeringConnectionsResult, error) {
		items, err := selectRecords(r, peerings, in.VpcPeeringConnectionIds, func(x VpcPeeringConnection) bool {
			return matches(in.Filters, x.Tags, fields{"vpc-peering-connection-id": {x.VpcPeeringConnectionId},
				"status-code": {x.Status.Code}, "requester-vpc-info.vpc-id": {x.RequesterVpcInfo.VpcId}, "accepter-vpc-info.vpc-id": {x.AccepterVpcInfo.VpcId}})
		})
		return &DescribeVpcPeeringConnectionsResult{VpcPeeringConnections: items}, err
	})
	register(s, "AcceptVpcPeeringConnection", func(r request, in *AcceptVpcPeeringConnectionRequest) (*AcceptVpcPeeringConnectionResult, error) {
		p, err := get[VpcPeeringConnection](r, peerings, in.VpcPeeringConnectionId)
		if err != nil {
			return nil, err
		}
		p.Status.Code = "active"
		return &AcceptVpcPeeringConnectionResult{VpcPeeringConnection: &p}, put(r, peerings, p.VpcPeeringConnectionId, p)
	})
	register(s, "RejectVpcPeeringConnection", func(r request, in *RejectVpcPeeringConnectionRequest) (*RejectVpcPeeringConnectionResult, error) {
		p, err := get[VpcPeeringConnection](r, peerings, in.VpcPeeringConnectionId)
		if err != nil {
			return nil, err
		}
		p.Status.Code = "rejected"
		return &RejectVpcPeeringConnectionResult{Return: ptr(true)}, put(r, peerings, p.VpcPeeringConnectionId, p)
	})
	register(s, "DeleteVpcPeeringConnection", func(r request, in *DeleteVpcPeeringConnectionRequest) (*DeleteVpcPeeringConnectionResult, error) {
		if _, err := get[VpcPeeringConnection](r, peerings, in.VpcPeeringConnectionId); err != nil {
			return nil, err
		}
		return &DeleteVpcPeeringConnectionResult{Return: ptr(true)}, erase(r, peerings, in.VpcPeeringConnectionId)
	})
	register(s, "ModifyVpcPeeringConnectionOptions", func(r request, in *ModifyVpcPeeringConnectionOptionsRequest) (*ModifyVpcPeeringConnectionOptionsResult, error) {
		p, err := get[VpcPeeringConnection](r, peerings, in.VpcPeeringConnectionId)
		if err != nil {
			return nil, err
		}
		out := &ModifyVpcPeeringConnectionOptionsResult{}
		if in.AccepterPeeringConnectionOptions != nil {
			v, err := project[VpcPeeringConnectionOptionsDescription](in.AccepterPeeringConnectionOptions)
			if err != nil {
				return nil, err
			}
			p.AccepterVpcInfo.PeeringOptions = &v
			option, err := project[PeeringConnectionOptions](v)
			if err != nil {
				return nil, err
			}
			out.AccepterPeeringConnectionOptions = &option
		}
		if in.RequesterPeeringConnectionOptions != nil {
			v, err := project[VpcPeeringConnectionOptionsDescription](in.RequesterPeeringConnectionOptions)
			if err != nil {
				return nil, err
			}
			p.RequesterVpcInfo.PeeringOptions = &v
			option, err := project[PeeringConnectionOptions](v)
			if err != nil {
				return nil, err
			}
			out.RequesterPeeringConnectionOptions = &option
		}
		return out, put(r, peerings, p.VpcPeeringConnectionId, p)
	})
}

func peeringInfo(v vpcRecord, region string) *VpcPeeringConnectionVpcInfo {
	out := &VpcPeeringConnectionVpcInfo{VpcId: v.VpcId, OwnerId: v.OwnerId, Region: region, CidrBlock: v.CidrBlock}
	for _, c := range v.CidrBlockAssociationSet {
		out.CidrBlockSet = append(out.CidrBlockSet, CidrBlock{CidrBlock: c.CidrBlock})
	}
	for _, c := range v.Ipv6CidrBlockAssociationSet {
		out.Ipv6CidrBlockSet = append(out.Ipv6CidrBlockSet, Ipv6CidrBlock{Ipv6CidrBlock: c.Ipv6CidrBlock})
	}
	return out
}

type prefixListRecord struct {
	ManagedPrefixList
	Entries map[int64][]PrefixListEntry
}

func (s *Service) registerPrefixLists() {
	register(s, "CreateManagedPrefixList", func(r request, in *CreateManagedPrefixListRequest) (*CreateManagedPrefixListResult, error) {
		if in.PrefixListName == "" || in.AddressFamily != "IPv4" && in.AddressFamily != "IPv6" || val(in.MaxEntries) < 1 {
			return nil, invalid("Prefix list name, address family and maximum size are required.")
		}
		p := prefixListRecord{ManagedPrefixList: ManagedPrefixList{PrefixListId: id("pl"), PrefixListName: in.PrefixListName, AddressFamily: in.AddressFamily, OwnerId: r.account, State: "create-complete", MaxEntries: in.MaxEntries, Version: ptr(int64(1)), Tags: tagged(in.TagSpecifications, "prefix-list")}, Entries: map[int64][]PrefixListEntry{}}
		p.PrefixListArn = arn(r, "prefix-list", p.PrefixListId)
		entries, err := modifyPrefixEntries(p, nil, in.Entries, nil)
		if err != nil {
			return nil, err
		}
		p.Entries[1] = entries
		return &CreateManagedPrefixListResult{PrefixList: &p.ManagedPrefixList}, put(r, prefixLists, p.PrefixListId, p)
	})
	register(s, "DescribeManagedPrefixLists", func(r request, in *DescribeManagedPrefixListsRequest) (*DescribeManagedPrefixListsResult, error) {
		items, err := selectRecords(r, prefixLists, in.PrefixListIds, func(p prefixListRecord) bool {
			return matches(in.Filters, p.Tags, fields{
				"prefix-list-id": {p.PrefixListId}, "prefix-list-name": {p.PrefixListName}, "owner-id": {p.OwnerId}, "state": {p.State},
			})
		})
		out := &DescribeManagedPrefixListsResult{PrefixLists: []ManagedPrefixList{}}
		for _, p := range items {
			out.PrefixLists = append(out.PrefixLists, p.ManagedPrefixList)
		}
		return out, err
	})
	register(s, "DescribePrefixLists", func(r request, in *DescribePrefixListsRequest) (*DescribePrefixListsResult, error) {
		items, err := selectRecords(r, prefixLists, in.PrefixListIds, func(p prefixListRecord) bool {
			return matches(in.Filters, p.Tags, fields{"prefix-list-id": {p.PrefixListId}, "prefix-list-name": {p.PrefixListName}})
		})
		out := &DescribePrefixListsResult{PrefixLists: []PrefixList{}}
		for _, p := range items {
			x := PrefixList{PrefixListId: p.PrefixListId, PrefixListName: p.PrefixListName}
			for _, e := range p.Entries[val(p.Version)] {
				x.Cidrs = append(x.Cidrs, e.Cidr)
			}
			out.PrefixLists = append(out.PrefixLists, x)
		}
		return out, err
	})
	register(s, "GetManagedPrefixListEntries", func(r request, in *GetManagedPrefixListEntriesRequest) (*GetManagedPrefixListEntriesResult, error) {
		p, err := get[prefixListRecord](r, prefixLists, in.PrefixListId)
		if err != nil {
			return nil, err
		}
		version := fallback(val(in.TargetVersion), val(p.Version))
		v, ok := p.Entries[version]
		if !ok {
			return nil, invalid("Prefix list version %d does not exist.", version)
		}
		return &GetManagedPrefixListEntriesResult{Entries: v}, nil
	})
	register(s, "ModifyManagedPrefixList", func(r request, in *ModifyManagedPrefixListRequest) (*ModifyManagedPrefixListResult, error) {
		p, err := get[prefixListRecord](r, prefixLists, in.PrefixListId)
		if err != nil {
			return nil, err
		}
		version := val(p.Version)
		if in.CurrentVersion != nil && val(in.CurrentVersion) != version {
			return nil, fault("InvalidPrefixListVersion", "The specified version is not the latest.")
		}
		p.PrefixListName = fallback(in.PrefixListName, p.PrefixListName)
		if in.MaxEntries != nil {
			p.MaxEntries = in.MaxEntries
		}
		entries, err := modifyPrefixEntries(p, p.Entries[version], in.AddEntries, in.RemoveEntries)
		if err != nil {
			return nil, err
		}
		if len(in.AddEntries)+len(in.RemoveEntries) > 0 {
			version++
			p.Version = ptr(version)
			p.Entries[version] = entries
		}
		p.State = "modify-complete"
		return &ModifyManagedPrefixListResult{PrefixList: &p.ManagedPrefixList}, put(r, prefixLists, p.PrefixListId, p)
	})
	register(s, "DeleteManagedPrefixList", func(r request, in *DeleteManagedPrefixListRequest) (*DeleteManagedPrefixListResult, error) {
		p, err := get[prefixListRecord](r, prefixLists, in.PrefixListId)
		if err != nil {
			return nil, err
		}
		p.State = "delete-complete"
		return &DeleteManagedPrefixListResult{PrefixList: &p.ManagedPrefixList}, erase(r, prefixLists, p.PrefixListId)
	})
}

func modifyPrefixEntries(p prefixListRecord, current []PrefixListEntry, add []AddPrefixListEntry, remove []RemovePrefixListEntry) ([]PrefixListEntry, error) {
	out := slices.Clone(current)
	for _, item := range remove {
		out = slices.DeleteFunc(out, func(e PrefixListEntry) bool { return e.Cidr == canonicalCIDR(item.Cidr) })
	}
	for _, item := range add {
		ip, err := netip.ParsePrefix(item.Cidr)
		if err != nil || ip.Addr().Is4() != (p.AddressFamily == "IPv4") {
			return nil, invalid("Invalid prefix list CIDR: %s", item.Cidr)
		}
		cidr := ip.Masked().String()
		if slices.ContainsFunc(out, func(e PrefixListEntry) bool { return e.Cidr == cidr }) {
			return nil, invalid("Duplicate prefix list CIDR: %s", cidr)
		}
		out = append(out, PrefixListEntry{Cidr: cidr, Description: item.Description})
	}
	if val(p.MaxEntries) < 1 || len(out) > val(p.MaxEntries) {
		return nil, invalid("Prefix list exceeds its maximum number of entries.")
	}
	return out, nil
}

func (s *Service) registerFlowLogs() {
	register(s, "CreateFlowLogs", func(r request, in *CreateFlowLogsRequest) (*CreateFlowLogsResult, error) {
		base, err := project[FlowLog](in)
		if err != nil {
			return nil, err
		}
		base.Tags = tagged(in.TagSpecifications, "vpc-flow-log")
		base.CreationTime = stamp(r.s.now())
		base.FlowLogStatus = "ACTIVE"
		base.DeliverLogsStatus = "SUCCESS"
		base.LogDestinationType = fallback(base.LogDestinationType, "cloud-watch-logs")
		base.MaxAggregationInterval = ptr(fallback(val(base.MaxAggregationInterval), 600))
		out := &CreateFlowLogsResult{ClientToken: in.ClientToken}
		for _, resourceID := range in.ResourceIds {
			x := base
			x.ResourceId = resourceID
			x.FlowLogId = id("fl")
			if err := put(r, flowLogs, x.FlowLogId, x); err != nil {
				return nil, err
			}
			out.FlowLogIds = append(out.FlowLogIds, x.FlowLogId)
		}
		return out, nil
	})
	register(s, "DescribeFlowLogs", func(r request, in *DescribeFlowLogsRequest) (*DescribeFlowLogsResult, error) {
		items, err := selectRecords(r, flowLogs, in.FlowLogIds, func(x FlowLog) bool {
			return matches(in.Filter, x.Tags, fields{"flow-log-id": {x.FlowLogId}, "resource-id": {x.ResourceId}, "traffic-type": {x.TrafficType}, "log-destination-type": {x.LogDestinationType}, "flow-log-status": {x.FlowLogStatus}})
		})
		return &DescribeFlowLogsResult{FlowLogs: items}, err
	})
	register(s, "DeleteFlowLogs", func(r request, in *DeleteFlowLogsRequest) (*DeleteFlowLogsResult, error) {
		for _, id := range in.FlowLogIds {
			if err := erase(r, flowLogs, id); err != nil {
				return nil, err
			}
		}
		return &DeleteFlowLogsResult{}, nil
	})
}
