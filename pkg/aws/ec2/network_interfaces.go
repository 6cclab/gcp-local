package ec2

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

func groupIdentifiers(r request, vpc string, ids, names []string) ([]GroupIdentifier, error) {
	out := []GroupIdentifier{}
	for _, id := range ids {
		g, err := get[SecurityGroup](r, groups, id)
		if err != nil {
			return nil, err
		}
		if g.VpcId != vpc {
			return nil, invalid("Security group and subnet belong to different VPCs.")
		}
		out = append(out, GroupIdentifier{GroupId: g.GroupId, GroupName: g.GroupName})
	}
	if len(ids) == 0 && len(names) == 0 {
		names = []string{"default"}
	}
	if len(names) == 0 {
		return out, nil
	}
	items, err := records[SecurityGroup](r, groups)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		found := false
		for _, g := range items {
			if g.data.VpcId == vpc && g.data.GroupName == name {
				out = append(out, GroupIdentifier{GroupId: g.id, GroupName: name})
				found = true
				break
			}
		}
		if !found {
			return nil, groups.notFound(name)
		}
	}
	return out, nil
}

func primaryPrivateIP(address string, addresses []PrivateIpAddressSpecification) string {
	for _, spec := range addresses {
		if val(spec.Primary) {
			return spec.PrivateIpAddress
		}
	}
	return address
}

func reserveIP(r request, sub *Subnet, requested string, extra []NetworkInterfacePrivateIpAddress) (string, error) {
	network, err := netip.ParsePrefix(sub.CidrBlock)
	if err != nil {
		return "", err
	}
	used := map[string]bool{}
	nics, err := records[NetworkInterface](r, interfaces)
	if err != nil {
		return "", err
	}
	for _, nic := range nics {
		if nic.data.SubnetId != sub.SubnetId {
			continue
		}
		for _, a := range nic.data.PrivateIpAddresses {
			used[a.PrivateIpAddress] = true
		}
	}
	for _, a := range extra {
		used[a.PrivateIpAddress] = true
	}
	first := network.Addr()
	for range 4 {
		first = first.Next()
	}
	valid := func(ip netip.Addr) bool { return ip.Is4() && ip.Compare(first) >= 0 && network.Contains(ip.Next()) }
	if requested != "" {
		ip, err := netip.ParseAddr(requested)
		if err != nil || !valid(ip) {
			return "", invalid("Address %s is not valid for subnet %s.", requested, sub.SubnetId)
		}
		if used[ip.String()] {
			return "", fault("InvalidIPAddress.InUse", "Address %s is already in use.", requested)
		}
		sub.AvailableIpAddressCount = ptr(val(sub.AvailableIpAddressCount) - 1)
		return ip.String(), nil
	}
	for ip := first; valid(ip); ip = ip.Next() {
		if !used[ip.String()] {
			sub.AvailableIpAddressCount = ptr(val(sub.AvailableIpAddressCount) - 1)
			return ip.String(), nil
		}
	}
	return "", fault("InsufficientFreeAddressesInSubnet", "The subnet '%s' does not have enough free addresses.", sub.SubnetId)
}

func newNIC(r request, sub Subnet, requested, description string, groupIds []string, tags []Tag) (NetworkInterface, error) {
	gs, err := groupIdentifiers(r, sub.VpcId, groupIds, nil)
	if err != nil {
		return NetworkInterface{}, err
	}
	ip, err := reserveIP(r, &sub, requested, nil)
	if err != nil {
		return NetworkInterface{}, err
	}
	n := NetworkInterface{NetworkInterfaceId: id("eni"), SubnetId: sub.SubnetId, VpcId: sub.VpcId, AvailabilityZone: sub.AvailabilityZone,
		AvailabilityZoneId: sub.AvailabilityZoneId, OwnerId: r.account, Description: description, Groups: gs, Status: "available",
		PrivateIpAddress: ip, PrivateDnsName: privateDNS(ip, r.region), SourceDestCheck: ptr(true), RequesterManaged: ptr(false), InterfaceType: "interface", TagSet: tags}
	n.MacAddress = "02:" + strings.Join([]string{n.NetworkInterfaceId[4:6], n.NetworkInterfaceId[6:8], n.NetworkInterfaceId[8:10], n.NetworkInterfaceId[10:12], n.NetworkInterfaceId[12:14]}, ":")
	n.PrivateIpAddresses = []NetworkInterfacePrivateIpAddress{{Primary: ptr(true), PrivateIpAddress: ip, PrivateDnsName: n.PrivateDnsName}}
	return n, put(r, subnets, sub.SubnetId, sub)
}

func privateDNS(ip, region string) string {
	suffix := "." + region + ".compute.internal"
	if region == "us-east-1" {
		suffix = ".ec2.internal"
	}
	return "ip-" + strings.ReplaceAll(ip, ".", "-") + suffix
}

func removeNIC(r request, id string) error {
	n, err := get[NetworkInterface](r, interfaces, id)
	if err != nil {
		return err
	}
	sub, err := get[Subnet](r, subnets, n.SubnetId)
	if err != nil {
		return err
	}
	sub.AvailableIpAddressCount = ptr(val(sub.AvailableIpAddressCount) + len(n.PrivateIpAddresses))
	if err := put(r, subnets, sub.SubnetId, sub); err != nil {
		return err
	}
	as, err := records[Address](r, addresses)
	if err != nil {
		return err
	}
	for _, a := range as {
		if a.data.NetworkInterfaceId == id {
			if err := clearAddress(r, a.id); err != nil {
				return err
			}
		}
	}
	return erase(r, interfaces, id)
}

func (s *Service) registerInterfaces() {
	register(s, "CreateNetworkInterface", func(r request, in *CreateNetworkInterfaceRequest) (*CreateNetworkInterfaceResult, error) {
		sub, err := get[Subnet](r, subnets, in.SubnetId)
		if err != nil {
			return nil, err
		}
		n, err := newNIC(r, sub, primaryPrivateIP(in.PrivateIpAddress, in.PrivateIpAddresses), in.Description, in.Groups, tagged(in.TagSpecifications, "network-interface"))
		if err != nil {
			return nil, err
		}
		n.InterfaceType = fallback(in.InterfaceType, n.InterfaceType)
		if err := put(r, interfaces, n.NetworkInterfaceId, n); err != nil {
			return nil, err
		}
		var ips []string
		for _, ip := range in.PrivateIpAddresses {
			if !val(ip.Primary) {
				ips = append(ips, ip.PrivateIpAddress)
			}
		}
		if len(ips) > 0 || val(in.SecondaryPrivateIpAddressCount) > 0 {
			_, err := assignIPs(r, n.NetworkInterfaceId, ips, val(in.SecondaryPrivateIpAddressCount))
			if err != nil {
				return nil, err
			}
			n, err = get[NetworkInterface](r, interfaces, n.NetworkInterfaceId)
			if err != nil {
				return nil, err
			}
		}
		return &CreateNetworkInterfaceResult{NetworkInterface: &n}, nil
	})
	register(s, "DescribeNetworkInterfaces", func(r request, in *DescribeNetworkInterfacesRequest) (*DescribeNetworkInterfacesResult, error) {
		items, err := selectRecords(r, interfaces, in.NetworkInterfaceIds, func(n NetworkInterface) bool {
			f := fields{"network-interface-id": {n.NetworkInterfaceId}, "subnet-id": {n.SubnetId}, "vpc-id": {n.VpcId}, "status": {n.Status}, "description": {n.Description}, "availability-zone": {n.AvailabilityZone}, "source-dest-check": {fmt.Sprint(val(n.SourceDestCheck))}, "interface-type": {n.InterfaceType}}
			if n.Attachment != nil {
				f["attachment.instance-id"] = []string{n.Attachment.InstanceId}
				f["attachment.attachment-id"] = []string{n.Attachment.AttachmentId}
			}
			for _, g := range n.Groups {
				f["group-id"] = append(f["group-id"], g.GroupId)
			}
			for _, ip := range n.PrivateIpAddresses {
				f["addresses.private-ip-address"] = append(f["addresses.private-ip-address"], ip.PrivateIpAddress)
			}
			return matches(in.Filters, n.TagSet, f)
		})
		return &DescribeNetworkInterfacesResult{NetworkInterfaces: items}, err
	})
	register(s, "DeleteNetworkInterface", func(r request, in *DeleteNetworkInterfaceRequest) (*success, error) {
		n, err := get[NetworkInterface](r, interfaces, in.NetworkInterfaceId)
		if err != nil {
			return nil, err
		}
		if n.Status == "in-use" {
			return nil, fault("InvalidParameterValue", "Network interface '%s' is currently in use.", n.NetworkInterfaceId)
		}
		return done(removeNIC(r, n.NetworkInterfaceId))
	})
	register(s, "AttachNetworkInterface", func(r request, in *AttachNetworkInterfaceRequest) (*AttachNetworkInterfaceResult, error) {
		n, err := get[NetworkInterface](r, interfaces, in.NetworkInterfaceId)
		if err != nil {
			return nil, err
		}
		i, err := get[instanceRecord](r, instances, in.InstanceId)
		if err != nil {
			return nil, err
		}
		if n.AvailabilityZone != i.Placement.AvailabilityZone || n.Status != "available" || val(in.DeviceIndex) < 1 {
			return nil, invalid("The network interface cannot be attached to the requested device.")
		}
		n = attachNIC(r, n, i.InstanceId, val(in.DeviceIndex), false)
		return &AttachNetworkInterfaceResult{AttachmentId: n.Attachment.AttachmentId}, put(r, interfaces, n.NetworkInterfaceId, n)
	})
	register(s, "DetachNetworkInterface", func(r request, in *DetachNetworkInterfaceRequest) (*success, error) {
		items, err := records[NetworkInterface](r, interfaces)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			n := item.data
			if n.Attachment == nil || n.Attachment.AttachmentId != in.AttachmentId {
				continue
			}
			if val(n.Attachment.DeviceIndex) == 0 {
				return nil, invalid("The primary network interface cannot be detached.")
			}
			n.Attachment = nil
			n.Status = "available"
			return done(put(r, interfaces, item.id, n))
		}
		return nil, fault("InvalidAttachmentID.NotFound", "The attachment '%s' does not exist.", in.AttachmentId)
	})
	register(s, "ModifyNetworkInterfaceAttribute", func(r request, in *ModifyNetworkInterfaceAttributeRequest) (*success, error) {
		n, err := get[NetworkInterface](r, interfaces, in.NetworkInterfaceId)
		if err != nil {
			return nil, err
		}
		if in.Description != nil {
			n.Description = in.Description.Value
		}
		if in.SourceDestCheck != nil {
			n.SourceDestCheck = in.SourceDestCheck.Value
		}
		if in.Groups != nil {
			n.Groups, err = groupIdentifiers(r, n.VpcId, in.Groups, nil)
			if err != nil {
				return nil, err
			}
		}
		if in.Attachment != nil && n.Attachment != nil {
			n.Attachment.DeleteOnTermination = in.Attachment.DeleteOnTermination
		}
		return done(put(r, interfaces, n.NetworkInterfaceId, n))
	})
	register(s, "DescribeNetworkInterfaceAttribute", func(r request, in *DescribeNetworkInterfaceAttributeRequest) (*DescribeNetworkInterfaceAttributeResult, error) {
		n, err := get[NetworkInterface](r, interfaces, in.NetworkInterfaceId)
		if err != nil {
			return nil, err
		}
		return &DescribeNetworkInterfaceAttributeResult{NetworkInterfaceId: n.NetworkInterfaceId, Description: &AttributeValue{Value: n.Description}, Groups: n.Groups, SourceDestCheck: &AttributeBooleanValue{Value: n.SourceDestCheck}, Attachment: n.Attachment}, nil
	})
	register(s, "AssignPrivateIpAddresses", func(r request, in *AssignPrivateIpAddressesRequest) (*AssignPrivateIpAddressesResult, error) {
		return assignIPs(r, in.NetworkInterfaceId, in.PrivateIpAddresses, val(in.SecondaryPrivateIpAddressCount))
	})
	register(s, "UnassignPrivateIpAddresses", func(r request, in *UnassignPrivateIpAddressesRequest) (*success, error) {
		n, err := get[NetworkInterface](r, interfaces, in.NetworkInterfaceId)
		if err != nil {
			return nil, err
		}
		sub, err := get[Subnet](r, subnets, n.SubnetId)
		if err != nil {
			return nil, err
		}
		old := len(n.PrivateIpAddresses)
		n.PrivateIpAddresses = slices.DeleteFunc(n.PrivateIpAddresses, func(a NetworkInterfacePrivateIpAddress) bool {
			return !val(a.Primary) && slices.Contains(in.PrivateIpAddresses, a.PrivateIpAddress)
		})
		sub.AvailableIpAddressCount = ptr(val(sub.AvailableIpAddressCount) + old - len(n.PrivateIpAddresses))
		if err := put(r, subnets, sub.SubnetId, sub); err != nil {
			return nil, err
		}
		return done(put(r, interfaces, n.NetworkInterfaceId, n))
	})
}

func attachNIC(r request, n NetworkInterface, instance string, index int, deleteOnTermination bool) NetworkInterface {
	n.Attachment = &NetworkInterfaceAttachment{AttachmentId: id("eni-attach"), InstanceId: instance, InstanceOwnerId: r.account, DeviceIndex: ptr(index), NetworkCardIndex: ptr(0), DeleteOnTermination: ptr(deleteOnTermination), AttachTime: stamp(r.s.now()), Status: "attached"}
	n.Status = "in-use"
	return n
}

func assignIPs(r request, id string, ips []string, count int) (*AssignPrivateIpAddressesResult, error) {
	n, err := get[NetworkInterface](r, interfaces, id)
	if err != nil {
		return nil, err
	}
	sub, err := get[Subnet](r, subnets, n.SubnetId)
	if err != nil {
		return nil, err
	}
	if count < 0 || count+len(ips) > val(sub.AvailableIpAddressCount) {
		return nil, invalid("Invalid secondary address count.")
	}
	out := &AssignPrivateIpAddressesResult{NetworkInterfaceId: id}
	for i := range len(ips) + count {
		var ip string
		if i < len(ips) {
			ip = ips[i]
		}
		allocated, err := reserveIP(r, &sub, ip, n.PrivateIpAddresses)
		if err != nil {
			return nil, err
		}
		n.PrivateIpAddresses = append(n.PrivateIpAddresses, NetworkInterfacePrivateIpAddress{Primary: ptr(false), PrivateIpAddress: allocated})
		out.AssignedPrivateIpAddresses = append(out.AssignedPrivateIpAddresses, AssignedPrivateIpAddress{PrivateIpAddress: allocated})
	}
	if err := put(r, subnets, sub.SubnetId, sub); err != nil {
		return nil, err
	}
	return out, put(r, interfaces, id, n)
}
