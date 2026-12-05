package compute

import (
	"context"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

type managers struct {
	computepb.UnimplementedInstanceGroupManagersServer
	s *Service
}

func (x managers) Insert(_ context.Context, r *computepb.InsertInstanceGroupManagerRequest) (*computepb.Operation, error) {
	return x.s.insertManager(r.GetProject(), zoneScope(r.GetZone()), r.GetInstanceGroupManagerResource())
}
func (x managers) Get(_ context.Context, r *computepb.GetInstanceGroupManagerRequest) (*computepb.InstanceGroupManager, error) {
	return x.s.getManager(r.GetProject(), zoneScope(r.GetZone()), r.GetInstanceGroupManager())
}
func (x managers) List(_ context.Context, r *computepb.ListInstanceGroupManagersRequest) (*computepb.InstanceGroupManagerList, error) {
	items, err := x.s.listManagers(r.GetProject(), zoneScope(r.GetZone()))
	return &computepb.InstanceGroupManagerList{Kind: proto.String("compute#instanceGroupManagerList"), Items: items}, err
}
func (x managers) Delete(_ context.Context, r *computepb.DeleteInstanceGroupManagerRequest) (*computepb.Operation, error) {
	return x.s.deleteManager(r.GetProject(), zoneScope(r.GetZone()), r.GetInstanceGroupManager())
}
func (x managers) Patch(_ context.Context, r *computepb.PatchInstanceGroupManagerRequest) (*computepb.Operation, error) {
	return x.s.changeManager(r.GetProject(), zoneScope(r.GetZone()), r.GetInstanceGroupManager(), "patch", r.GetInstanceGroupManagerResource())
}
func (x managers) Resize(_ context.Context, r *computepb.ResizeInstanceGroupManagerRequest) (*computepb.Operation, error) {
	return x.s.changeManager(r.GetProject(), zoneScope(r.GetZone()), r.GetInstanceGroupManager(), "resize", &computepb.InstanceGroupManager{TargetSize: proto.Int32(r.GetSize())})
}
func (x managers) SetInstanceTemplate(_ context.Context, r *computepb.SetInstanceTemplateInstanceGroupManagerRequest) (*computepb.Operation, error) {
	return x.s.changeManager(r.GetProject(), zoneScope(r.GetZone()), r.GetInstanceGroupManager(), "setInstanceTemplate", &computepb.InstanceGroupManager{InstanceTemplate: proto.String(r.GetInstanceGroupManagersSetInstanceTemplateRequestResource().GetInstanceTemplate())})
}
func (x managers) ListManagedInstances(_ context.Context, r *computepb.ListManagedInstancesInstanceGroupManagersRequest) (*computepb.InstanceGroupManagersListManagedInstancesResponse, error) {
	items, err := x.s.listManagedVMs(r.GetProject(), zoneScope(r.GetZone()), r.GetInstanceGroupManager())
	return &computepb.InstanceGroupManagersListManagedInstancesResponse{ManagedInstances: items}, err
}

type instanceGroups struct {
	computepb.UnimplementedInstanceGroupsServer
	s *Service
}

func (x instanceGroups) Insert(_ context.Context, r *computepb.InsertInstanceGroupRequest) (*computepb.Operation, error) {
	return x.s.vm.groups.insert(r.GetProject(), zoneScope(r.GetZone()), r.GetInstanceGroupResource())
}
func (x instanceGroups) Delete(_ context.Context, r *computepb.DeleteInstanceGroupRequest) (*computepb.Operation, error) {
	return x.s.deleteGroup(r.GetProject(), zoneScope(r.GetZone()), r.GetInstanceGroup())
}
func (x instanceGroups) AddInstances(_ context.Context, r *computepb.AddInstancesInstanceGroupRequest) (*computepb.Operation, error) {
	var links []string
	for _, instance := range r.GetInstanceGroupsAddInstancesRequestResource().GetInstances() {
		links = append(links, instance.GetInstance())
	}
	return x.s.changeGroupMembers(r.GetProject(), zoneScope(r.GetZone()), r.GetInstanceGroup(), links, true)
}
func (x instanceGroups) RemoveInstances(_ context.Context, r *computepb.RemoveInstancesInstanceGroupRequest) (*computepb.Operation, error) {
	var links []string
	for _, instance := range r.GetInstanceGroupsRemoveInstancesRequestResource().GetInstances() {
		links = append(links, instance.GetInstance())
	}
	return x.s.changeGroupMembers(r.GetProject(), zoneScope(r.GetZone()), r.GetInstanceGroup(), links, false)
}
func (x instanceGroups) Get(_ context.Context, r *computepb.GetInstanceGroupRequest) (*computepb.InstanceGroup, error) {
	group, _, err := x.s.instanceGroup(r.GetProject(), zoneScope(r.GetZone()), r.GetInstanceGroup())
	return group, err
}
func (x instanceGroups) List(_ context.Context, r *computepb.ListInstanceGroupsRequest) (*computepb.InstanceGroupList, error) {
	items, err := x.s.listGroups(r.GetProject(), zoneScope(r.GetZone()))
	return &computepb.InstanceGroupList{Kind: proto.String("compute#instanceGroupList"), Items: items}, err
}
func (x instanceGroups) SetNamedPorts(_ context.Context, r *computepb.SetNamedPortsInstanceGroupRequest) (*computepb.Operation, error) {
	body := r.GetInstanceGroupsSetNamedPortsRequestResource()
	return x.s.setGroupPorts(r.GetProject(), zoneScope(r.GetZone()), r.GetInstanceGroup(), body.GetFingerprint(), body.GetNamedPorts())
}
func (x instanceGroups) ListInstances(_ context.Context, r *computepb.ListInstancesInstanceGroupsRequest) (*computepb.InstanceGroupsListInstances, error) {
	group, members, err := x.s.instanceGroup(r.GetProject(), zoneScope(r.GetZone()), r.GetInstanceGroup())
	if err != nil {
		return nil, err
	}
	return &computepb.InstanceGroupsListInstances{
		Kind:  proto.String("compute#instanceGroupsListInstances"),
		Items: groupInstances(members, group.NamedPorts, r.GetInstanceGroupsListInstancesRequestResource().GetInstanceState()),
	}, nil
}

type regionManagers struct {
	computepb.UnimplementedRegionInstanceGroupManagersServer
	s *Service
}

func (x regionManagers) Insert(_ context.Context, r *computepb.InsertRegionInstanceGroupManagerRequest) (*computepb.Operation, error) {
	return x.s.insertManager(r.GetProject(), scopeOf(r.GetRegion()), r.GetInstanceGroupManagerResource())
}
func (x regionManagers) Get(_ context.Context, r *computepb.GetRegionInstanceGroupManagerRequest) (*computepb.InstanceGroupManager, error) {
	return x.s.getManager(r.GetProject(), scopeOf(r.GetRegion()), r.GetInstanceGroupManager())
}
func (x regionManagers) List(_ context.Context, r *computepb.ListRegionInstanceGroupManagersRequest) (*computepb.RegionInstanceGroupManagerList, error) {
	items, err := x.s.listManagers(r.GetProject(), scopeOf(r.GetRegion()))
	return &computepb.RegionInstanceGroupManagerList{Kind: proto.String("compute#instanceGroupManagerList"), Items: items}, err
}
func (x regionManagers) Delete(_ context.Context, r *computepb.DeleteRegionInstanceGroupManagerRequest) (*computepb.Operation, error) {
	return x.s.deleteManager(r.GetProject(), scopeOf(r.GetRegion()), r.GetInstanceGroupManager())
}
func (x regionManagers) Patch(_ context.Context, r *computepb.PatchRegionInstanceGroupManagerRequest) (*computepb.Operation, error) {
	return x.s.changeManager(r.GetProject(), scopeOf(r.GetRegion()), r.GetInstanceGroupManager(), "patch", r.GetInstanceGroupManagerResource())
}
func (x regionManagers) Resize(_ context.Context, r *computepb.ResizeRegionInstanceGroupManagerRequest) (*computepb.Operation, error) {
	return x.s.changeManager(r.GetProject(), scopeOf(r.GetRegion()), r.GetInstanceGroupManager(), "resize", &computepb.InstanceGroupManager{TargetSize: proto.Int32(r.GetSize())})
}
func (x regionManagers) SetInstanceTemplate(_ context.Context, r *computepb.SetInstanceTemplateRegionInstanceGroupManagerRequest) (*computepb.Operation, error) {
	return x.s.changeManager(r.GetProject(), scopeOf(r.GetRegion()), r.GetInstanceGroupManager(), "setInstanceTemplate", &computepb.InstanceGroupManager{InstanceTemplate: proto.String(r.GetRegionInstanceGroupManagersSetTemplateRequestResource().GetInstanceTemplate())})
}
func (x regionManagers) ListManagedInstances(_ context.Context, r *computepb.ListManagedInstancesRegionInstanceGroupManagersRequest) (*computepb.RegionInstanceGroupManagersListInstancesResponse, error) {
	items, err := x.s.listManagedVMs(r.GetProject(), scopeOf(r.GetRegion()), r.GetInstanceGroupManager())
	return &computepb.RegionInstanceGroupManagersListInstancesResponse{ManagedInstances: items}, err
}

type regionInstanceGroups struct {
	computepb.UnimplementedRegionInstanceGroupsServer
	s *Service
}

func (x regionInstanceGroups) Get(_ context.Context, r *computepb.GetRegionInstanceGroupRequest) (*computepb.InstanceGroup, error) {
	group, _, err := x.s.instanceGroup(r.GetProject(), scopeOf(r.GetRegion()), r.GetInstanceGroup())
	return group, err
}
func (x regionInstanceGroups) List(_ context.Context, r *computepb.ListRegionInstanceGroupsRequest) (*computepb.RegionInstanceGroupList, error) {
	items, err := x.s.listGroups(r.GetProject(), scopeOf(r.GetRegion()))
	return &computepb.RegionInstanceGroupList{Kind: proto.String("compute#instanceGroupList"), Items: items}, err
}
func (x regionInstanceGroups) SetNamedPorts(_ context.Context, r *computepb.SetNamedPortsRegionInstanceGroupRequest) (*computepb.Operation, error) {
	body := r.GetRegionInstanceGroupsSetNamedPortsRequestResource()
	return x.s.setGroupPorts(r.GetProject(), scopeOf(r.GetRegion()), r.GetInstanceGroup(), body.GetFingerprint(), body.GetNamedPorts())
}
func (x regionInstanceGroups) ListInstances(_ context.Context, r *computepb.ListInstancesRegionInstanceGroupsRequest) (*computepb.RegionInstanceGroupsListInstances, error) {
	group, members, err := x.s.instanceGroup(r.GetProject(), scopeOf(r.GetRegion()), r.GetInstanceGroup())
	if err != nil {
		return nil, err
	}
	return &computepb.RegionInstanceGroupsListInstances{
		Kind:  proto.String("compute#instanceGroupsListInstances"),
		Items: groupInstances(members, group.NamedPorts, r.GetRegionInstanceGroupsListInstancesRequestResource().GetInstanceState()),
	}, nil
}
