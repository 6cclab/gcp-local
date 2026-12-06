package compute

import (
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

func (s *Service) reserveVMIPsLocked(db resourceReader, scope, subnet string, used map[string]bool) error {
	instances, err := s.vm.instances.listLocked(db, "")
	if err != nil {
		return err
	}
	pool, _ := parseRef(subnet)
	for _, instance := range instances {
		if pool.Collection != "networks" && scopeOf(zoneRegion(resourceName(instance.GetZone()))) != scope {
			continue
		}
		for _, nic := range instance.NetworkInterfaces {
			if nic.GetSubnetwork() == subnet || (nic.GetSubnetwork() == "" && nic.GetNetwork() == subnet) {
				used[nic.GetNetworkIP()] = true
			}
		}
	}
	return nil
}

func (s *Service) prepareNICsLocked(db resourceReader, project, zone string, instance *computepb.Instance) error {
	if len(instance.NetworkInterfaces) == 0 {
		instance.NetworkInterfaces = []*computepb.NetworkInterface{{}}
	}
	region := zoneRegion(zone)
	scope := scopeOf(region)
	reserved := map[string]map[string]bool{}
	for index, nic := range instance.NetworkInterfaces {
		if nic == nil {
			return status.Error(codes.InvalidArgument, "Invalid network interface.")
		}
		nic.Name = proto.String(fmt.Sprintf("nic%d", index))
		def(&nic.StackType, "IPV4_ONLY")
		network := nic.GetNetwork()
		if network == "" && nic.GetSubnetwork() == "" {
			network = "default"
		}
		if network != "" && !strings.Contains(network, "/") {
			network = selfLink(project, "global", "networks", network)
		}
		subnet := nic.GetSubnetwork()
		if subnet != "" && !strings.Contains(subnet, "/") {
			subnet = selfLink(project, scope, "subnetworks", subnet)
		}

		// The default VPC has an implicit auto-mode subnet where the project
		// has not created its own default network.
		defaultNetwork := selfLink(project, "global", "networks", "default")
		defaultSubnet := selfLink(project, scope, "subnetworks", "default")
		if network == "" && subnet == defaultSubnet {
			network = defaultNetwork
		}
		networkRef, haveNetwork := parseRef(network)
		if network != "" && (!haveNetwork || networkRef.Scope != "global" || networkRef.Collection != "networks") {
			return status.Errorf(codes.InvalidArgument, "Invalid network %q.", network)
		}
		subnetProject := project
		if haveNetwork {
			subnetProject = networkRef.Project
		}
		if subnet != "" {
			r, ok := parseRef(subnet)
			if !ok || r.Scope != scope || r.Collection != "subnetworks" {
				return status.Errorf(codes.InvalidArgument, "The subnetwork must be in %s.", scope)
			}
			subnetProject = r.Project
		}
		subnetDB := db
		if subnetProject != project {
			if subnet == "" {
				return status.Error(codes.InvalidArgument, "Specify a subnetwork when using a Shared VPC network.")
			}
			_, host, err := sharedVPC(db)
			if err != nil {
				return err
			}
			if host != subnetProject {
				return status.Error(codes.InvalidArgument, "The subnetwork must be in the same project or its Shared VPC host project.")
			}
			other, err := s.db(subnetProject)
			if err != nil {
				return err
			}
			subnetDB = other
		}
		subnets, err := s.subnets.listLocked(subnetDB, scope)
		if err != nil {
			return err
		}
		var selected *computepb.Subnetwork
		for _, candidate := range subnets {
			if candidate.GetPurpose() != "PRIVATE" {
				continue
			}
			if (subnet != "" && candidate.GetSelfLink() == subnet) ||
				(subnet == "" && candidate.GetNetwork() == network) {
				selected = candidate
				break
			}
		}
		if selected == nil && subnet == "" && haveNetwork {
			n, found, err := s.networks.load(subnetDB, "global", networkRef.Name)
			if err != nil {
				return err
			}
			if found && n.IPv4Range != nil {
				prefix := netip.MustParsePrefix(n.GetIPv4Range())
				selected = &computepb.Subnetwork{Network: n.SelfLink, IpCidrRange: n.IPv4Range, GatewayAddress: proto.String(prefix.Addr().Next().String())}
			}
		}
		if selected == nil && network == defaultNetwork && (subnet == "" || subnet == defaultSubnet) {
			octet := autoSubnetOctet[region]
			if octet == 0 {
				octet = 128
			}
			cidr := fmt.Sprintf("10.%d.0.0/20", octet)
			selected = &computepb.Subnetwork{SelfLink: proto.String(defaultSubnet), Network: proto.String(defaultNetwork), IpCidrRange: proto.String(cidr)}
			if err := prepareSubnetwork(project, scope, selected); err != nil {
				return err
			}
		}
		if selected == nil {
			if subnet != "" {
				return notFound(subnetProject, scope, "subnetworks", resourceName(subnet))
			}
			return status.Errorf(codes.InvalidArgument, "The network %q has no subnetwork in %s.", network, region)
		}
		if network != "" && network != selected.GetNetwork() {
			return status.Error(codes.InvalidArgument, "The subnetwork does not belong to the network.")
		}
		nic.Network, nic.Subnetwork = selected.Network, selected.SelfLink
		ipPool := nic.GetSubnetwork()
		if ipPool == "" {
			ipPool = nic.GetNetwork()
		}
		used := reserved[ipPool]
		if used == nil {
			used = map[string]bool{selected.GetGatewayAddress(): true}
			reserved[ipPool] = used
			if err := s.reserveVMIPsLocked(db, scope, ipPool, used); err != nil {
				return err
			}
			if err := s.reserveNetworkIPsLocked(db, scope, used); err != nil {
				return err
			}
		}
		prefix := netip.MustParsePrefix(selected.GetIpCidrRange())
		if nic.GetNetworkIP() == "" {
			ip, err := nextSubnetIP(prefix, used, resourceName(nic.GetSubnetwork()))
			if err != nil {
				return err
			}
			nic.NetworkIP = proto.String(ip)
		} else {
			ip, err := netip.ParseAddr(nic.GetNetworkIP())
			if err != nil || ip == prefix.Addr() || !prefix.Contains(ip) || !prefix.Contains(ip.Next()) || used[ip.String()] {
				return status.Errorf(codes.InvalidArgument, "The IP address %q is unavailable in the subnetwork.", nic.GetNetworkIP())
			}
		}
		used[nic.GetNetworkIP()] = true
		for _, access := range nic.AccessConfigs {
			def(&access.Name, "External NAT")
			def(&access.Type, "ONE_TO_ONE_NAT")
			def(&access.NetworkTier, "PREMIUM")
			access.NatIP = proto.String(localIP)
		}
	}
	return nil
}

func (s *Service) setVMMachineType(project, scope string, in *computepb.Instance, machine string) error {
	link := canonical(project, machine)
	if !strings.Contains(machine, "/") {
		link = selfLink(project, scope, "machineTypes", machine)
	}
	ref, ok := parseRef(link)
	if !ok || ref.Collection != "machineTypes" || ref.Project != project || ref.Scope != scope {
		return status.Errorf(codes.InvalidArgument, "Invalid machine type %q.", machine)
	}
	if _, ok := parseMachineType(ref.Name); !ok {
		return notFound(project, scope, "machineTypes", ref.Name)
	}
	in.MachineType = proto.String(link)
	return nil
}

type vmDiskPlan struct {
	disk   *computepb.Disk
	image  string
	create bool
}

func (s *Service) initInstanceDisksLocked(project, scope string, vm *computepb.Instance) ([]vmDiskPlan, error) {
	var plans []vmDiskPlan
	var boot int
	for index, attach := range vm.Disks {
		if attach == nil {
			return nil, status.Error(codes.InvalidArgument, "Invalid attached disk.")
		}
		if attach.Boot == nil && index == 0 {
			attach.Boot = proto.Bool(true)
		}
		if attach.GetBoot() {
			boot++
		}
		plan := vmDiskPlan{}
		switch init := attach.GetInitializeParams(); {
		case init != nil && attach.GetSource() != "":
			return nil, status.Error(codes.InvalidArgument, "An attached disk cannot have both source and initializeParams.")
		case init != nil:
			name := init.GetDiskName()
			if name == "" {
				name = vm.GetName()
				if !attach.GetBoot() {
					name = fmt.Sprintf("%s-%d", vm.GetName(), index)
				}
			}
			plan.disk = &computepb.Disk{
				Name: proto.String(name), SizeGb: init.DiskSizeGb, Type: init.DiskType, Description: init.Description,
				SourceImage: init.SourceImage, SourceSnapshot: init.SourceSnapshot, Labels: init.Labels,
				ProvisionedIops: init.ProvisionedIops, ProvisionedThroughput: init.ProvisionedThroughput,
				ResourcePolicies: init.ResourcePolicies, DiskEncryptionKey: attach.DiskEncryptionKey, ReplicaZones: init.ReplicaZones,
			}
			var err error
			plan.image, err = s.prepareDiskLocked(project, scope, plan.disk)
			if err != nil {
				return nil, err
			}
			plan.create = true
			if attach.AutoDelete == nil {
				attach.AutoDelete = proto.Bool(true)
			}
		default:
			link, disk, err := s.diskReferenceLocked(project, scope, attach.GetSource())
			if err != nil {
				return nil, err
			}
			attach.Source, plan.disk = proto.String(link), disk
		}
		plans = append(plans, plan)
	}
	if boot != 1 {
		return nil, status.Error(codes.InvalidArgument, "Exactly one boot disk is required.")
	}
	return plans, nil
}

func (s *Service) attachVMVolume(tx *sql.Tx, vm *computepb.Instance, attach *computepb.AttachedDisk, disk *computepb.Disk, index int32) error {
	r, _ := parseRef(disk.GetSelfLink())
	def(&attach.Mode, "READ_WRITE")
	if attach.GetMode() != "READ_WRITE" && attach.GetMode() != "READ_ONLY" {
		return status.Errorf(codes.InvalidArgument, "Invalid disk mode %q.", attach.GetMode())
	}
	if len(disk.Users) > 0 && attach.GetMode() != "READ_ONLY" {
		return status.Errorf(codes.FailedPrecondition, "The disk resource '%s' is already being used by '%s'", relative(disk.GetSelfLink()), relative(disk.Users[0]))
	}
	def(&attach.DeviceName, disk.GetName())
	for _, other := range vm.Disks {
		if other != attach && (other.GetSource() == disk.GetSelfLink() || other.GetDeviceName() == attach.GetDeviceName()) {
			return status.Error(codes.InvalidArgument, "The disk source and device name must be unique on the instance.")
		}
	}
	attach.Source, attach.DiskSizeGb = disk.SelfLink, disk.SizeGb
	attach.Index = proto.Int32(index)
	def(&attach.Interface, "SCSI")
	def(&attach.Type, "PERSISTENT")
	attach.Kind = proto.String("compute#attachedDisk")
	if attach.AutoDelete == nil {
		attach.AutoDelete = proto.Bool(false)
	}
	updateDiskUser(disk, vm.GetSelfLink(), s.opts.Now().Format(timeFormat), true)
	return s.vm.disks.save(tx, r.Scope, disk)
}

type vmInstancePlan struct {
	instance *computepb.Instance
	disks    []vmDiskPlan
}

func (s *Service) planInstanceLocked(project, scope string, body *computepb.Instance) (vmInstancePlan, error) {
	if body == nil || !namePattern.MatchString(body.GetName()) {
		return vmInstancePlan{}, status.Errorf(codes.InvalidArgument, "Invalid value for field 'resource.name': %q.", body.GetName())
	}
	vm := proto.CloneOf(body)
	if err := s.setVMMachineType(project, scope, vm, vm.GetMachineType()); err != nil {
		return vmInstancePlan{}, err
	}
	plans, err := s.initInstanceDisksLocked(project, scope, vm)
	return vmInstancePlan{vm, plans}, err
}

func (s *Service) writeInstanceLocked(tx *sql.Tx, project, scope, manager, template string, plan vmInstancePlan) error {
	vm := plan.instance
	if err := s.vm.instances.initResource(tx, project, scope, vm); err != nil {
		return err
	}
	if err := s.prepareNICsLocked(tx, project, resourceName(scope), vm); err != nil {
		return err
	}
	for index, plan := range plan.disks {
		disk := plan.disk
		if plan.create {
			if err := s.vm.disks.initResource(tx, project, scope, disk); err != nil {
				return err
			}
			if err := s.seedDisk(disk); err != nil {
				return err
			}
			if err := saveArtifactImage(tx, disk.GetId(), plan.image); err != nil {
				return err
			}
		} else {
			r, _ := parseRef(disk.GetSelfLink())
			var err error
			disk, err = loadResource(s.vm.disks, tx, project, r.Scope, r.Name)
			if err != nil {
				return err
			}
		}
		if err := s.attachVMVolume(tx, vm, vm.Disks[index], disk, int32(index)); err != nil {
			return err
		}
	}
	if vm.Metadata == nil {
		vm.Metadata = &computepb.Metadata{}
	}
	metadataDefaults(vm.Metadata)
	if vm.Tags == nil {
		vm.Tags = &computepb.Tags{}
	}
	tagDefaults(vm.Tags)
	for _, account := range vm.ServiceAccounts {
		if account.GetEmail() == "default" {
			account.Email = proto.String(defaultVMAccount(project))
		}
	}
	vm.LabelFingerprint = proto.String(labelsFingerprint(vm.Labels))
	vm.Fingerprint = proto.String(fingerprint(vm))
	vm.Status, vm.StatusMessage = proto.String(vmProvisioning), nil
	if err := s.vm.instances.save(tx, scope, vm); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO compute_vm_lifecycle (name, scope, since, manager, template) VALUES (?, ?, ?, ?, ?)`,
		vm.GetName(), scope, s.opts.Now().UnixNano(), manager, template)
	return err
}

func (s *Service) insertInstance(project, zone string, body *computepb.Instance) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	scope := zoneScope(zone)
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	plan, err := s.planInstanceLocked(project, scope, body)
	if err != nil {
		return nil, err
	}
	op, err := runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
		if err := s.writeInstanceLocked(tx, project, scope, "", "", plan); err != nil {
			return nil, err
		}
		vm := plan.instance
		return s.startVMOperationLocked(tx, project, scope, "insert", vm)
	})
	if err == nil {
		s.vm.projects[project] = true
	}
	return op, err
}

func (s *Service) changeVMState(project, zone, name, action string) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	scope := zoneScope(zone)
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	vm, err := loadResource(s.vm.instances, db, project, scope, name)
	if err != nil {
		return nil, err
	}
	next, err := requestVMState(vm.GetStatus(), action)
	if err != nil {
		return nil, err
	}
	if next == vm.GetStatus() && next == vmStopping {
		var name string
		if err := db.QueryRow(`SELECT operation FROM compute_vm_lifecycle WHERE scope = ? AND name = ?`, scope, vm.GetName()).Scan(&name); err != nil {
			return nil, err
		}
		return readOperation(db, project, scope, name)
	}
	if next != vm.GetStatus() && (action == "stop" || action == "suspend" || action == "reset") {
		if err := s.stopVMContainerLocked(vm.GetSelfLink()); err != nil {
			return nil, status.Errorf(codes.Unavailable, "Stop instance container: %v", err)
		}
	}
	return runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
		if next != vm.GetStatus() {
			vm.Status, vm.StatusMessage = proto.String(next), nil
			if err := s.vm.instances.save(tx, scope, vm); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(`UPDATE compute_vm_lifecycle SET since = ? WHERE scope = ? AND name = ?`, s.opts.Now().UnixNano(), scope, name); err != nil {
				return nil, err
			}
			return s.startVMOperationLocked(tx, project, scope, action, vm)
		}
		return s.opLocked(tx, project, scope, action, vm.GetSelfLink(), vm.GetId())
	})
}

func (s *Service) detachVMVolume(tx *sql.Tx, project string, vm *computepb.Instance, attach *computepb.AttachedDisk, deleting bool) (*computepb.Disk, error) {
	r, ok := parseRef(attach.GetSource())
	if !ok {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid disk source %q.", attach.GetSource())
	}
	disk, err := loadResource(s.vm.disks, tx, project, r.Scope, r.Name)
	if err != nil {
		return nil, err
	}
	updateDiskUser(disk, vm.GetSelfLink(), s.opts.Now().Format(timeFormat), false)
	if deleting && attach.GetAutoDelete() && len(disk.Users) == 0 {
		if err := s.vm.disks.remove(tx, r.Scope, r.Name); err != nil {
			return nil, err
		}
		return disk, removeArtifactImage(tx, disk.GetId())
	}
	return nil, s.vm.disks.save(tx, r.Scope, disk)
}

func (s *Service) removeInstanceLocked(tx *sql.Tx, project, scope string, vm *computepb.Instance) ([]*computepb.Disk, error) {
	var removed []*computepb.Disk
	for _, attach := range vm.Disks {
		disk, err := s.detachVMVolume(tx, project, vm, attach, true)
		if err != nil {
			return nil, err
		}
		if disk != nil {
			removed = append(removed, disk)
		}
	}
	if _, err := tx.Exec(`DELETE FROM compute_vm_group_members WHERE instance_link = ?`, vm.GetSelfLink()); err != nil {
		return nil, err
	}
	var operation string
	if err := tx.QueryRow(`SELECT operation FROM compute_vm_lifecycle WHERE scope = ? AND name = ?`, scope, vm.GetName()).Scan(&operation); err != nil {
		return nil, err
	}
	if err := s.finishVMOperationLocked(tx, project, scope, operation, vm.GetName(), "OPERATION_ABORTED", "The instance was deleted."); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM compute_vm_lifecycle WHERE scope = ? AND name = ?`, scope, vm.GetName()); err != nil {
		return nil, err
	}
	return removed, s.vm.instances.remove(tx, scope, vm.GetName())
}

func (s *Service) deleteInstance(project, zone, name string) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	scope := zoneScope(zone)
	vm, err := loadResource(s.vm.instances, db, project, scope, name)
	if err != nil {
		return nil, err
	}
	if vm.GetDeletionProtection() {
		return nil, status.Errorf(codes.InvalidArgument, "The instance '%s' cannot be deleted because deletion protection is enabled.", name)
	}
	if err := s.stopVMContainerLocked(vm.GetSelfLink()); err != nil {
		return nil, status.Errorf(codes.Unavailable, "Stop instance container: %v", err)
	}
	var removed []*computepb.Disk
	op, err := runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
		var err error
		removed, err = s.removeInstanceLocked(tx, project, scope, vm)
		if err != nil {
			return nil, err
		}
		return s.opLocked(tx, project, scope, "delete", vm.GetSelfLink(), vm.GetId())
	})
	if err == nil {
		delete(s.vm.serial, vm.GetSelfLink())
		for _, disk := range removed {
			s.removeVMVolume(disk)
		}
	}
	return op, err
}

func (s *Service) changeInstanceDisk(project, zone, name, device string, body *computepb.AttachedDisk) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	scope := zoneScope(zone)
	vm, err := loadResource(s.vm.instances, db, project, scope, name)
	if err != nil {
		return nil, err
	}
	var disk *computepb.Disk
	if body != nil {
		_, disk, err = s.diskReferenceLocked(project, scope, body.GetSource())
		if err != nil {
			return nil, err
		}
	}
	return runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
		action := "attachDisk"
		if body != nil {
			if body.GetBoot() && (vm.GetStatus() != vmTerminated || slices.ContainsFunc(vm.Disks, (*computepb.AttachedDisk).GetBoot)) {
				return nil, status.Error(codes.FailedPrecondition, "Attach a boot disk to a stopped instance without an existing boot disk.")
			}
			index := int32(0)
			for _, attached := range vm.Disks {
				index = max(index, attached.GetIndex()+1)
			}
			attach := proto.CloneOf(body)
			if err := s.attachVMVolume(tx, vm, attach, disk, index); err != nil {
				return nil, err
			}
			vm.Disks = append(vm.Disks, attach)
		} else {
			action = "detachDisk"
			index := slices.IndexFunc(vm.Disks, func(d *computepb.AttachedDisk) bool { return d.GetDeviceName() == device })
			if index < 0 {
				return nil, status.Errorf(codes.NotFound, "The disk device '%s' was not found.", device)
			}
			if vm.Disks[index].GetBoot() && vm.GetStatus() != vmTerminated {
				return nil, status.Error(codes.FailedPrecondition, "Stop the instance before detaching its boot disk.")
			}
			if _, err := s.detachVMVolume(tx, project, vm, vm.Disks[index], false); err != nil {
				return nil, err
			}
			vm.Disks = slices.Delete(vm.Disks, index, index+1)
		}
		if err := s.vm.instances.save(tx, scope, vm); err != nil {
			return nil, err
		}
		return s.opLocked(tx, project, scope, action, vm.GetSelfLink(), vm.GetId())
	})
}
