package compute

import (
	"database/sql"
	"slices"
	"strconv"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func (s *Service) templateLocked(project, scope, source string) (*computepb.InstanceTemplate, error) {
	source, query, _ := strings.Cut(source, "?")
	link := canonical(project, source)
	if source != "" && !strings.Contains(source, "/") {
		link = selfLink(project, "global", "instanceTemplates", source)
	}
	r, ok := parseRef(link)
	if !ok || r.Collection != "instanceTemplates" || (r.Scope != "global" && r.Scope != scope && r.Scope != scopeOf(zoneRegion(resourceName(scope)))) {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid instance template %q.", source)
	}
	name := r.Name
	if id, ok := strings.CutPrefix(query, "uniqueId="); ok {
		name = id
	}
	return s.loadTemplateLocked(r.Project, r.Scope, name)
}

func (s *Service) loadTemplateLocked(project, scope, name string) (*computepb.InstanceTemplate, error) {
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	if id, err := strconv.ParseUint(name, 10, 64); err == nil {
		templates, err := s.vm.templates.listLocked(db, scope)
		if err != nil {
			return nil, err
		}
		for _, t := range templates {
			if t.GetId() == id {
				return t, nil
			}
		}
		return nil, notFound(project, scope, "instanceTemplates", name)
	}
	return loadResource(s.vm.templates, db, project, scope, name)
}

func (s *Service) getTemplate(project, scope, name string) (*computepb.InstanceTemplate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadTemplateLocked(project, scope, name)
}

// InstanceProperties and Instance share JSON field names. Decode the
// applicable properties so new template fields can reach their instances.
func instanceFromTemplate(template *computepb.InstanceTemplate, name string) (*computepb.Instance, error) {
	vm := &computepb.Instance{Name: proto.String(name)}
	if template.GetProperties() == nil {
		return nil, status.Error(codes.InvalidArgument, "The template needs instance properties.")
	}
	data, err := protojson.Marshal(template.GetProperties())
	if err != nil {
		return nil, err
	}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(data, vm); err != nil {
		return nil, err
	}
	vm.Name = proto.String(name)
	return vm, nil
}

func (s *Service) prepareTemplate(_ string, _ string, template *computepb.InstanceTemplate) error {
	if template.GetProperties() == nil {
		return status.Error(codes.InvalidArgument, "The instance template needs properties.")
	}
	props := template.Properties
	if _, ok := parseMachineType(resourceName(props.GetMachineType())); !ok {
		return status.Errorf(codes.InvalidArgument, "Invalid machine type %q.", props.GetMachineType())
	}
	return nil
}

type managedVM struct {
	scope, template string
	vm              *computepb.Instance
}

func (s *Service) managedVMsLocked(db resourceReader, project, manager string) ([]managedVM, error) {
	rows, err := db.Query(`SELECT scope, name, template FROM compute_vm_lifecycle WHERE manager = ? ORDER BY scope, name`, manager)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type member struct{ scope, name, template string }
	var members []member
	for rows.Next() {
		var entry member
		if err := rows.Scan(&entry.scope, &entry.name, &entry.template); err != nil {
			return nil, err
		}
		members = append(members, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	out := make([]managedVM, 0, len(members))
	for _, member := range members {
		vm, err := loadResource(s.vm.instances, db, project, member.scope, member.name)
		if err != nil {
			return nil, err
		}
		out = append(out, managedVM{member.scope, member.template, vm})
	}
	return out, nil
}

func distributionZones(scope string, manager *computepb.InstanceGroupManager) ([]string, error) {
	if zone, ok := strings.CutPrefix(scope, "zones/"); ok {
		return []string{zone}, nil
	}
	region := resourceName(scope)
	var known []string
	for _, zone := range regionZones[region] {
		known = append(known, region+"-"+zone)
	}
	var zones []string
	for _, entry := range manager.GetDistributionPolicy().GetZones() {
		zone := resourceName(entry.GetZone())
		if !slices.Contains(known, zone) {
			return nil, status.Errorf(codes.InvalidArgument, "Zone %q is outside %s.", zone, region)
		}
		if !slices.Contains(zones, zone) {
			zones = append(zones, zone)
		}
	}
	if len(zones) == 0 {
		zones = known
	}
	if len(zones) == 0 {
		return nil, status.Errorf(codes.InvalidArgument, "Unknown region %q.", region)
	}
	return zones, nil
}

func (s *Service) managerTemplateLocked(project, scope string, manager *computepb.InstanceGroupManager) (*computepb.InstanceTemplate, error) {
	if manager.GetInstanceTemplate() == "" && len(manager.Versions) > 0 {
		manager.InstanceTemplate = manager.Versions[0].InstanceTemplate
	}
	template, err := s.templateLocked(project, scope, manager.GetInstanceTemplate())
	if err != nil {
		return nil, err
	}
	manager.InstanceTemplate = template.SelfLink
	for _, version := range manager.Versions {
		t, err := s.templateLocked(project, scope, version.GetInstanceTemplate())
		if err != nil {
			return nil, err
		}
		version.InstanceTemplate = t.SelfLink
	}
	return template, nil
}

func (s *Service) managedNameLocked(db resourceReader, scope, base string, names map[string]bool) (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	for range 100 {
		var suffix [4]byte
		for i := range suffix {
			suffix[i] = alphabet[s.vm.random(len(alphabet))]
		}
		name := base + "-" + string(suffix[:])
		if names[name] {
			continue
		}
		_, exists, err := s.vm.instances.load(db, scope, name)
		if err != nil {
			return "", err
		}
		if !exists {
			names[name] = true
			return name, nil
		}
	}
	return "", status.Error(codes.ResourceExhausted, "Could not find an unused managed instance name.")
}

type managedVMPlan struct {
	scope, template string
	instance        vmInstancePlan
}

func (s *Service) planManagedVMsLocked(db resourceReader, project, scope string, manager *computepb.InstanceGroupManager, template *computepb.InstanceTemplate, members []managedVM) ([]managedVMPlan, error) {
	zones, err := distributionZones(scope, manager)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	counts := map[string]int{}
	for _, member := range members {
		counts[resourceName(member.scope)]++
	}
	templates := map[string]*computepb.InstanceTemplate{template.GetSelfLink(): template}
	for _, version := range manager.Versions {
		link := version.GetInstanceTemplate()
		if templates[link] == nil {
			t, err := s.templateLocked(project, scope, link)
			if err != nil {
				return nil, err
			}
			templates[link] = t
		}
	}
	var plans []managedVMPlan
	for i := len(members); i < int(manager.GetTargetSize()); i++ {
		zone := zones[0]
		for _, candidate := range zones[1:] {
			if counts[candidate] < counts[zone] {
				zone = candidate
			}
		}
		counts[zone]++
		itemScope := zoneScope(zone)
		name, err := s.managedNameLocked(db, itemScope, manager.GetBaseInstanceName(), names)
		if err != nil {
			return nil, err
		}
		itemTemplate := templates[managedTemplateLink(manager, i)]
		if itemTemplate == nil {
			itemTemplate = template
		}
		body, err := instanceFromTemplate(itemTemplate, name)
		if err != nil {
			return nil, err
		}
		plan, err := s.planInstanceLocked(project, itemScope, body)
		if err != nil {
			return nil, err
		}
		plans = append(plans, managedVMPlan{itemScope, itemTemplate.GetSelfLink(), plan})
	}
	return plans, nil
}

func managedTemplateLink(manager *computepb.InstanceGroupManager, index int) string {
	remainder := manager.GetInstanceTemplate()
	for _, version := range manager.Versions {
		size := version.GetTargetSize()
		if size == nil {
			remainder = version.GetInstanceTemplate()
			continue
		}
		count := int(size.GetFixed())
		if size.Percent != nil {
			count = (int(manager.GetTargetSize())*int(size.GetPercent()) + 99) / 100
		}
		if index < count {
			return version.GetInstanceTemplate()
		}
		index -= count
	}
	return remainder
}

func normalizeManager(manager *computepb.InstanceGroupManager) {
	if proto.Equal(manager.ResourcePolicies, &computepb.InstanceGroupManagerResourcePolicies{}) {
		manager.ResourcePolicies = nil
	}
	def(&manager.ListManagedInstancesResults, "PAGELESS")
}

func (s *Service) insertManager(project, scope string, body *computepb.InstanceGroupManager) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	if body == nil {
		return nil, status.Error(codes.InvalidArgument, "The request needs an instance group manager.")
	}
	manager := proto.CloneOf(body)
	normalizeManager(manager)
	def(&manager.BaseInstanceName, manager.GetName())
	if !namePattern.MatchString(manager.GetBaseInstanceName()) || len(manager.GetBaseInstanceName()) > 58 {
		return nil, status.Error(codes.InvalidArgument, "Invalid baseInstanceName. Use at most 58 characters.")
	}
	if manager.GetTargetSize() < 0 {
		return nil, status.Error(codes.InvalidArgument, "targetSize must be nonnegative.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	template, err := s.managerTemplateLocked(project, scope, manager)
	if err != nil {
		return nil, err
	}
	plans, err := s.planManagedVMsLocked(db, project, scope, manager, template, nil)
	if err != nil {
		return nil, err
	}
	op, err := runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
		if err := s.vm.managers.initResource(tx, project, scope, manager); err != nil {
			return nil, err
		}
		group := &computepb.InstanceGroup{
			Name: manager.Name, NamedPorts: manager.NamedPorts, Size: proto.Int32(manager.GetTargetSize()),
		}
		if err := s.vm.groups.initResource(tx, project, scope, group); err != nil {
			return nil, err
		}
		group.Fingerprint = proto.String(fingerprint(group))
		manager.InstanceGroup = group.SelfLink
		manager.Fingerprint = proto.String(fingerprint(manager))
		if err := s.vm.groups.save(tx, scope, group); err != nil {
			return nil, err
		}
		if err := s.vm.managers.save(tx, scope, manager); err != nil {
			return nil, err
		}
		for _, plan := range plans {
			if err := s.writeInstanceLocked(tx, project, plan.scope, manager.GetSelfLink(), plan.template, plan.instance); err != nil {
				return nil, err
			}
		}
		return s.opLocked(tx, project, opScope(scope), "insert", manager.GetSelfLink(), manager.GetId())
	})
	if err == nil {
		s.vm.projects[project] = true
	}
	return op, err
}

func (s *Service) changeManager(project, scope, name, action string, patch *computepb.InstanceGroupManager) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	manager, err := loadResource(s.vm.managers, db, project, scope, name)
	if err != nil {
		return nil, err
	}
	if patch == nil {
		return nil, status.Error(codes.InvalidArgument, "The request needs an instance group manager.")
	}
	if fp := patch.GetFingerprint(); fp != "" {
		if err := checkVMFingerprint(manager.GetFingerprint(), fp); err != nil {
			return nil, err
		}
	}
	if patch.InstanceTemplate != nil || len(patch.Versions) > 0 {
		manager.InstanceTemplate = patch.InstanceTemplate
		if len(patch.Versions) == 0 {
			manager.Versions = nil
		}
	}
	mergePatch(manager.ProtoReflect(), patch.ProtoReflect())
	normalizeManager(manager)
	template, err := s.managerTemplateLocked(project, scope, manager)
	if err != nil {
		return nil, err
	}
	return s.applyManagerSizeLocked(db, project, scope, manager, template, action)
}

func (s *Service) deleteManager(project, scope, name string) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	manager, err := loadResource(s.vm.managers, db, project, scope, name)
	if err != nil {
		return nil, err
	}
	manager.TargetSize = proto.Int32(0)
	return s.applyManagerSizeLocked(db, project, scope, manager, nil, "delete")
}

func (s *Service) applyManagerSizeLocked(db *sql.DB, project, scope string, manager *computepb.InstanceGroupManager, template *computepb.InstanceTemplate, action string) (*computepb.Operation, error) {
	size := int(manager.GetTargetSize())
	if size < 0 {
		return nil, status.Error(codes.InvalidArgument, "targetSize must be nonnegative.")
	}
	members, err := s.managedVMsLocked(db, project, manager.GetSelfLink())
	if err != nil {
		return nil, err
	}
	var plans []managedVMPlan
	if size > len(members) {
		plans, err = s.planManagedVMsLocked(db, project, scope, manager, template, members)
		if err != nil {
			return nil, err
		}
	}
	dropped := members[min(len(members), size):]
	for _, member := range dropped {
		if member.vm.GetDeletionProtection() {
			return nil, status.Errorf(codes.InvalidArgument, "Instance %q has deletion protection enabled.", member.vm.GetName())
		}
	}
	for _, member := range dropped {
		if err := s.stopVMContainerLocked(member.vm.GetSelfLink()); err != nil {
			return nil, status.Errorf(codes.Unavailable, "Stop instance container: %v", err)
		}
	}
	var removed []*computepb.Disk
	op, err := runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
		for _, plan := range plans {
			if err := s.writeInstanceLocked(tx, project, plan.scope, manager.GetSelfLink(), plan.template, plan.instance); err != nil {
				return nil, err
			}
		}
		for _, member := range dropped {
			disks, err := s.removeInstanceLocked(tx, project, member.scope, member.vm)
			if err != nil {
				return nil, err
			}
			removed = append(removed, disks...)
		}
		if action == "delete" {
			if err := s.vm.groups.remove(tx, scope, manager.GetName()); err != nil {
				return nil, err
			}
			if err := s.vm.managers.remove(tx, scope, manager.GetName()); err != nil {
				return nil, err
			}
		} else {
			group, err := loadResource(s.vm.groups, tx, project, scope, manager.GetName())
			if err != nil {
				return nil, err
			}
			group.NamedPorts, group.Size = manager.NamedPorts, manager.TargetSize
			group.Fingerprint = proto.String(fingerprint(group))
			manager.Fingerprint = proto.String(fingerprint(manager))
			if err := s.vm.groups.save(tx, scope, group); err != nil {
				return nil, err
			}
			if err := s.vm.managers.save(tx, scope, manager); err != nil {
				return nil, err
			}
		}
		return s.opLocked(tx, project, opScope(scope), action, manager.GetSelfLink(), manager.GetId())
	})
	if err == nil {
		for _, member := range dropped {
			delete(s.vm.serial, member.vm.GetSelfLink())
		}
		for _, disk := range removed {
			s.removeVMVolume(disk)
		}
	}
	return op, err
}

func (s *Service) describeManagerLocked(db resourceReader, project string, manager *computepb.InstanceGroupManager) error {
	members, err := s.managedVMsLocked(db, project, manager.GetSelfLink())
	if err != nil {
		return err
	}
	var creating, stable int32
	for _, member := range members {
		if member.vm.GetStatus() == vmProvisioning || member.vm.GetStatus() == vmStaging {
			creating++
		} else {
			stable++
		}
	}
	manager.CurrentActions = &computepb.InstanceGroupManagerActionsSummary{Creating: &creating, None: &stable}
	reached := creating == 0 && reachedVersion(manager, members)
	isStable := creating == 0 && int32(len(members)) == manager.GetTargetSize()
	if manager.GetUpdatePolicy().GetType() == "PROACTIVE" {
		isStable = isStable && reached
	}
	manager.Status = &computepb.InstanceGroupManagerStatus{
		IsStable:      proto.Bool(isStable),
		VersionTarget: &computepb.InstanceGroupManagerStatusVersionTarget{IsReached: proto.Bool(reached)},
	}
	return nil
}

func (s *Service) getManager(project, scope, name string) (*computepb.InstanceGroupManager, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	manager, err := loadResource(s.vm.managers, db, project, scope, name)
	if err != nil {
		return nil, err
	}
	return manager, s.describeManagerLocked(db, project, manager)
}

func (s *Service) listManagers(project, scope string) ([]*computepb.InstanceGroupManager, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	items, err := s.vm.managers.listLocked(db, scope)
	if err != nil {
		return nil, err
	}
	for _, manager := range items {
		if err := s.describeManagerLocked(db, project, manager); err != nil {
			return nil, err
		}
	}
	return items, nil
}

func (s *Service) listManagedVMs(project, scope, name string) ([]*computepb.ManagedInstance, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	manager, err := loadResource(s.vm.managers, db, project, scope, name)
	if err != nil {
		return nil, err
	}
	members, err := s.managedVMsLocked(db, project, manager.GetSelfLink())
	if err != nil {
		return nil, err
	}
	var items []*computepb.ManagedInstance
	for _, member := range members {
		vm := member.vm
		action := "NONE"
		if vm.GetStatus() == vmProvisioning || vm.GetStatus() == vmStaging {
			action = "CREATING"
		}
		items = append(items, &computepb.ManagedInstance{
			Name: vm.Name, Id: vm.Id, Instance: vm.SelfLink, InstanceStatus: vm.Status, CurrentAction: &action,
			Version: &computepb.ManagedInstanceVersion{InstanceTemplate: proto.String(member.template)},
		})
	}
	return items, nil
}

func (s *Service) changeGroupMembers(project, scope, name string, links []string, add bool) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	group, err := loadResource(s.vm.groups, db, project, scope, name)
	if err != nil {
		return nil, err
	}
	if _, managed, err := s.vm.managers.load(db, scope, name); err != nil {
		return nil, err
	} else if managed {
		return nil, status.Error(codes.InvalidArgument, "Use the instance group manager to change its membership.")
	}
	return runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
		action := "removeInstances"
		for _, link := range links {
			link = canonical(project, link)
			r, ok := parseRef(link)
			if !ok || r.Scope != scope || r.Project != project || r.Collection != "instances" {
				return nil, status.Errorf(codes.InvalidArgument, "Invalid instance %q for group %s.", link, name)
			}
			if add {
				action = "addInstances"
				vm, err := loadResource(s.vm.instances, tx, project, scope, r.Name)
				if err != nil {
					return nil, err
				}
				if len(vm.NetworkInterfaces) > 0 {
					nic := vm.NetworkInterfaces[0]
					if group.GetNetwork() != "" && group.GetNetwork() != nic.GetNetwork() {
						return nil, status.Error(codes.InvalidArgument, "The instance and group must belong to the same network.")
					}
					group.Network, group.Subnetwork = nic.Network, nic.Subnetwork
				}
				if _, err := tx.Exec(`INSERT OR IGNORE INTO compute_vm_group_members VALUES (?, ?)`, group.GetSelfLink(), link); err != nil {
					return nil, err
				}
			} else if _, err := tx.Exec(`DELETE FROM compute_vm_group_members WHERE group_link = ? AND instance_link = ?`, group.GetSelfLink(), link); err != nil {
				return nil, err
			}
		}
		group.Fingerprint = proto.String(fingerprint(group))
		if err := s.vm.groups.save(tx, scope, group); err != nil {
			return nil, err
		}
		return s.opLocked(tx, project, opScope(scope), action, group.GetSelfLink(), group.GetId())
	})
}

func (s *Service) groupMembersLocked(db resourceReader, project, scope string, group *computepb.InstanceGroup) ([]*computepb.Instance, error) {
	manager, exists, err := s.vm.managers.load(db, scope, group.GetName())
	if err != nil {
		return nil, err
	}
	var items []*computepb.Instance
	if exists {
		members, err := s.managedVMsLocked(db, project, manager.GetSelfLink())
		for _, member := range members {
			items = append(items, member.vm)
		}
		return items, err
	}
	rows, err := db.Query(`SELECT instance_link FROM compute_vm_group_members WHERE group_link = ? ORDER BY instance_link`, group.GetSelfLink())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var links []string
	for rows.Next() {
		var link string
		if err := rows.Scan(&link); err != nil {
			return nil, err
		}
		links = append(links, link)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for _, link := range links {
		r, _ := parseRef(link)
		item, err := loadResource(s.vm.instances, db, project, r.Scope, r.Name)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}

func (s *Service) instanceGroup(project, scope, name string) (*computepb.InstanceGroup, []*computepb.Instance, error) {
	if err := checkProject(project); err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, nil, err
	}
	group, err := loadResource(s.vm.groups, db, project, scope, name)
	if err != nil {
		return nil, nil, err
	}
	items, err := s.groupMembersLocked(db, project, scope, group)
	group.Size = proto.Int32(int32(len(items)))
	return group, items, err
}

func (s *Service) setGroupPorts(project, scope, name, fp string, ports []*computepb.NamedPort) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	return runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
		group, err := loadResource(s.vm.groups, tx, project, scope, name)
		if err != nil {
			return nil, err
		}
		if fp != "" {
			if err := checkVMFingerprint(group.GetFingerprint(), fp); err != nil {
				return nil, err
			}
		}
		group.NamedPorts = ports
		group.Fingerprint = proto.String(fingerprint(group))
		if err := s.vm.groups.save(tx, scope, group); err != nil {
			return nil, err
		}
		manager, found, err := s.vm.managers.load(tx, scope, name)
		if err != nil {
			return nil, err
		}
		if found {
			manager.NamedPorts = ports
			manager.Fingerprint = proto.String(fingerprint(manager))
			if err := s.vm.managers.save(tx, scope, manager); err != nil {
				return nil, err
			}
		}
		return s.opLocked(tx, project, opScope(scope), "setNamedPorts", group.GetSelfLink(), group.GetId())
	})
}

func (s *Service) deleteGroup(project, scope, name string) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	return runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
		group, err := loadResource(s.vm.groups, tx, project, scope, name)
		if err != nil {
			return nil, err
		}
		if _, found, err := s.vm.managers.load(tx, scope, name); err != nil {
			return nil, err
		} else if found {
			return nil, status.Error(codes.FailedPrecondition, "Delete the instance group manager to delete its group.")
		}
		if _, err := tx.Exec(`DELETE FROM compute_vm_group_members WHERE group_link = ?`, group.GetSelfLink()); err != nil {
			return nil, err
		}
		if err := s.vm.groups.remove(tx, scope, name); err != nil {
			return nil, err
		}
		return s.opLocked(tx, project, opScope(scope), "delete", group.GetSelfLink(), group.GetId())
	})
}

func (s *Service) listGroups(project, scope string) ([]*computepb.InstanceGroup, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	items, err := s.vm.groups.listLocked(db, scope)
	if err != nil {
		return nil, err
	}
	for _, group := range items {
		members, err := s.groupMembersLocked(db, project, scope, group)
		if err != nil {
			return nil, err
		}
		group.Size = proto.Int32(int32(len(members)))
	}
	return items, nil
}

func groupInstances(members []*computepb.Instance, namedPorts []*computepb.NamedPort, state string) []*computepb.InstanceWithNamedPorts {
	var items []*computepb.InstanceWithNamedPorts
	for _, vm := range members {
		if state == "RUNNING" && vm.GetStatus() != vmRunning {
			continue
		}
		items = append(items, &computepb.InstanceWithNamedPorts{Instance: vm.SelfLink, Status: vm.Status, NamedPorts: namedPorts})
	}
	return items
}
