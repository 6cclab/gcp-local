package ec2

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type instanceRecord struct {
	RequestFingerprint  [32]byte
	AutoScalingTemplate *LaunchTemplateSpecification
	CpuCredits          string
	ProfileAssociation  *IamInstanceProfileAssociation
	Instance
	Reservation, NIC, Distribution, BootVolume, ProfileName, PublicKey, ShutdownBehavior string
	UserScript                                                                           []byte
	Since                                                                                time.Time
	DisableTermination, DisableStop                                                      bool
	Booted                                                                               bool
}

var states = map[string]int{"pending": 0, "running": 16, "shutting-down": 32, "terminated": 48, "stopping": 64, "stopped": 80}

const transitionDelay = time.Second
const terminatedRetention = time.Hour

func state(name string) *InstanceState { return &InstanceState{Name: name, Code: ptr(states[name])} }

func metadataOptions(input any) (*InstanceMetadataOptionsResponse, error) {
	m, err := project[InstanceMetadataOptionsResponse](input)
	if err != nil {
		return nil, err
	}
	m.State = "applied"
	m.HttpTokens = fallback(m.HttpTokens, "optional")
	m.HttpEndpoint = fallback(m.HttpEndpoint, "enabled")
	m.HttpProtocolIpv6 = fallback(m.HttpProtocolIpv6, "disabled")
	m.InstanceMetadataTags = fallback(m.InstanceMetadataTags, "disabled")
	if m.HttpPutResponseHopLimit == nil {
		m.HttpPutResponseHopLimit = ptr(1)
	}
	return &m, nil
}

func (s *Service) registerInstances() {
	s.registerInstanceOptions()
	register(s, "RunInstances", runInstances)
	register(s, "DescribeInstances", describeInstances)
	register(s, "DescribeInstanceStatus", describeInstanceStatus)
	register(s, "StartInstances", func(r request, in *StartInstancesRequest) (*StartInstancesResult, error) {
		changes, err := changeInstances(r, in.InstanceIds, "start")
		return &StartInstancesResult{StartingInstances: changes}, err
	})
	register(s, "StopInstances", func(r request, in *StopInstancesRequest) (*StopInstancesResult, error) {
		changes, err := changeInstances(r, in.InstanceIds, "stop")
		return &StopInstancesResult{StoppingInstances: changes}, err
	})
	register(s, "TerminateInstances", func(r request, in *TerminateInstancesRequest) (*TerminateInstancesResult, error) {
		changes, err := changeInstances(r, in.InstanceIds, "terminate")
		return &TerminateInstancesResult{TerminatingInstances: changes}, err
	})
	register(s, "RebootInstances", func(r request, in *RebootInstancesRequest) (*success, error) {
		_, err := changeInstances(r, in.InstanceIds, "reboot")
		return done(err)
	})
	register(s, "ModifyInstanceAttribute", modifyInstance)
	register(s, "DescribeInstanceAttribute", describeInstanceAttribute)
	register(s, "ModifyInstanceMetadataOptions", func(r request, in *ModifyInstanceMetadataOptionsRequest) (*ModifyInstanceMetadataOptionsResult, error) {
		v, err := get[instanceRecord](r, instances, in.InstanceId)
		if err != nil {
			return nil, err
		}
		m := v.MetadataOptions
		if in.HttpEndpoint != "" {
			m.HttpEndpoint = in.HttpEndpoint
		}
		if in.HttpTokens != "" {
			m.HttpTokens = in.HttpTokens
		}
		if in.HttpProtocolIpv6 != "" {
			m.HttpProtocolIpv6 = in.HttpProtocolIpv6
		}
		if in.HttpPutResponseHopLimit != nil {
			m.HttpPutResponseHopLimit = in.HttpPutResponseHopLimit
		}
		if in.InstanceMetadataTags != "" {
			m.InstanceMetadataTags = in.InstanceMetadataTags
		}
		if g := r.s.guests[v.InstanceId]; g != nil {
			g.metadataEnabled.Store(m.HttpEndpoint != "disabled")
		}
		return &ModifyInstanceMetadataOptionsResult{InstanceId: v.InstanceId, InstanceMetadataOptions: m}, put(r, instances, v.InstanceId, v)
	})
	register(s, "GetConsoleOutput", func(r request, in *GetConsoleOutputRequest) (*GetConsoleOutputResult, error) {
		if _, err := get[instanceRecord](r, instances, in.InstanceId); err != nil {
			return nil, err
		}
		out := &GetConsoleOutputResult{InstanceId: in.InstanceId, Timestamp: stamp(r.s.now())}
		if c := s.consoles[in.InstanceId]; c != nil {
			data, _, _ := c.Read(0)
			out.Output = base64.StdEncoding.EncodeToString([]byte(data))
		}
		return out, nil
	})
}

func runInstances(r request, in *RunInstancesRequest) (*Reservation, error) {
	var fingerprint [32]byte
	if in.ClientToken != "" {
		body, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		fingerprint = sha256.Sum256(body)
	}

	launch, managed := r.ctx.Value(scalingLaunchKey{}).(scalingLaunch)
	if in.ClientToken != "" {
		items, err := records[instanceRecord](r, instances)
		if err != nil {
			return nil, err
		}
		out := Reservation{OwnerId: r.account}
		for _, item := range items {
			if item.data.ClientToken == in.ClientToken {
				if item.data.RequestFingerprint != fingerprint {
					return nil, fault("IdempotentParameterMismatch", "The request uses the same client token as a previous request but the parameters differ.")
				}
				if managed {
					in.LaunchTemplate = item.data.AutoScalingTemplate
				}
				out.ReservationId = item.data.Reservation
				out.Instances = append(out.Instances, item.data.Instance)
			}
		}
		if out.ReservationId != "" {
			return &out, nil
		}
	}
	if in.LaunchTemplate != nil {
		if err := applyLaunchTemplate(r, in); err != nil {
			return nil, err
		}
	}
	if managed {
		applyScalingLaunch(in, launch)
	}
	minimum, maximum := val(in.MinCount), val(in.MaxCount)
	if minimum < 1 || maximum < minimum || maximum > 1000 {
		return nil, invalid("MinCount and MaxCount must be positive, and MaxCount must be greater than or equal to MinCount.")
	}
	if in.InstanceMarketOptions != nil {
		return nil, invalid("InstanceMarketOptions is not supported.")
	}
	userData, err := base64.StdEncoding.DecodeString(in.UserData)
	if err != nil || len(userData) > 16*1024 {
		return nil, invalid("User data must be base64 encoded and at most 16 KB.")
	}
	im, err := lookupImage(r, in.ImageId)
	if err != nil {
		return nil, err
	}
	var key keyRecord
	if in.KeyName != "" {
		key, err = lookupKey(r, in.KeyName)
		if err != nil {
			return nil, err
		}
	}
	var profile Profile
	profileName := ""
	if p := in.IamInstanceProfile; p != nil {
		profileName = fallback(p.Arn, p.Name)
		profile, err = resolveProfile(r.s, r.account, profileName)
		if err != nil {
			return nil, invalid("Value (%s) for parameter iamInstanceProfile is invalid. %v", profileName, err)
		}
		if !managed {
			if err := checkProfileRole(r, profile); err != nil {
				return nil, err
			}
		}
	}
	sub, primary, err := instanceSubnet(r, in)
	if err != nil {
		return nil, err
	}
	count := maximum
	if primary == nil || primary.NetworkInterfaceId == "" {
		count = min(count, val(sub.AvailableIpAddressCount))
		if count < minimum {
			return nil, fault("InsufficientFreeAddressesInSubnet", "The subnet '%s' does not have enough free addresses.", sub.SubnetId)
		}
	} else if count != 1 {
		return nil, invalid("An existing network interface can only be attached to one instance.")
	}
	out := &Reservation{ReservationId: id("r"), OwnerId: r.account}
	for launchIndex := range count {
		v, err := launchInstance(r, in, sub, primary, im, key, profile, profileName, userData, out.ReservationId, launchIndex, fingerprint)
		if err != nil {
			return nil, err
		}
		out.Instances = append(out.Instances, v)
		sub, err = get[Subnet](r, subnets, sub.SubnetId)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func instanceSubnet(r request, in *RunInstancesRequest) (Subnet, *InstanceNetworkInterfaceSpecification, error) {
	var primary *InstanceNetworkInterfaceSpecification
	subID := in.SubnetId
	for i := range in.NetworkInterfaces {
		n := &in.NetworkInterfaces[i]
		if val(n.DeviceIndex) == 0 {
			primary = n
			subID = fallback(n.SubnetId, subID)
			if n.NetworkInterfaceId != "" {
				nic, err := get[NetworkInterface](r, interfaces, n.NetworkInterfaceId)
				if err != nil {
					return Subnet{}, nil, err
				}
				subID = nic.SubnetId
			}
			break
		}
	}
	if subID != "" {
		sub, err := get[Subnet](r, subnets, subID)
		return sub, primary, err
	}
	v, err := findDefaultVPC(r)
	if err != nil {
		return Subnet{}, nil, err
	}
	zone := ""
	if in.Placement != nil {
		zone = in.Placement.AvailabilityZone
	}
	items, err := records[Subnet](r, subnets)
	if err != nil {
		return Subnet{}, nil, err
	}
	for _, z := range zones(r.region) {
		if zone != "" && z != zone {
			continue
		}
		for _, x := range items {
			if x.data.VpcId == v.VpcId && x.data.AvailabilityZone == z && val(x.data.DefaultForAz) {
				return x.data, primary, nil
			}
		}
	}
	return Subnet{}, nil, fault("InvalidSubnetID.NotFound", "No default subnet is available.")
}

func launchInstance(r request, in *RunInstancesRequest, sub Subnet, primary *InstanceNetworkInterfaceSpecification, im imageRecord, key keyRecord, profile Profile, profileName string, script []byte, reservation string, index int, fingerprint [32]byte) (Instance, error) {
	var n NetworkInterface
	var err error
	groups := in.SecurityGroupIds
	privateIP := in.PrivateIpAddress
	public := val(sub.MapPublicIpOnLaunch)
	deleteOnTermination := true
	if primary != nil {
		groups = fallbackSlice(primary.Groups, groups)
		privateIP = primaryPrivateIP(fallback(primary.PrivateIpAddress, privateIP), primary.PrivateIpAddresses)
		if primary.AssociatePublicIpAddress != nil {
			public = val(primary.AssociatePublicIpAddress)
		}
		if primary.DeleteOnTermination != nil {
			deleteOnTermination = val(primary.DeleteOnTermination)
		}
		if primary.NetworkInterfaceId != "" {
			n, err = get[NetworkInterface](r, interfaces, primary.NetworkInterfaceId)
			if err != nil {
				return Instance{}, err
			}
			if n.Status != "available" {
				return Instance{}, invalid("The network interface is already attached.")
			}
			deleteOnTermination = val(primary.DeleteOnTermination)
			public = false
		}
	}
	if in.Placement != nil && in.Placement.AvailabilityZone != "" && in.Placement.AvailabilityZone != sub.AvailabilityZone {
		return Instance{}, invalid("The subnet is not in the requested availability zone.")
	}
	if n.NetworkInterfaceId == "" {
		if len(in.SecurityGroups) > 0 {
			gs, err := groupIdentifiers(r, sub.VpcId, groups, in.SecurityGroups)
			if err != nil {
				return Instance{}, err
			}
			groups = nil
			for _, g := range gs {
				groups = append(groups, g.GroupId)
			}
		}
		n, err = newNIC(r, sub, privateIP, "", groups, tagged(in.TagSpecifications, "network-interface"))
		if err != nil {
			return Instance{}, err
		}
	}
	now := r.s.now()
	m, err := metadataOptions(in.MetadataOptions)
	if err != nil {
		return Instance{}, err
	}
	v := instanceRecord{RequestFingerprint: fingerprint, Reservation: reservation, NIC: n.NetworkInterfaceId, Distribution: im.Distribution, ProfileName: profileName, PublicKey: key.PublicKey, UserScript: script, Since: now,
		DisableTermination: val(in.DisableApiTermination), DisableStop: val(in.DisableApiStop), ShutdownBehavior: fallback(in.InstanceInitiatedShutdownBehavior, "stop"),
		Instance: Instance{InstanceId: id("i"), ImageId: im.ImageId, State: state("pending"), InstanceType: fallback(in.InstanceType, "t3.micro"),
			Architecture: im.Architecture, VirtualizationType: "hvm", Hypervisor: "xen", RootDeviceType: "ebs", RootDeviceName: fallback(im.RootDeviceName, "/dev/xvda"), AmiLaunchIndex: ptr(index),
			LaunchTime: stamp(now), ClientToken: in.ClientToken, VpcId: sub.VpcId, SubnetId: sub.SubnetId, PrivateIpAddress: n.PrivateIpAddress, PrivateDnsName: n.PrivateDnsName,
			Placement: &Placement{AvailabilityZone: sub.AvailabilityZone, AvailabilityZoneId: sub.AvailabilityZoneId, Tenancy: "default"}, SecurityGroups: n.Groups, SourceDestCheck: ptr(true),
			EbsOptimized: ptr(val(in.EbsOptimized)), EnaSupport: ptr(true), Monitoring: &Monitoring{State: "disabled"}, MetadataOptions: m,
			KeyName: in.KeyName, Tags: tagged(in.TagSpecifications, "instance"), PlatformDetails: "Linux/UNIX", UsageOperation: "RunInstances"}}
	if _, managed := r.ctx.Value(scalingLaunchKey{}).(scalingLaunch); managed {
		v.AutoScalingTemplate = in.LaunchTemplate
	}
	v.PrivateDnsNameOptions = &PrivateDnsNameOptionsResponse{HostnameType: "ip-name", EnableResourceNameDnsARecord: ptr(false), EnableResourceNameDnsAAAARecord: ptr(false)}
	if in.PrivateDnsNameOptions != nil {
		dns, err := project[PrivateDnsNameOptionsResponse](in.PrivateDnsNameOptions)
		if err != nil {
			return Instance{}, err
		}
		v.PrivateDnsNameOptions = &dns
	}
	if in.Placement != nil {
		v.Placement.Tenancy = fallback(in.Placement.Tenancy, "default")
		v.Placement.GroupName = in.Placement.GroupName
	}
	if in.Monitoring != nil && val(in.Monitoring.Enabled) {
		v.Monitoring.State = "enabled"
	}
	v.CpuCredits = monitorDefault(v.InstanceType)
	if in.CreditSpecification != nil {
		v.CpuCredits = fallback(in.CreditSpecification.CpuCredits, v.CpuCredits)
	}
	if profile.Arn != "" {
		v.IamInstanceProfile = &IamInstanceProfile{Arn: profile.Arn, Id: profile.ID}
		v.ProfileAssociation = newProfileAssociation(r, v)
	}
	if public {
		v.PublicIpAddress, err = publicIP(r)
		if err != nil {
			return Instance{}, err
		}
		v.PublicDnsName = "ec2-" + strings.ReplaceAll(v.PublicIpAddress, ".", "-") + "." + r.region + ".compute.amazonaws.com"
		n.Association = &NetworkInterfaceAssociation{PublicIp: v.PublicIpAddress, PublicDnsName: v.PublicDnsName, IpOwnerId: "amazon"}
	}
	n = attachNIC(r, n, v.InstanceId, 0, deleteOnTermination)
	if err := put(r, interfaces, n.NetworkInterfaceId, n); err != nil {
		return Instance{}, err
	}
	if primary != nil {
		var secondary []string
		for _, ip := range primary.PrivateIpAddresses {
			if !val(ip.Primary) {
				secondary = append(secondary, ip.PrivateIpAddress)
			}
		}
		if len(secondary) > 0 || val(primary.SecondaryPrivateIpAddressCount) > 0 {
			if _, err := assignIPs(r, n.NetworkInterfaceId, secondary, val(primary.SecondaryPrivateIpAddressCount)); err != nil {
				return Instance{}, err
			}
		}
	}
	for _, spec := range in.NetworkInterfaces {
		if val(spec.DeviceIndex) == 0 {
			continue
		}
		if err := addInstanceNIC(r, v, spec); err != nil {
			return Instance{}, err
		}
	}
	if err := instanceVolumes(r, &v, im, in.BlockDeviceMappings, tagged(in.TagSpecifications, "volume")); err != nil {
		return Instance{}, err
	}
	if err := populateNICs(r, &v); err != nil {
		return Instance{}, err
	}
	return v.Instance, put(r, instances, v.InstanceId, v)
}

func addInstanceNIC(r request, v instanceRecord, spec InstanceNetworkInterfaceSpecification) error {
	var n NetworkInterface
	var err error
	index := val(spec.DeviceIndex)
	if index < 1 {
		return invalid("Invalid device index: %d", index)
	}
	items, err := records[NetworkInterface](r, interfaces)
	if err != nil {
		return err
	}
	for _, item := range items {
		if a := item.data.Attachment; a != nil && a.InstanceId == v.InstanceId && val(a.DeviceIndex) == index {
			return invalid("Device index %d is already in use.", index)
		}
	}
	if spec.NetworkInterfaceId != "" {
		n, err = get[NetworkInterface](r, interfaces, spec.NetworkInterfaceId)
		if err != nil {
			return err
		}
		if n.Status != "available" {
			return invalid("The network interface is already attached.")
		}
	} else {
		sub, err := get[Subnet](r, subnets, fallback(spec.SubnetId, v.SubnetId))
		if err != nil {
			return err
		}
		n, err = newNIC(r, sub, primaryPrivateIP(spec.PrivateIpAddress, spec.PrivateIpAddresses), spec.Description, spec.Groups, nil)
		if err != nil {
			return err
		}
	}
	if n.AvailabilityZone != v.Placement.AvailabilityZone || n.VpcId != v.VpcId {
		return invalid("The network interface must be in the instance's VPC and availability zone.")
	}
	n = attachNIC(r, n, v.InstanceId, index, val(spec.DeleteOnTermination))
	if err := put(r, interfaces, n.NetworkInterfaceId, n); err != nil {
		return err
	}
	var secondary []string
	for _, ip := range spec.PrivateIpAddresses {
		if !val(ip.Primary) {
			secondary = append(secondary, ip.PrivateIpAddress)
		}
	}
	if len(secondary) > 0 || val(spec.SecondaryPrivateIpAddressCount) > 0 {
		_, err = assignIPs(r, n.NetworkInterfaceId, secondary, val(spec.SecondaryPrivateIpAddressCount))
	}
	return err
}

func fallbackSlice[T any](v, def []T) []T {
	if len(v) == 0 {
		return def
	}
	return v
}

func populateNICs(r request, v *instanceRecord) error {
	all, err := records[NetworkInterface](r, interfaces)
	if err != nil {
		return err
	}
	as, err := records[Address](r, addresses)
	if err != nil {
		return err
	}
	v.NetworkInterfaces = nil
	for _, item := range all {
		n := item.data
		if n.Attachment == nil || n.Attachment.InstanceId != v.InstanceId {
			continue
		}
		for _, a := range as {
			if a.data.NetworkInterfaceId == item.id {
				n.Association = &NetworkInterfaceAssociation{PublicIp: a.data.PublicIp, IpOwnerId: r.account, AllocationId: a.data.AllocationId, AssociationId: a.data.AssociationId}
			}
		}
		if val(n.Attachment.DeviceIndex) == 0 {
			v.SecurityGroups = n.Groups
			v.SourceDestCheck = n.SourceDestCheck
			if n.Association != nil {
				v.PublicIpAddress = n.Association.PublicIp
			}
		}
		nic, err := project[InstanceNetworkInterface](n)
		if err != nil {
			return err
		}
		v.NetworkInterfaces = append(v.NetworkInterfaces, nic)
	}
	return nil
}

type describeInstancesOutput struct {
	DescribeInstancesResult
	// Instances is the flat inventory used by the console.
	Instances []Instance `json:"Instances"`
}

func describeInstances(r request, in *DescribeInstancesRequest) (*describeInstancesOutput, error) {
	items, err := selectRecords(r, instances, in.InstanceIds, func(v instanceRecord) bool {
		f := fields{"instance-id": {v.InstanceId}, "image-id": {v.ImageId}, "instance-type": {v.InstanceType}, "instance-state-name": {v.State.Name},
			"instance-state-code": {fmt.Sprint(val(v.State.Code))}, "vpc-id": {v.VpcId}, "subnet-id": {v.SubnetId}, "availability-zone": {v.Placement.AvailabilityZone},
			"private-ip-address": {v.PrivateIpAddress}, "ip-address": {v.PublicIpAddress}, "key-name": {v.KeyName}, "architecture": {v.Architecture}, "reservation-id": {v.Reservation},
			"root-device-type": {v.RootDeviceType}, "client-token": {v.ClientToken}, "private-dns-name": {v.PrivateDnsName}, "dns-name": {v.PublicDnsName}, "network-interface.network-interface-id": {v.NIC}}
		for _, g := range v.SecurityGroups {
			f["instance.group-id"] = append(f["instance.group-id"], g.GroupId)
			f["instance.group-name"] = append(f["instance.group-name"], g.GroupName)
		}
		if v.IamInstanceProfile != nil {
			f["iam-instance-profile.arn"] = []string{v.IamInstanceProfile.Arn}
		}
		return matches(in.Filters, v.Tags, f)
	})
	if err != nil {
		return nil, err
	}
	out := &describeInstancesOutput{DescribeInstancesResult: DescribeInstancesResult{Reservations: []Reservation{}}, Instances: []Instance{}}
	index := map[string]int{}
	for _, v := range items {
		if err := populateNICs(r, &v); err != nil {
			return nil, err
		}
		i, ok := index[v.Reservation]
		if !ok {
			i = len(out.Reservations)
			index[v.Reservation] = i
			out.Reservations = append(out.Reservations, Reservation{ReservationId: v.Reservation, OwnerId: r.account})
		}
		out.Reservations[i].Instances = append(out.Reservations[i].Instances, v.Instance)
		out.Instances = append(out.Instances, v.Instance)
	}
	return out, nil
}

func describeInstanceStatus(r request, in *DescribeInstanceStatusRequest) (*DescribeInstanceStatusResult, error) {
	items, err := selectRecords(r, instances, in.InstanceIds, func(v instanceRecord) bool {
		return (val(in.IncludeAllInstances) || v.State.Name == "running") && matches(in.Filters, v.Tags, fields{"instance-state-name": {v.State.Name}, "instance-id": {v.InstanceId}, "availability-zone": {v.Placement.AvailabilityZone}})
	})
	if err != nil {
		return nil, err
	}
	out := &DescribeInstanceStatusResult{InstanceStatuses: []InstanceStatus{}}
	for _, v := range items {
		status := "not-applicable"
		if v.State.Name == "running" {
			status = "ok"
			healthy, err := r.s.runtimeHealthy(r.ctx, v.InstanceId)
			if err != nil {
				return nil, err
			}
			if !healthy {
				status = "impaired"
			}
		}
		out.InstanceStatuses = append(out.InstanceStatuses, InstanceStatus{InstanceId: v.InstanceId, InstanceState: v.State, AvailabilityZone: v.Placement.AvailabilityZone, AvailabilityZoneId: v.Placement.AvailabilityZoneId,
			InstanceStatus: &InstanceStatusSummary{Status: status}, SystemStatus: &InstanceStatusSummary{Status: status}})
	}
	return out, nil
}

func changeInstances(r request, ids []string, action string) ([]InstanceStateChange, error) {
	if len(ids) == 0 {
		return nil, invalid("At least one instance ID is required.")
	}
	var out []InstanceStateChange
	managed, _ := r.ctx.Value(scalingChangeKey{}).(bool)
	now := r.s.now()
	for _, id := range ids {
		v, err := get[instanceRecord](r, instances, id)
		if err != nil {
			return nil, err
		}
		old := v.State
		next := old.Name
		allowed := true
		switch action {
		case "start":
			allowed = slices.Contains([]string{"stopped", "pending", "running"}, next)
			if next == "stopped" {
				next = "pending"
			}
		case "stop":
			if v.DisableStop && !managed {
				return nil, fault("OperationNotPermitted", "The instance '%s' may not be stopped. Modify its 'disableApiStop' instance attribute and try again.", id)
			}
			allowed = slices.Contains([]string{"running", "stopping", "stopped", "pending"}, next)
			if next == "running" || next == "pending" {
				next = "stopping"
			}
		case "terminate":
			if v.DisableTermination && !managed {
				return nil, fault("OperationNotPermitted", "The instance '%s' may not be terminated. Modify its 'disableApiTermination' instance attribute and try again.", id)
			}
			if next != "terminated" {
				next = "shutting-down"
			}
		case "reboot":
			allowed = next == "running"
			if allowed {
				if err := r.s.stopGuest(id); err != nil {
					return nil, err
				}
			}
		}
		if !allowed {
			return nil, fault("IncorrectInstanceState", "The instance '%s' is not in a state that allows %s.", id, action)
		}
		if next != old.Name {
			v.State = state(next)
			v.Since = now
			if err := put(r, instances, id, v); err != nil {
				return nil, err
			}
		}
		out = append(out, InstanceStateChange{InstanceId: id, PreviousState: old, CurrentState: v.State})
	}
	return out, nil
}

func (s *Service) restoreScopes() error {
	accounts, err := awslocal.ListAccounts(s.stateDir)
	if err != nil {
		return err
	}
	for _, account := range accounts {
		db, err := s.dbs.For(account)
		if err != nil {
			return err
		}
		rows, err := db.Query(`SELECT region FROM ec2_resources WHERE kind=?`, defaults.kind)
		if err != nil {
			return err
		}
		for rows.Next() {
			var region string
			if err := rows.Scan(&region); err != nil {
				rows.Close()
				return err
			}
			s.scopes[scope{account, region}] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}
	s.restored = true
	return nil
}

func (s *Service) Tick() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	if !s.restored {
		if err := s.restoreScopes(); err != nil {
			return err
		}
	}
	var errs []error
	for sc := range s.scopes {
		items, err := transact(s, sc, func(r request) (*[]entry[instanceRecord], error) {
			items, err := records[instanceRecord](r, instances)
			return &items, err
		})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		now := s.now()
		for _, item := range *items {
			_, err := transact(s, sc, func(r request) (*success, error) { return done(s.advance(r, item.data, now)) })
			if err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (s *Service) advance(r request, v instanceRecord, now time.Time) error {
	elapsed := now.Sub(v.Since)
	switch v.State.Name {
	case "terminated":
		if elapsed >= terminatedRetention {
			delete(s.consoles, v.InstanceId)
			return erase(r, instances, v.InstanceId)
		}
		return nil
	case "running":
		if s.guests[v.InstanceId] == nil {
			if err := s.startGuest(r.scope, v); err != nil {
				return err
			}
			if !v.Booted && s.guests[v.InstanceId] != nil {
				v.Booted = true
				return put(r, instances, v.InstanceId, v)
			}
		}
		return nil
	}
	if elapsed < transitionDelay {
		return nil
	}
	switch v.State.Name {
	case "pending":
		if err := s.startGuest(r.scope, v); err != nil {
			fmt.Fprintln(s.console(v.InstanceId), err)
			return err
		}
		v.Booted = s.guests[v.InstanceId] != nil
		v.State = state("running")
	case "stopping":
		if err := s.stopGuest(v.InstanceId); err != nil {
			return err
		}
		v.State = state("stopped")
	case "shutting-down":
		if err := s.stopGuest(v.InstanceId); err != nil {
			return err
		}
		nics, err := records[NetworkInterface](r, interfaces)
		if err != nil {
			return err
		}
		for _, n := range nics {
			if n.data.Attachment == nil || n.data.Attachment.InstanceId != v.InstanceId {
				continue
			}
			if val(n.data.Attachment.DeleteOnTermination) {
				if err := removeNIC(r, n.id); err != nil {
					return err
				}
			} else {
				n.data.Attachment = nil
				n.data.Status = "available"
				if err := put(r, interfaces, n.id, n.data); err != nil {
					return err
				}
			}
		}
		if err := releaseInstanceVolumes(r, v); err != nil {
			return err
		}
		v.State = state("terminated")
		v.NetworkInterfaces = nil
	default:
		return nil
	}
	v.Since = now
	return put(r, instances, v.InstanceId, v)
}

func resolveProfile(s *Service, account, name string) (Profile, error) {
	if name == "" || s.options.Profile == nil {
		return Profile{}, nil
	}
	return s.options.Profile(context.Background(), account, name)
}

func modifyInstance(r request, in *ModifyInstanceAttributeRequest) (*success, error) {
	v, err := get[instanceRecord](r, instances, in.InstanceId)
	if err != nil {
		return nil, err
	}
	if in.DisableApiTermination != nil {
		v.DisableTermination = val(in.DisableApiTermination.Value)
	}
	if in.DisableApiStop != nil {
		v.DisableStop = val(in.DisableApiStop.Value)
	}
	if in.InstanceType != nil {
		v.InstanceType = in.InstanceType.Value
	}
	if in.UserData != nil {
		v.UserScript = in.UserData.Value
		v.Booted = false
	}
	if in.EbsOptimized != nil {
		v.EbsOptimized = in.EbsOptimized.Value
	}
	if in.EnaSupport != nil {
		v.EnaSupport = in.EnaSupport.Value
	}
	if in.Kernel != nil {
		v.KernelId = in.Kernel.Value
	}
	if in.Ramdisk != nil {
		v.RamdiskId = in.Ramdisk.Value
	}
	if in.SriovNetSupport != nil {
		v.SriovNetSupport = in.SriovNetSupport.Value
	}
	if in.InstanceInitiatedShutdownBehavior != nil {
		v.ShutdownBehavior = in.InstanceInitiatedShutdownBehavior.Value
	}
	if len(in.BlockDeviceMappings) > 0 {
		for _, mapping := range in.BlockDeviceMappings {
			for i := range v.BlockDeviceMappings {
				if v.BlockDeviceMappings[i].DeviceName == mapping.DeviceName && mapping.Ebs != nil {
					v.BlockDeviceMappings[i].Ebs.DeleteOnTermination = mapping.Ebs.DeleteOnTermination
				}
			}
		}
	}
	if in.SourceDestCheck != nil || in.Groups != nil {
		n, err := get[NetworkInterface](r, interfaces, v.NIC)
		if err != nil {
			return nil, err
		}
		if in.SourceDestCheck != nil {
			n.SourceDestCheck = in.SourceDestCheck.Value
			v.SourceDestCheck = n.SourceDestCheck
		}
		if in.Groups != nil {
			n.Groups, err = groupIdentifiers(r, v.VpcId, in.Groups, nil)
			if err != nil {
				return nil, err
			}
			v.SecurityGroups = n.Groups
		}
		if err := put(r, interfaces, v.NIC, n); err != nil {
			return nil, err
		}
	}
	return done(put(r, instances, v.InstanceId, v))
}
func describeInstanceAttribute(r request, in *DescribeInstanceAttributeRequest) (*InstanceAttribute, error) {
	v, err := get[instanceRecord](r, instances, in.InstanceId)
	if err != nil {
		return nil, err
	}
	out := &InstanceAttribute{InstanceId: v.InstanceId}
	switch in.Attribute {
	case "disableApiTermination":
		out.DisableApiTermination = &AttributeBooleanValue{Value: ptr(v.DisableTermination)}
	case "disableApiStop":
		out.DisableApiStop = &AttributeBooleanValue{Value: ptr(v.DisableStop)}
	case "instanceInitiatedShutdownBehavior":
		out.InstanceInitiatedShutdownBehavior = &AttributeValue{Value: v.ShutdownBehavior}
	case "instanceType":
		out.InstanceType = &AttributeValue{Value: v.InstanceType}
	case "userData":
		out.UserData = &AttributeValue{Value: base64.StdEncoding.EncodeToString(v.UserScript)}
	case "sourceDestCheck":
		out.SourceDestCheck = &AttributeBooleanValue{Value: v.SourceDestCheck}
	case "groupSet":
		out.Groups = v.SecurityGroups
	case "blockDeviceMapping":
		out.BlockDeviceMappings = v.BlockDeviceMappings
	case "rootDeviceName":
		out.RootDeviceName = &AttributeValue{Value: v.RootDeviceName}
	case "ebsOptimized":
		out.EbsOptimized = &AttributeBooleanValue{Value: v.EbsOptimized}
	case "enaSupport":
		out.EnaSupport = &AttributeBooleanValue{Value: v.EnaSupport}
	case "kernel":
		out.KernelId = &AttributeValue{Value: v.KernelId}
	case "ramdisk":
		out.RamdiskId = &AttributeValue{Value: v.RamdiskId}
	case "sriovNetSupport":
		out.SriovNetSupport = &AttributeValue{Value: v.SriovNetSupport}
	case "productCodes":
		out.ProductCodes = v.ProductCodes
	case "enclaveOptions":
		out.EnclaveOptions = v.EnclaveOptions
	default:
		return nil, invalid("Invalid instance attribute: %s", in.Attribute)
	}
	return out, nil
}

func instanceARN(sc scope, id string) string {
	return "arn:aws:ec2:" + sc.region + ":" + sc.account + ":instance/" + id
}

func callerFor(sc scope) context.Context {
	return protocol.WithCaller(context.Background(), protocol.Caller{Account: sc.account, Region: sc.region})
}
