package ec2

import (
	"fmt"
	"net/netip"
	"slices"
)

type vpcRecord struct {
	Vpc
	DNSHostnames, DNSSupport, UsageMetrics bool
}

func zones(region string) []string { return []string{region + "a", region + "b", region + "c"} }

func prefix(cidr string, minBits, maxBits int) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(cidr)
	if err != nil || !p.Addr().Is4() || p.Bits() < minBits || p.Bits() > maxBits {
		return netip.Prefix{}, invalid("Value (%s) for parameter cidrBlock is invalid.", cidr)
	}
	return p.Masked(), nil
}

func setupVPC(r request, cidr, tenancy string, isDefault bool, tags []Tag) (vpcRecord, error) {
	p, err := prefix(cidr, 16, 28)
	if err != nil {
		return vpcRecord{}, err
	}
	v := vpcRecord{Vpc: Vpc{VpcId: id("vpc"), CidrBlock: p.String(), OwnerId: r.account, State: "available",
		InstanceTenancy: fallback(tenancy, "default"), IsDefault: ptr(isDefault), Tags: tags,
		CidrBlockAssociationSet: []VpcCidrBlockAssociation{vpcAssociation(p.String())}},
		DNSSupport: true, DNSHostnames: isDefault}
	defaultDHCP, err := get[string](r, defaults, "initialized")
	if err != nil {
		return v, err
	}
	v.DhcpOptionsId = defaultDHCP
	g := newGroup(r, v.VpcId, "default", "default VPC security group", nil)
	g.IpPermissions = []IpPermission{{IpProtocol: "-1", UserIdGroupPairs: []UserIdGroupPair{{GroupId: g.GroupId, UserId: r.account}}}}
	rt := newRouteTable(r, v, nil)
	rt.Associations = []RouteTableAssociation{{Main: ptr(true), RouteTableId: rt.RouteTableId, RouteTableAssociationId: id("rtbassoc"), AssociationState: &RouteTableAssociationState{State: "associated"}}}
	acl := NetworkAcl{NetworkAclId: id("acl"), VpcId: v.VpcId, OwnerId: r.account, IsDefault: ptr(true)}
	for _, egress := range []bool{false, true} {
		acl.Entries = append(acl.Entries, NetworkAclEntry{RuleNumber: ptr(100), Protocol: "-1", RuleAction: "allow", Egress: ptr(egress), CidrBlock: "0.0.0.0/0"},
			NetworkAclEntry{RuleNumber: ptr(32767), Protocol: "-1", RuleAction: "deny", Egress: ptr(egress), CidrBlock: "0.0.0.0/0"})
	}
	for _, item := range []struct {
		k  resource
		id string
		v  any
	}{
		{vpcs, v.VpcId, v}, {routeTables, rt.RouteTableId, rt}, {acls, acl.NetworkAclId, acl},
	} {
		if err := put(r, item.k, item.id, item.v); err != nil {
			return v, err
		}
	}
	return v, saveGroup(r, g)
}

func vpcAssociation(cidr string) VpcCidrBlockAssociation {
	return VpcCidrBlockAssociation{AssociationId: id("vpc-cidr-assoc"), CidrBlock: cidr, CidrBlockState: &VpcCidrBlockState{State: "associated"}}
}

var defaults = resource{"regional-defaults", "InternalFailure"}

func seed(r request) (*success, error) {
	var exists int
	if err := r.QueryRow(`SELECT count(*) FROM ec2_resources WHERE region=? AND kind=?`, r.region, defaults.kind).Scan(&exists); err != nil || exists != 0 {
		return done(err)
	}
	d := DhcpOptions{DhcpOptionsId: id("dopt"), OwnerId: r.account, DhcpConfigurations: []DhcpConfiguration{
		{Key: "domain-name-servers", Values: []AttributeValue{{Value: "AmazonProvidedDNS"}}},
	}}
	if err := put(r, dhcps, d.DhcpOptionsId, d); err != nil {
		return nil, err
	}
	if err := put(r, defaults, "initialized", d.DhcpOptionsId); err != nil {
		return nil, err
	}
	_, err := defaultVPC(r)
	return done(err)
}

func defaultVPC(r request) (vpcRecord, error) {
	v, err := setupVPC(r, "172.31.0.0/16", "default", true, nil)
	if err != nil {
		return v, err
	}
	for i, zone := range zones(r.region) {
		if _, err := setupSubnet(r, v, fmt.Sprintf("172.31.%d.0/20", 16*i), zone, true, nil); err != nil {
			return v, err
		}
	}
	igw := InternetGateway{InternetGatewayId: id("igw"), OwnerId: r.account, Attachments: []InternetGatewayAttachment{{VpcId: v.VpcId, State: "available"}}}
	if err := put(r, gateways, igw.InternetGatewayId, igw); err != nil {
		return v, err
	}
	tables, err := records[RouteTable](r, routeTables)
	if err != nil {
		return v, err
	}
	for _, table := range tables {
		if table.data.VpcId == v.VpcId {
			table.data.Routes = append(table.data.Routes, Route{DestinationCidrBlock: "0.0.0.0/0", GatewayId: igw.InternetGatewayId, State: "active", Origin: "CreateRoute"})
			return v, put(r, routeTables, table.id, table.data)
		}
	}
	return v, nil
}

func setupSubnet(r request, v vpcRecord, cidr, zone string, isDefault bool, tags []Tag) (Subnet, error) {
	p, err := prefix(cidr, 16, 28)
	if err != nil {
		return Subnet{}, err
	}
	if !slices.Contains(zones(r.region), zone) {
		return Subnet{}, invalid("Invalid availability zone: %s", zone)
	}
	within := false
	for _, a := range v.CidrBlockAssociationSet {
		parent, err := netip.ParsePrefix(a.CidrBlock)
		if err == nil && parent.Bits() <= p.Bits() && parent.Contains(p.Addr()) {
			within = true
			break
		}
	}
	if !within {
		return Subnet{}, fault("InvalidSubnet.Range", "The CIDR '%s' is invalid.", cidr)
	}
	items, err := records[Subnet](r, subnets)
	if err != nil {
		return Subnet{}, err
	}
	for _, item := range items {
		existing, _ := netip.ParsePrefix(item.data.CidrBlock)
		if item.data.VpcId == v.VpcId && p.Overlaps(existing) {
			return Subnet{}, fault("InvalidSubnet.Conflict", "The CIDR '%s' conflicts with another subnet.", cidr)
		}
	}
	sub := Subnet{SubnetId: id("subnet"), VpcId: v.VpcId, OwnerId: r.account, AvailabilityZone: zone,
		AvailabilityZoneId: zoneID(r.region, zone), CidrBlock: p.String(), State: "available",
		DefaultForAz: ptr(isDefault), MapPublicIpOnLaunch: ptr(isDefault), Tags: tags,
		AvailableIpAddressCount: ptr((1 << (32 - p.Bits())) - 5), AssignIpv6AddressOnCreation: ptr(false), EnableDns64: ptr(false), Ipv6Native: ptr(false),
		PrivateDnsNameOptionsOnLaunch: &PrivateDnsNameOptionsOnLaunch{HostnameType: "ip-name", EnableResourceNameDnsARecord: ptr(false), EnableResourceNameDnsAAAARecord: ptr(false)}}
	sub.SubnetArn = arn(r, "subnet", sub.SubnetId)
	acl, err := records[NetworkAcl](r, acls)
	if err != nil {
		return sub, err
	}
	for _, a := range acl {
		if a.data.VpcId == v.VpcId && val(a.data.IsDefault) {
			a.data.Associations = append(a.data.Associations, NetworkAclAssociation{SubnetId: sub.SubnetId, NetworkAclId: a.id, NetworkAclAssociationId: id("aclassoc")})
			if err := put(r, acls, a.id, a.data); err != nil {
				return sub, err
			}
			break
		}
	}
	return sub, put(r, subnets, sub.SubnetId, sub)
}

func zoneID(region, zone string) string {
	if region == "us-east-1" {
		return "use1-az" + fmt.Sprint(1+int(zone[len(zone)-1]-'a'))
	}
	return region + "-az" + fmt.Sprint(1+int(zone[len(zone)-1]-'a'))
}

func (s *Service) registerVPC() {
	register(s, "CreateVpc", func(r request, in *CreateVpcRequest) (*CreateVpcResult, error) {
		if in.InstanceTenancy != "" && in.InstanceTenancy != "default" && in.InstanceTenancy != "dedicated" {
			return nil, invalid("Invalid instance tenancy: %s", in.InstanceTenancy)
		}
		v, err := setupVPC(r, in.CidrBlock, in.InstanceTenancy, false, tagged(in.TagSpecifications, "vpc"))
		if err != nil {
			return nil, err
		}
		if val(in.AmazonProvidedIpv6CidrBlock) || in.Ipv6CidrBlock != "" {
			associated, err := associateCIDR(r, &AssociateVpcCidrBlockRequest{VpcId: v.VpcId, AmazonProvidedIpv6CidrBlock: in.AmazonProvidedIpv6CidrBlock,
				Ipv6CidrBlock: in.Ipv6CidrBlock, Ipv6Pool: in.Ipv6Pool, Ipv6CidrBlockNetworkBorderGroup: in.Ipv6CidrBlockNetworkBorderGroup})
			if err != nil {
				return nil, err
			}
			v.Ipv6CidrBlockAssociationSet = []VpcIpv6CidrBlockAssociation{*associated.Ipv6CidrBlockAssociation}
		}
		return &CreateVpcResult{Vpc: &v.Vpc}, nil
	})
	register(s, "CreateDefaultVpc", func(r request, in *CreateDefaultVpcRequest) (*CreateDefaultVpcResult, error) {
		items, err := records[vpcRecord](r, vpcs)
		if err != nil {
			return nil, err
		}
		for _, v := range items {
			if val(v.data.IsDefault) {
				return nil, fault("DefaultVpcAlreadyExists", "A default VPC already exists for this account.")
			}
		}
		v, err := defaultVPC(r)
		return &CreateDefaultVpcResult{Vpc: &v.Vpc}, err
	})
	register(s, "DescribeVpcs", func(r request, in *DescribeVpcsRequest) (*DescribeVpcsResult, error) {
		items, err := selectRecords(r, vpcs, in.VpcIds, func(v vpcRecord) bool {
			return matches(in.Filters, v.Tags, fields{"vpc-id": {v.VpcId}, "cidr": {v.CidrBlock}, "cidr-block": {v.CidrBlock}, "is-default": {fmt.Sprint(val(v.IsDefault))}, "state": {v.State}, "owner-id": {v.OwnerId}, "dhcp-options-id": {v.DhcpOptionsId}})
		})
		out := &DescribeVpcsResult{Vpcs: []Vpc{}}
		for _, v := range items {
			out.Vpcs = append(out.Vpcs, v.Vpc)
		}
		return out, err
	})
	register(s, "DeleteVpc", deleteVPC)
	register(s, "DescribeVpcAttribute", describeVPCAttribute)
	register(s, "ModifyVpcAttribute", func(r request, in *ModifyVpcAttributeRequest) (*success, error) {
		v, err := get[vpcRecord](r, vpcs, in.VpcId)
		if err != nil {
			return nil, err
		}
		if in.EnableDnsHostnames != nil {
			v.DNSHostnames = val(in.EnableDnsHostnames.Value)
		}
		if in.EnableDnsSupport != nil {
			v.DNSSupport = val(in.EnableDnsSupport.Value)
		}
		if in.EnableNetworkAddressUsageMetrics != nil {
			v.UsageMetrics = val(in.EnableNetworkAddressUsageMetrics.Value)
		}
		return done(put(r, vpcs, in.VpcId, v))
	})
	register(s, "AssociateVpcCidrBlock", associateCIDR)
	register(s, "DisassociateVpcCidrBlock", disassociateCIDR)
	register(s, "CreateSubnet", func(r request, in *CreateSubnetRequest) (*CreateSubnetResult, error) {
		v, err := get[vpcRecord](r, vpcs, in.VpcId)
		if err != nil {
			return nil, err
		}
		zone := in.AvailabilityZone
		if zone == "" {
			for _, z := range zones(r.region) {
				if in.AvailabilityZoneId == "" || zoneID(r.region, z) == in.AvailabilityZoneId {
					zone = z
					break
				}
			}
		}
		sub, err := setupSubnet(r, v, in.CidrBlock, zone, false, tagged(in.TagSpecifications, "subnet"))
		if in.Ipv6CidrBlock != "" && err == nil {
			p, parseErr := netip.ParsePrefix(in.Ipv6CidrBlock)
			if parseErr != nil || !p.Addr().Is6() || p.Bits() != 64 {
				return nil, invalid("Invalid subnet IPv6 CIDR: %s", in.Ipv6CidrBlock)
			}
			if !slices.ContainsFunc(v.Ipv6CidrBlockAssociationSet, func(a VpcIpv6CidrBlockAssociation) bool {
				parent, _ := netip.ParsePrefix(a.Ipv6CidrBlock)
				return parent.Contains(p.Masked().Addr())
			}) {
				return nil, fault("InvalidSubnet.Range", "The CIDR '%s' is invalid.", in.Ipv6CidrBlock)
			}
			sub.Ipv6CidrBlockAssociationSet = []SubnetIpv6CidrBlockAssociation{{AssociationId: id("subnet-cidr-assoc"), Ipv6CidrBlock: in.Ipv6CidrBlock, Ipv6CidrBlockState: &SubnetCidrBlockState{State: "associated"}}}
			err = put(r, subnets, sub.SubnetId, sub)
		}
		return &CreateSubnetResult{Subnet: &sub}, err
	})
	register(s, "CreateDefaultSubnet", createDefaultSubnet)
	register(s, "DescribeSubnets", func(r request, in *DescribeSubnetsRequest) (*DescribeSubnetsResult, error) {
		items, err := selectRecords(r, subnets, in.SubnetIds, func(v Subnet) bool {
			return matches(in.Filters, v.Tags, fields{
				"subnet-id": {v.SubnetId}, "vpc-id": {v.VpcId}, "cidr-block": {v.CidrBlock}, "availability-zone": {v.AvailabilityZone},
				"availability-zone-id": {v.AvailabilityZoneId}, "default-for-az": {fmt.Sprint(val(v.DefaultForAz))}, "state": {v.State}, "owner-id": {v.OwnerId},
			})
		})
		return &DescribeSubnetsResult{Subnets: items}, err
	})
	register(s, "ModifySubnetAttribute", modifySubnet)
	register(s, "DeleteSubnet", deleteSubnet)
	s.registerRouting()
	s.registerSecurity()
	s.registerInterfaces()
}

func describeVPCAttribute(r request, in *DescribeVpcAttributeRequest) (*DescribeVpcAttributeResult, error) {
	v, err := get[vpcRecord](r, vpcs, in.VpcId)
	if err != nil {
		return nil, err
	}
	out := &DescribeVpcAttributeResult{VpcId: v.VpcId}
	switch in.Attribute {
	case "enableDnsSupport":
		out.EnableDnsSupport = &AttributeBooleanValue{Value: ptr(v.DNSSupport)}
	case "enableDnsHostnames":
		out.EnableDnsHostnames = &AttributeBooleanValue{Value: ptr(v.DNSHostnames)}
	case "enableNetworkAddressUsageMetrics":
		out.EnableNetworkAddressUsageMetrics = &AttributeBooleanValue{Value: ptr(v.UsageMetrics)}
	default:
		return nil, invalid("Invalid VPC attribute: %s", in.Attribute)
	}
	return out, nil
}

func deleteVPC(r request, in *DeleteVpcRequest) (*success, error) {
	if _, err := get[vpcRecord](r, vpcs, in.VpcId); err != nil {
		return nil, err
	}
	sub, err := records[Subnet](r, subnets)
	if err != nil {
		return nil, err
	}
	for _, item := range sub {
		if item.data.VpcId == in.VpcId {
			return nil, dependency("The vpc '%s' has dependencies and cannot be deleted.", in.VpcId)
		}
	}
	igws, err := records[InternetGateway](r, gateways)
	if err != nil {
		return nil, err
	}
	for _, g := range igws {
		for _, a := range g.data.Attachments {
			if a.VpcId == in.VpcId {
				return nil, dependency("The vpc '%s' has dependencies and cannot be deleted.", in.VpcId)
			}
		}
	}
	var dependent int
	err = r.QueryRow(`SELECT count(*) FROM ec2_resources WHERE region=? AND (
		(json_extract(body,'$.VpcId')=? AND (
			kind IN ('vpc-endpoint','natgateway','network-interface')
			OR (kind='network-acl' AND json_extract(body,'$.IsDefault')=0)
			OR (kind='security-group' AND json_extract(body,'$.GroupName')!='default')
			OR (kind='route-table' AND NOT EXISTS (
				SELECT 1 FROM json_each(body,'$.Associations') WHERE json_extract(value,'$.Main')=1
			))
		))
		OR (kind='egress-only-internet-gateway' AND json_extract(body,'$.Attachments[0].VpcId')=?)
		OR (kind='vpc-peering-connection' AND (
			json_extract(body,'$.RequesterVpcInfo.VpcId')=? OR json_extract(body,'$.AccepterVpcInfo.VpcId')=?
		))
	)`, r.region, in.VpcId, in.VpcId, in.VpcId, in.VpcId).Scan(&dependent)
	if err != nil {
		return nil, err
	}
	if dependent > 0 {
		return nil, dependency("The vpc '%s' has dependencies and cannot be deleted.", in.VpcId)
	}
	_, err = r.Exec(`DELETE FROM ec2_resources WHERE region=? AND kind='security-group-rule'
		AND json_extract(body,'$.GroupId') IN (SELECT id FROM ec2_resources
			WHERE region=? AND kind='security-group' AND json_extract(body,'$.VpcId')=?)`, r.region, r.region, in.VpcId)
	if err != nil {
		return nil, err
	}
	_, err = r.Exec(`DELETE FROM ec2_resources WHERE region=? AND kind IN ('vpc','network-acl','route-table','security-group') AND json_extract(body,'$.VpcId')=?`, r.region, in.VpcId)
	return done(err)
}

func associateCIDR(r request, in *AssociateVpcCidrBlockRequest) (*AssociateVpcCidrBlockResult, error) {
	v, err := get[vpcRecord](r, vpcs, in.VpcId)
	if err != nil {
		return nil, err
	}
	out := &AssociateVpcCidrBlockResult{VpcId: v.VpcId}
	if val(in.AmazonProvidedIpv6CidrBlock) || in.Ipv6CidrBlock != "" {
		cidr := in.Ipv6CidrBlock
		if cidr == "" {
			cidr = fmt.Sprintf("2001:db8:%s:%s00::/56", v.VpcId[4:8], v.VpcId[8:10])
		}
		p, err := netip.ParsePrefix(cidr)
		if err != nil || !p.Addr().Is6() || p.Bits() > 64 {
			return nil, invalid("Invalid IPv6 CIDR block: %s", cidr)
		}
		for _, a := range v.Ipv6CidrBlockAssociationSet {
			old, _ := netip.ParsePrefix(a.Ipv6CidrBlock)
			if p.Overlaps(old) {
				return nil, invalid("The CIDR '%s' overlaps an existing CIDR.", cidr)
			}
		}
		a := VpcIpv6CidrBlockAssociation{AssociationId: id("vpc-cidr-assoc"), Ipv6CidrBlock: p.Masked().String(), Ipv6CidrBlockState: &VpcCidrBlockState{State: "associated"}, NetworkBorderGroup: fallback(in.Ipv6CidrBlockNetworkBorderGroup, r.region), Ipv6Pool: in.Ipv6Pool}
		if err := updateLocalRoutes(r, v.VpcId, a.Ipv6CidrBlock, true); err != nil {
			return nil, err
		}
		v.Ipv6CidrBlockAssociationSet = append(v.Ipv6CidrBlockAssociationSet, a)
		out.Ipv6CidrBlockAssociation = &a
	} else {
		p, err := prefix(in.CidrBlock, 16, 28)
		if err != nil {
			return nil, err
		}
		for _, a := range v.CidrBlockAssociationSet {
			existing, _ := netip.ParsePrefix(a.CidrBlock)
			if p.Overlaps(existing) {
				return nil, invalid("The CIDR '%s' overlaps an existing CIDR.", in.CidrBlock)
			}
		}
		a := vpcAssociation(p.String())
		v.CidrBlockAssociationSet = append(v.CidrBlockAssociationSet, a)
		out.CidrBlockAssociation = &a
		if err := updateLocalRoutes(r, v.VpcId, p.String(), true); err != nil {
			return nil, err
		}
	}
	return out, put(r, vpcs, v.VpcId, v)
}

func disassociateCIDR(r request, in *DisassociateVpcCidrBlockRequest) (*DisassociateVpcCidrBlockResult, error) {
	items, err := records[vpcRecord](r, vpcs)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		v := item.data
		for i, a := range v.CidrBlockAssociationSet {
			if a.AssociationId != in.AssociationId {
				continue
			}
			if a.CidrBlock == v.CidrBlock {
				return nil, invalid("Cannot disassociate the primary CIDR block.")
			}
			parent, _ := netip.ParsePrefix(a.CidrBlock)
			subs, err := records[Subnet](r, subnets)
			if err != nil {
				return nil, err
			}
			for _, sub := range subs {
				p, _ := netip.ParsePrefix(sub.data.CidrBlock)
				if sub.data.VpcId == v.VpcId && parent.Contains(p.Addr()) {
					return nil, dependency("The CIDR block has dependent subnets.")
				}
			}
			v.CidrBlockAssociationSet = slices.Delete(v.CidrBlockAssociationSet, i, i+1)
			a.CidrBlockState.State = "disassociated"
			if err := updateLocalRoutes(r, v.VpcId, a.CidrBlock, false); err != nil {
				return nil, err
			}
			return &DisassociateVpcCidrBlockResult{VpcId: v.VpcId, CidrBlockAssociation: &a}, put(r, vpcs, v.VpcId, v)
		}
		for i, a := range v.Ipv6CidrBlockAssociationSet {
			if a.AssociationId != in.AssociationId {
				continue
			}
			v.Ipv6CidrBlockAssociationSet = slices.Delete(v.Ipv6CidrBlockAssociationSet, i, i+1)
			subs, err := records[Subnet](r, subnets)
			if err != nil {
				return nil, err
			}
			parent, _ := netip.ParsePrefix(a.Ipv6CidrBlock)
			for _, sub := range subs {
				if sub.data.VpcId != v.VpcId {
					continue
				}
				for _, cidr := range sub.data.Ipv6CidrBlockAssociationSet {
					p, _ := netip.ParsePrefix(cidr.Ipv6CidrBlock)
					if parent.Contains(p.Addr()) {
						return nil, dependency("The CIDR block has dependent subnets.")
					}
				}
			}
			if err := updateLocalRoutes(r, v.VpcId, a.Ipv6CidrBlock, false); err != nil {
				return nil, err
			}
			a.Ipv6CidrBlockState.State = "disassociated"
			return &DisassociateVpcCidrBlockResult{VpcId: v.VpcId, Ipv6CidrBlockAssociation: &a}, put(r, vpcs, v.VpcId, v)
		}
	}
	return nil, fault("InvalidVpcCidrBlockAssociationID.NotFound", "The association '%s' does not exist", in.AssociationId)
}

func createDefaultSubnet(r request, in *CreateDefaultSubnetRequest) (*CreateDefaultSubnetResult, error) {
	v, err := findDefaultVPC(r)
	if err != nil {
		return nil, err
	}
	i := slices.Index(zones(r.region), in.AvailabilityZone)
	if i < 0 {
		return nil, invalid("Invalid availability zone: %s", in.AvailabilityZone)
	}
	sub, err := setupSubnet(r, v, fmt.Sprintf("172.31.%d.0/20", 16*i), in.AvailabilityZone, true, nil)
	return &CreateDefaultSubnetResult{Subnet: &sub}, err
}

func findDefaultVPC(r request) (vpcRecord, error) {
	items, err := records[vpcRecord](r, vpcs)
	if err != nil {
		return vpcRecord{}, err
	}
	for _, v := range items {
		if val(v.data.IsDefault) {
			return v.data, nil
		}
	}
	return vpcRecord{}, fault("VPCIdNotSpecified", "No default VPC for this user.")
}

func modifySubnet(r request, in *ModifySubnetAttributeRequest) (*success, error) {
	v, err := get[Subnet](r, subnets, in.SubnetId)
	if err != nil {
		return nil, err
	}
	if in.MapPublicIpOnLaunch != nil {
		v.MapPublicIpOnLaunch = in.MapPublicIpOnLaunch.Value
	}
	if in.AssignIpv6AddressOnCreation != nil {
		v.AssignIpv6AddressOnCreation = in.AssignIpv6AddressOnCreation.Value
	}
	if in.EnableDns64 != nil {
		v.EnableDns64 = in.EnableDns64.Value
	}
	if in.PrivateDnsHostnameTypeOnLaunch != "" {
		v.PrivateDnsNameOptionsOnLaunch.HostnameType = in.PrivateDnsHostnameTypeOnLaunch
	}
	if in.EnableResourceNameDnsARecordOnLaunch != nil {
		v.PrivateDnsNameOptionsOnLaunch.EnableResourceNameDnsARecord = in.EnableResourceNameDnsARecordOnLaunch.Value
	}
	if in.EnableResourceNameDnsAAAARecordOnLaunch != nil {
		v.PrivateDnsNameOptionsOnLaunch.EnableResourceNameDnsAAAARecord = in.EnableResourceNameDnsAAAARecordOnLaunch.Value
	}
	return done(put(r, subnets, v.SubnetId, v))
}

func deleteSubnet(r request, in *DeleteSubnetRequest) (*success, error) {
	v, err := get[Subnet](r, subnets, in.SubnetId)
	if err != nil {
		return nil, err
	}
	nics, err := records[NetworkInterface](r, interfaces)
	if err != nil {
		return nil, err
	}
	for _, n := range nics {
		if n.data.SubnetId == v.SubnetId {
			return nil, dependency("The subnet '%s' has dependencies and cannot be deleted.", v.SubnetId)
		}
	}
	ns, err := records[NatGateway](r, nats)
	if err != nil {
		return nil, err
	}
	for _, n := range ns {
		if n.data.SubnetId == v.SubnetId {
			return nil, dependency("The subnet '%s' has dependencies and cannot be deleted.", v.SubnetId)
		}
	}
	as, err := records[NetworkAcl](r, acls)
	if err != nil {
		return nil, err
	}
	for _, a := range as {
		a.data.Associations = slices.DeleteFunc(a.data.Associations, func(x NetworkAclAssociation) bool { return x.SubnetId == v.SubnetId })
		if err := put(r, acls, a.id, a.data); err != nil {
			return nil, err
		}
	}
	tables, err := records[RouteTable](r, routeTables)
	if err != nil {
		return nil, err
	}
	for _, table := range tables {
		old := len(table.data.Associations)
		table.data.Associations = slices.DeleteFunc(table.data.Associations, func(a RouteTableAssociation) bool { return a.SubnetId == v.SubnetId })
		if len(table.data.Associations) != old {
			if err := put(r, routeTables, table.id, table.data); err != nil {
				return nil, err
			}
		}
	}
	return done(erase(r, subnets, v.SubnetId))
}
