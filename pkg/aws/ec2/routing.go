package ec2

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

var egressGateways = resource{"egress-only-internet-gateway", "InvalidEgressOnlyInternetGatewayId.NotFound"}

func newRouteTable(r request, v vpcRecord, tags []Tag) RouteTable {
	rt := RouteTable{RouteTableId: id("rtb"), VpcId: v.VpcId, OwnerId: r.account, Tags: tags}
	for _, a := range v.CidrBlockAssociationSet {
		rt.Routes = append(rt.Routes, localRoute(a.CidrBlock))
	}
	for _, a := range v.Ipv6CidrBlockAssociationSet {
		rt.Routes = append(rt.Routes, localRoute(a.Ipv6CidrBlock))
	}
	return rt
}

func localRoute(cidr string) Route {
	route := Route{GatewayId: "local", Origin: "CreateRouteTable", State: "active"}
	if strings.Contains(cidr, ":") {
		route.DestinationIpv6CidrBlock = cidr
	} else {
		route.DestinationCidrBlock = cidr
	}
	return route
}

func updateLocalRoutes(r request, vpc, cidr string, add bool) error {
	items, err := records[RouteTable](r, routeTables)
	if err != nil {
		return err
	}
	for _, item := range items {
		rt := item.data
		if rt.VpcId != vpc {
			continue
		}
		if add {
			rt.Routes = append(rt.Routes, localRoute(cidr))
		} else {
			rt.Routes = slices.DeleteFunc(rt.Routes, func(a Route) bool {
				return (a.DestinationCidrBlock == cidr || a.DestinationIpv6CidrBlock == cidr) && a.GatewayId == "local"
			})
		}
		if err := put(r, routeTables, item.id, rt); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) registerRouting() {
	register(s, "CreateRouteTable", func(r request, in *CreateRouteTableRequest) (*CreateRouteTableResult, error) {
		v, err := get[vpcRecord](r, vpcs, in.VpcId)
		if err != nil {
			return nil, err
		}
		rt := newRouteTable(r, v, tagged(in.TagSpecifications, "route-table"))
		return &CreateRouteTableResult{RouteTable: &rt}, put(r, routeTables, rt.RouteTableId, rt)
	})
	register(s, "DescribeRouteTables", func(r request, in *DescribeRouteTablesRequest) (*DescribeRouteTablesResult, error) {
		items, err := selectRecords(r, routeTables, in.RouteTableIds, func(rt RouteTable) bool {
			f := fields{"vpc-id": {rt.VpcId}, "route-table-id": {rt.RouteTableId}, "owner-id": {rt.OwnerId}}
			for _, a := range rt.Associations {
				f["association.main"] = append(f["association.main"], fmt.Sprint(val(a.Main)))
				f["association.subnet-id"] = append(f["association.subnet-id"], a.SubnetId)
				f["association.route-table-association-id"] = append(f["association.route-table-association-id"], a.RouteTableAssociationId)
			}
			return matches(in.Filters, rt.Tags, f)
		})
		return &DescribeRouteTablesResult{RouteTables: items}, err
	})
	register(s, "DeleteRouteTable", func(r request, in *DeleteRouteTableRequest) (*success, error) {
		rt, err := get[RouteTable](r, routeTables, in.RouteTableId)
		if err != nil {
			return nil, err
		}
		if len(rt.Associations) > 0 {
			return nil, dependency("The route table '%s' has dependencies and cannot be deleted.", rt.RouteTableId)
		}
		return done(erase(r, routeTables, rt.RouteTableId))
	})
	register(s, "AssociateRouteTable", func(r request, in *AssociateRouteTableRequest) (*AssociateRouteTableResult, error) {
		rt, err := get[RouteTable](r, routeTables, in.RouteTableId)
		if err != nil {
			return nil, err
		}
		if in.SubnetId != "" {
			sub, err := get[Subnet](r, subnets, in.SubnetId)
			if err != nil {
				return nil, err
			}
			if sub.VpcId != rt.VpcId {
				return nil, invalid("Subnet and route table belong to different VPCs.")
			}
		}
		tables, err := records[RouteTable](r, routeTables)
		if err != nil {
			return nil, err
		}
		for _, table := range tables {
			for _, a := range table.data.Associations {
				if (in.SubnetId != "" && a.SubnetId == in.SubnetId) || (in.GatewayId != "" && a.GatewayId == in.GatewayId) {
					if table.id == rt.RouteTableId {
						return &AssociateRouteTableResult{AssociationId: a.RouteTableAssociationId, AssociationState: a.AssociationState}, nil
					}
					return nil, fault("Resource.AlreadyAssociated", "The resource is already associated with a route table.")
				}
			}
		}
		a := RouteTableAssociation{RouteTableAssociationId: id("rtbassoc"), Main: ptr(false), RouteTableId: rt.RouteTableId, SubnetId: in.SubnetId, GatewayId: in.GatewayId, AssociationState: &RouteTableAssociationState{State: "associated"}}
		rt.Associations = append(rt.Associations, a)
		return &AssociateRouteTableResult{AssociationId: a.RouteTableAssociationId, AssociationState: a.AssociationState}, put(r, routeTables, rt.RouteTableId, rt)
	})
	register(s, "DisassociateRouteTable", func(r request, in *DisassociateRouteTableRequest) (*success, error) {
		rt, a, err := findRouteAssociation(r, in.AssociationId)
		if err != nil {
			return nil, err
		}
		if val(a.Main) {
			return nil, dependency("The main route table cannot be disassociated.")
		}
		return done(removeRouteAssociation(r, rt, in.AssociationId))
	})
	register(s, "ReplaceRouteTableAssociation", func(r request, in *ReplaceRouteTableAssociationRequest) (*ReplaceRouteTableAssociationResult, error) {
		old, a, err := findRouteAssociation(r, in.AssociationId)
		if err != nil {
			return nil, err
		}
		if err := removeRouteAssociation(r, old, in.AssociationId); err != nil {
			return nil, err
		}
		rt, err := get[RouteTable](r, routeTables, in.RouteTableId)
		if err != nil {
			return nil, err
		}
		if old.VpcId != rt.VpcId {
			return nil, invalid("Route tables belong to different VPCs.")
		}
		a.RouteTableAssociationId = id("rtbassoc")
		a.RouteTableId = rt.RouteTableId
		rt.Associations = append(rt.Associations, a)
		return &ReplaceRouteTableAssociationResult{NewAssociationId: a.RouteTableAssociationId, AssociationState: a.AssociationState}, put(r, routeTables, rt.RouteTableId, rt)
	})
	register(s, "CreateRoute", func(r request, in *CreateRouteRequest) (*CreateRouteResult, error) {
		route, err := project[Route](in)
		if err != nil {
			return nil, err
		}
		return &CreateRouteResult{Return: ptr(true)}, changeRoute(r, in.RouteTableId, route, "create")
	})
	register(s, "ReplaceRoute", func(r request, in *ReplaceRouteRequest) (*success, error) {
		route, err := project[Route](in)
		if err != nil {
			return nil, err
		}
		return done(changeRoute(r, in.RouteTableId, route, "replace"))
	})
	register(s, "DeleteRoute", func(r request, in *DeleteRouteRequest) (*success, error) {
		route, err := project[Route](in)
		if err != nil {
			return nil, err
		}
		return done(changeRoute(r, in.RouteTableId, route, "delete"))
	})
	s.registerGateways()
	s.registerAddresses()
}

func findRouteAssociation(r request, id string) (RouteTable, RouteTableAssociation, error) {
	items, err := records[RouteTable](r, routeTables)
	if err == nil {
		for _, item := range items {
			for _, a := range item.data.Associations {
				if a.RouteTableAssociationId == id {
					return item.data, a, nil
				}
			}
		}
		err = fault("InvalidAssociationID.NotFound", "The association ID '%s' does not exist", id)
	}
	return RouteTable{}, RouteTableAssociation{}, err
}
func removeRouteAssociation(r request, rt RouteTable, id string) error {
	rt.Associations = slices.DeleteFunc(rt.Associations, func(a RouteTableAssociation) bool { return a.RouteTableAssociationId == id })
	return put(r, routeTables, rt.RouteTableId, rt)
}
func changeRoute(r request, id string, route Route, action string) error {
	rt, err := get[RouteTable](r, routeTables, id)
	if err != nil {
		return err
	}
	if route.DestinationCidrBlock == "" && route.DestinationIpv6CidrBlock == "" && route.DestinationPrefixListId == "" {
		return invalid("A route destination is required.")
	}
	for _, cidr := range []*string{&route.DestinationCidrBlock, &route.DestinationIpv6CidrBlock} {
		if *cidr != "" {
			p, err := netip.ParsePrefix(*cidr)
			if err != nil {
				return invalid("Invalid route destination %s", *cidr)
			}
			*cidr = p.Masked().String()
		}
	}
	i := slices.IndexFunc(rt.Routes, func(old Route) bool {
		return old.DestinationCidrBlock == route.DestinationCidrBlock && old.DestinationIpv6CidrBlock == route.DestinationIpv6CidrBlock && old.DestinationPrefixListId == route.DestinationPrefixListId
	})
	route.State, route.Origin = "active", "CreateRoute"
	switch action {
	case "create":
		if i >= 0 {
			return fault("RouteAlreadyExists", "The route already exists.")
		}
		rt.Routes = append(rt.Routes, route)
	case "replace":
		if i < 0 {
			return fault("InvalidRoute.NotFound", "The route does not exist.")
		}
		rt.Routes[i] = route
	case "delete":
		if i >= 0 {
			if rt.Routes[i].Origin == "CreateRouteTable" {
				return invalid("Cannot delete a local route.")
			}
			rt.Routes = slices.Delete(rt.Routes, i, i+1)
		}
	}
	return put(r, routeTables, id, rt)
}

func (s *Service) registerGateways() {
	register(s, "CreateInternetGateway", func(r request, in *CreateInternetGatewayRequest) (*CreateInternetGatewayResult, error) {
		g := InternetGateway{InternetGatewayId: id("igw"), OwnerId: r.account, Tags: tagged(in.TagSpecifications, "internet-gateway")}
		return &CreateInternetGatewayResult{InternetGateway: &g}, put(r, gateways, g.InternetGatewayId, g)
	})
	register(s, "DescribeInternetGateways", func(r request, in *DescribeInternetGatewaysRequest) (*DescribeInternetGatewaysResult, error) {
		items, err := selectRecords(r, gateways, in.InternetGatewayIds, func(g InternetGateway) bool {
			f := fields{"internet-gateway-id": {g.InternetGatewayId}, "owner-id": {g.OwnerId}}
			for _, a := range g.Attachments {
				f["attachment.vpc-id"] = append(f["attachment.vpc-id"], a.VpcId)
				f["attachment.state"] = append(f["attachment.state"], a.State)
			}
			return matches(in.Filters, g.Tags, f)
		})
		return &DescribeInternetGatewaysResult{InternetGateways: items}, err
	})
	register(s, "AttachInternetGateway", func(r request, in *AttachInternetGatewayRequest) (*success, error) {
		g, err := get[InternetGateway](r, gateways, in.InternetGatewayId)
		if err != nil {
			return nil, err
		}
		if _, err := get[vpcRecord](r, vpcs, in.VpcId); err != nil {
			return nil, err
		}
		if len(g.Attachments) > 0 {
			return nil, fault("Resource.AlreadyAssociated", "The internet gateway is already attached.")
		}
		all, err := records[InternetGateway](r, gateways)
		if err != nil {
			return nil, err
		}
		for _, x := range all {
			for _, a := range x.data.Attachments {
				if a.VpcId == in.VpcId {
					return nil, fault("Resource.AlreadyAssociated", "The VPC already has an internet gateway attached.")
				}
			}
		}
		g.Attachments = []InternetGatewayAttachment{{VpcId: in.VpcId, State: "available"}}
		return done(put(r, gateways, g.InternetGatewayId, g))
	})
	register(s, "DetachInternetGateway", func(r request, in *DetachInternetGatewayRequest) (*success, error) {
		g, err := get[InternetGateway](r, gateways, in.InternetGatewayId)
		if err != nil {
			return nil, err
		}
		g.Attachments = slices.DeleteFunc(g.Attachments, func(a InternetGatewayAttachment) bool { return a.VpcId == in.VpcId })
		return done(put(r, gateways, g.InternetGatewayId, g))
	})
	register(s, "DeleteInternetGateway", func(r request, in *DeleteInternetGatewayRequest) (*success, error) {
		g, err := get[InternetGateway](r, gateways, in.InternetGatewayId)
		if err != nil {
			return nil, err
		}
		if len(g.Attachments) > 0 {
			return nil, dependency("Internet gateway '%s' is attached to a VPC.", g.InternetGatewayId)
		}
		return done(erase(r, gateways, g.InternetGatewayId))
	})
	register(s, "CreateNatGateway", createNAT)
	register(s, "DescribeNatGateways", func(r request, in *DescribeNatGatewaysRequest) (*DescribeNatGatewaysResult, error) {
		items, err := selectRecords(r, nats, in.NatGatewayIds, func(n NatGateway) bool {
			return matches(in.Filter, n.Tags, fields{"nat-gateway-id": {n.NatGatewayId}, "vpc-id": {n.VpcId}, "subnet-id": {n.SubnetId}, "state": {n.State}, "connectivity-type": {n.ConnectivityType}})
		})
		return &DescribeNatGatewaysResult{NatGateways: items}, err
	})
	register(s, "DeleteNatGateway", deleteNAT)
	register(s, "CreateEgressOnlyInternetGateway", func(r request, in *CreateEgressOnlyInternetGatewayRequest) (*CreateEgressOnlyInternetGatewayResult, error) {
		if _, err := get[vpcRecord](r, vpcs, in.VpcId); err != nil {
			return nil, err
		}
		g := EgressOnlyInternetGateway{EgressOnlyInternetGatewayId: id("eigw"), Attachments: []InternetGatewayAttachment{{VpcId: in.VpcId, State: "attached"}}, Tags: tagged(in.TagSpecifications, "egress-only-internet-gateway")}
		return &CreateEgressOnlyInternetGatewayResult{EgressOnlyInternetGateway: &g}, put(r, egressGateways, g.EgressOnlyInternetGatewayId, g)
	})
	register(s, "DescribeEgressOnlyInternetGateways", func(r request, in *DescribeEgressOnlyInternetGatewaysRequest) (*DescribeEgressOnlyInternetGatewaysResult, error) {
		items, err := selectRecords(r, egressGateways, in.EgressOnlyInternetGatewayIds, func(g EgressOnlyInternetGateway) bool {
			f := fields{"egress-only-internet-gateway-id": {g.EgressOnlyInternetGatewayId}}
			for _, a := range g.Attachments {
				f["attachment.vpc-id"] = append(f["attachment.vpc-id"], a.VpcId)
			}
			return matches(in.Filters, g.Tags, f)
		})
		return &DescribeEgressOnlyInternetGatewaysResult{EgressOnlyInternetGateways: items}, err
	})
	register(s, "DeleteEgressOnlyInternetGateway", func(r request, in *DeleteEgressOnlyInternetGatewayRequest) (*DeleteEgressOnlyInternetGatewayResult, error) {
		return &DeleteEgressOnlyInternetGatewayResult{ReturnCode: ptr(true)}, erase(r, egressGateways, in.EgressOnlyInternetGatewayId)
	})
}

func createNAT(r request, in *CreateNatGatewayRequest) (*CreateNatGatewayResult, error) {
	sub, err := get[Subnet](r, subnets, in.SubnetId)
	if err != nil {
		return nil, err
	}
	n := NatGateway{NatGatewayId: id("nat"), State: "available", SubnetId: sub.SubnetId, VpcId: sub.VpcId, CreateTime: stamp(r.s.now()),
		Tags: tagged(in.TagSpecifications, "natgateway"), ConnectivityType: fallback(in.ConnectivityType, "public")}
	nic, err := newNIC(r, sub, in.PrivateIpAddress, "Interface for NAT Gateway "+n.NatGatewayId, nil, nil)
	if err != nil {
		return nil, err
	}
	nic.Status = "in-use"
	nic.InterfaceType = "nat_gateway"
	if err := put(r, interfaces, nic.NetworkInterfaceId, nic); err != nil {
		return nil, err
	}
	a := NatGatewayAddress{NetworkInterfaceId: nic.NetworkInterfaceId, PrivateIp: nic.PrivateIpAddress, IsPrimary: ptr(true), Status: "succeeded"}
	if n.ConnectivityType == "public" {
		ip, err := get[Address](r, addresses, in.AllocationId)
		if err != nil {
			return nil, err
		}
		if ip.AssociationId != "" {
			return nil, fault("Resource.AlreadyAssociated", "The address is already associated.")
		}
		ip.AssociationId, ip.NetworkInterfaceId, ip.PrivateIpAddress = id("eipassoc"), nic.NetworkInterfaceId, nic.PrivateIpAddress
		a.AllocationId, a.AssociationId, a.PublicIp = ip.AllocationId, ip.AssociationId, ip.PublicIp
		if err := put(r, addresses, ip.AllocationId, ip); err != nil {
			return nil, err
		}
	}
	n.NatGatewayAddresses = []NatGatewayAddress{a}
	return &CreateNatGatewayResult{NatGateway: &n, ClientToken: in.ClientToken}, put(r, nats, n.NatGatewayId, n)
}

func deleteNAT(r request, in *DeleteNatGatewayRequest) (*DeleteNatGatewayResult, error) {
	n, err := get[NatGateway](r, nats, in.NatGatewayId)
	if err != nil {
		return nil, err
	}
	for _, a := range n.NatGatewayAddresses {
		if a.AllocationId != "" {
			if err := clearAddress(r, a.AllocationId); err != nil {
				return nil, err
			}
		}
		if err := removeNIC(r, a.NetworkInterfaceId); err != nil {
			return nil, err
		}
	}
	return &DeleteNatGatewayResult{NatGatewayId: n.NatGatewayId}, erase(r, nats, n.NatGatewayId)
}

func (s *Service) registerAddresses() {
	register(s, "AllocateAddress", func(r request, in *AllocateAddressRequest) (*AllocateAddressResult, error) {
		ip, err := publicIP(r)
		if err != nil {
			return nil, err
		}
		a := Address{AllocationId: id("eipalloc"), Domain: "vpc", PublicIp: ip, PublicIpv4Pool: fallback(in.PublicIpv4Pool, "amazon"), NetworkBorderGroup: fallback(in.NetworkBorderGroup, r.region), Tags: tagged(in.TagSpecifications, "elastic-ip")}
		if err := put(r, addresses, a.AllocationId, a); err != nil {
			return nil, err
		}
		out, err := project[AllocateAddressResult](a)
		return &out, err
	})
	register(s, "DescribeAddresses", func(r request, in *DescribeAddressesRequest) (*DescribeAddressesResult, error) {
		items, err := selectRecords(r, addresses, in.AllocationIds, func(a Address) bool {
			return (len(in.PublicIps) == 0 || slices.Contains(in.PublicIps, a.PublicIp)) && matches(in.Filters, a.Tags, fields{"allocation-id": {a.AllocationId}, "association-id": {a.AssociationId}, "public-ip": {a.PublicIp}, "instance-id": {a.InstanceId}, "network-interface-id": {a.NetworkInterfaceId}, "domain": {a.Domain}})
		})
		return &DescribeAddressesResult{Addresses: items}, err
	})
	register(s, "AssociateAddress", func(r request, in *AssociateAddressRequest) (*AssociateAddressResult, error) {
		a, err := get[Address](r, addresses, in.AllocationId)
		if err != nil {
			return nil, err
		}
		nicID := in.NetworkInterfaceId
		if in.InstanceId != "" {
			i, err := get[instanceRecord](r, instances, in.InstanceId)
			if err != nil {
				return nil, err
			}
			nicID = i.NIC
		}
		nic, err := get[NetworkInterface](r, interfaces, nicID)
		if err != nil {
			return nil, err
		}
		if a.AssociationId != "" && in.AllowReassociation != nil && !val(in.AllowReassociation) {
			return nil, fault("Resource.AlreadyAssociated", "The address is already associated.")
		}
		a.AssociationId = id("eipassoc")
		a.InstanceId, a.NetworkInterfaceId, a.PrivateIpAddress, a.NetworkInterfaceOwnerId = in.InstanceId, nicID, fallback(in.PrivateIpAddress, nic.PrivateIpAddress), r.account
		return &AssociateAddressResult{AssociationId: a.AssociationId}, put(r, addresses, a.AllocationId, a)
	})
	register(s, "DisassociateAddress", func(r request, in *DisassociateAddressRequest) (*success, error) {
		items, err := records[Address](r, addresses)
		if err != nil {
			return nil, err
		}
		for _, a := range items {
			if (in.AssociationId != "" && a.data.AssociationId == in.AssociationId) || (in.PublicIp != "" && a.data.PublicIp == in.PublicIp) {
				return done(clearAddress(r, a.id))
			}
		}
		return nil, fault("InvalidAssociationID.NotFound", "The association '%s' does not exist", in.AssociationId)
	})
	register(s, "ReleaseAddress", func(r request, in *ReleaseAddressRequest) (*success, error) {
		a, err := get[Address](r, addresses, in.AllocationId)
		if err != nil {
			return nil, err
		}
		if a.AssociationId != "" {
			return nil, fault("InvalidIPAddress.InUse", "The address '%s' is in use.", a.PublicIp)
		}
		return done(erase(r, addresses, a.AllocationId))
	})
}

func publicIP(r request) (string, error) {
	allocated, err := records[Address](r, addresses)
	if err != nil {
		return "", err
	}
	vms, err := records[instanceRecord](r, instances)
	if err != nil {
		return "", err
	}
	used := map[string]bool{}
	for _, a := range allocated {
		used[a.data.PublicIp] = true
	}
	for _, vm := range vms {
		if vm.data.State != nil && vm.data.State.Name != "terminated" {
			used[vm.data.PublicIpAddress] = true
		}
	}
	for i := 1; i < 65535; i++ {
		ip := fmt.Sprintf("198.18.%d.%d", i/256, i%256)
		if !used[ip] {
			return ip, nil
		}
	}
	return "", fault("AddressLimitExceeded", "No public IP addresses are available.")
}
func clearAddress(r request, id string) error {
	a, err := get[Address](r, addresses, id)
	if err != nil {
		return err
	}
	a.AssociationId, a.InstanceId, a.NetworkInterfaceId, a.PrivateIpAddress, a.NetworkInterfaceOwnerId = "", "", "", "", ""
	return put(r, addresses, id, a)
}
