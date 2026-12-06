package compute

import (
	"database/sql"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

type rolloutAction int

const (
	rolloutWait rolloutAction = iota
	rolloutAdd
	rolloutRemove
)

func rollingStep(target, total, ready, surge, unavailable int32, outdated, outdatedReady bool) rolloutAction {
	if total < target {
		return rolloutAdd
	}
	if !outdated {
		return rolloutWait
	}
	remainingReady := ready
	if outdatedReady {
		remainingReady--
	}
	canRemove := remainingReady >= max(0, target-unavailable)
	if total > target && canRemove {
		return rolloutRemove
	}
	if total < target+surge {
		return rolloutAdd
	}
	if canRemove {
		return rolloutRemove
	}
	return rolloutWait
}

func (s *Service) rollManagerLocked(db *sql.DB, project, scope string, manager *computepb.InstanceGroupManager) error {
	members, err := s.managedVMsLocked(db, project, manager.GetSelfLink())
	if err != nil {
		return err
	}
	target := manager.GetTargetSize()
	if target <= 0 {
		return nil
	}
	template, err := s.managerTemplateLocked(project, scope, manager)
	if err != nil {
		return err
	}
	desired := make(map[string]int32)
	var versionOrder []string
	for i := int32(0); i < target; i++ {
		link := managedTemplateLink(manager, int(i))
		if link == "" {
			link = template.GetSelfLink()
		}
		if desired[link] == 0 {
			versionOrder = append(versionOrder, link)
		}
		desired[link]++
	}
	var ready int32
	var outdated *managedVM
	for i := range members {
		member := &members[i]
		running := member.vm.GetStatus() == vmRunning
		if running {
			ready++
		}
		if desired[member.template] <= 0 && !member.vm.GetDeletionProtection() {
			if outdated == nil || (outdated.vm.GetStatus() != vmRunning && running) {
				outdated = member
			}
		}
		desired[member.template]--
	}
	policy := manager.GetUpdatePolicy()
	defaultBudget := int32(1)
	if zones, err := distributionZones(scope, manager); err == nil {
		defaultBudget = int32(len(zones))
	}
	surge := replicaLimit(policy.GetMaxSurge(), target, defaultBudget, true)
	unavailable := replicaLimit(policy.GetMaxUnavailable(), target, defaultBudget, false)
	action := rollingStep(target, int32(len(members)), ready, surge, unavailable, outdated != nil, outdated != nil && outdated.vm.GetStatus() == vmRunning)
	switch action {
	case rolloutAdd:
		for _, link := range versionOrder {
			if desired[link] <= 0 {
				continue
			}
			template, err = s.templateLocked(project, scope, link)
			if err != nil {
				return err
			}
			next := proto.CloneOf(manager)
			next.TargetSize = proto.Int32(int32(len(members) + 1))
			next.Versions = nil
			next.InstanceTemplate = template.SelfLink
			plans, err := s.planManagedVMsLocked(db, project, scope, next, template, members)
			if err != nil {
				return err
			}
			_, err = runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
				plan := plans[0]
				return nil, s.writeInstanceLocked(tx, project, plan.scope, manager.GetSelfLink(), plan.template, plan.instance)
			})
			return err
		}
	case rolloutRemove:
		if err := s.stopVMContainerLocked(outdated.vm.GetSelfLink()); err != nil {
			return err
		}
		var disks []*computepb.Disk
		_, err := runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
			var err error
			disks, err = s.removeInstanceLocked(tx, project, outdated.scope, outdated.vm)
			return nil, err
		})
		if err == nil {
			delete(s.vm.serial, outdated.vm.GetSelfLink())
			for _, disk := range disks {
				s.removeVMVolume(disk)
			}
		}
		return err
	}
	return nil
}

func reachedVersion(manager *computepb.InstanceGroupManager, members []managedVM) bool {
	counts := make(map[string]int, len(manager.Versions))
	for i := 0; i < int(manager.GetTargetSize()); i++ {
		counts[managedTemplateLink(manager, i)]++
	}
	for _, member := range members {
		link := member.template
		for target := range counts {
			if target == link || (!strings.Contains(target, "/") && resourceName(link) == target) {
				counts[target]--
				break
			}
		}
	}
	for _, count := range counts {
		if count != 0 {
			return false
		}
	}
	return int(manager.GetTargetSize()) == len(members)
}
