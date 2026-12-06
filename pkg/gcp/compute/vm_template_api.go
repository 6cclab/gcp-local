package compute

import (
	"context"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

type templates struct {
	computepb.UnimplementedInstanceTemplatesServer
	s *Service
}

func (x templates) Insert(_ context.Context, r *computepb.InsertInstanceTemplateRequest) (*computepb.Operation, error) {
	return x.s.vm.templates.insert(r.GetProject(), "", r.GetInstanceTemplateResource())
}
func (x templates) Get(_ context.Context, r *computepb.GetInstanceTemplateRequest) (*computepb.InstanceTemplate, error) {
	return x.s.getTemplate(r.GetProject(), "global", r.GetInstanceTemplate())
}
func (x templates) List(_ context.Context, r *computepb.ListInstanceTemplatesRequest) (*computepb.InstanceTemplateList, error) {
	items, err := x.s.vm.templates.list(r.GetProject(), "")
	return &computepb.InstanceTemplateList{Kind: proto.String("compute#instanceTemplateList"), Items: items}, err
}
func (x templates) Delete(_ context.Context, r *computepb.DeleteInstanceTemplateRequest) (*computepb.Operation, error) {
	return x.s.vm.templates.delete(r.GetProject(), "", r.GetInstanceTemplate())
}

type regionTemplates struct {
	computepb.UnimplementedRegionInstanceTemplatesServer
	s *Service
}

func (x regionTemplates) Insert(_ context.Context, r *computepb.InsertRegionInstanceTemplateRequest) (*computepb.Operation, error) {
	return x.s.vm.templates.insert(r.GetProject(), r.GetRegion(), r.GetInstanceTemplateResource())
}
func (x regionTemplates) Get(_ context.Context, r *computepb.GetRegionInstanceTemplateRequest) (*computepb.InstanceTemplate, error) {
	return x.s.getTemplate(r.GetProject(), scopeOf(r.GetRegion()), r.GetInstanceTemplate())
}
func (x regionTemplates) List(_ context.Context, r *computepb.ListRegionInstanceTemplatesRequest) (*computepb.InstanceTemplateList, error) {
	items, err := x.s.vm.templates.list(r.GetProject(), r.GetRegion())
	return &computepb.InstanceTemplateList{Kind: proto.String("compute#instanceTemplateList"), Items: items}, err
}
func (x regionTemplates) Delete(_ context.Context, r *computepb.DeleteRegionInstanceTemplateRequest) (*computepb.Operation, error) {
	return x.s.vm.templates.delete(r.GetProject(), r.GetRegion(), r.GetInstanceTemplate())
}

type autoscalers struct {
	computepb.UnimplementedAutoscalersServer
	s *Service
}

func (x autoscalers) Insert(_ context.Context, r *computepb.InsertAutoscalerRequest) (*computepb.Operation, error) {
	return x.s.vm.autoscalers.insert(r.GetProject(), zoneScope(r.GetZone()), r.GetAutoscalerResource())
}
func (x autoscalers) Get(_ context.Context, r *computepb.GetAutoscalerRequest) (*computepb.Autoscaler, error) {
	return x.s.vm.autoscalers.get(r.GetProject(), zoneScope(r.GetZone()), r.GetAutoscaler())
}
func (x autoscalers) List(_ context.Context, r *computepb.ListAutoscalersRequest) (*computepb.AutoscalerList, error) {
	items, err := x.s.vm.autoscalers.list(r.GetProject(), zoneScope(r.GetZone()))
	return &computepb.AutoscalerList{Kind: proto.String("compute#autoscalerList"), Items: items}, err
}
func (x autoscalers) Delete(_ context.Context, r *computepb.DeleteAutoscalerRequest) (*computepb.Operation, error) {
	return x.s.vm.autoscalers.delete(r.GetProject(), zoneScope(r.GetZone()), r.GetAutoscaler())
}
func (x autoscalers) Patch(ctx context.Context, r *computepb.PatchAutoscalerRequest) (*computepb.Operation, error) {
	return x.s.vm.autoscalers.patch(ctx, r.GetProject(), zoneScope(r.GetZone()), r.GetAutoscaler(), r.GetAutoscalerResource())
}
func (x autoscalers) Update(_ context.Context, r *computepb.UpdateAutoscalerRequest) (*computepb.Operation, error) {
	return x.s.vm.autoscalers.update(r.GetProject(), zoneScope(r.GetZone()), r.GetAutoscaler(), r.GetAutoscalerResource(), false)
}

type regionAutoscalers struct {
	computepb.UnimplementedRegionAutoscalersServer
	s *Service
}

func (x regionAutoscalers) Insert(_ context.Context, r *computepb.InsertRegionAutoscalerRequest) (*computepb.Operation, error) {
	return x.s.vm.autoscalers.insert(r.GetProject(), r.GetRegion(), r.GetAutoscalerResource())
}
func (x regionAutoscalers) Get(_ context.Context, r *computepb.GetRegionAutoscalerRequest) (*computepb.Autoscaler, error) {
	return x.s.vm.autoscalers.get(r.GetProject(), r.GetRegion(), r.GetAutoscaler())
}
func (x regionAutoscalers) List(_ context.Context, r *computepb.ListRegionAutoscalersRequest) (*computepb.RegionAutoscalerList, error) {
	items, err := x.s.vm.autoscalers.list(r.GetProject(), r.GetRegion())
	return &computepb.RegionAutoscalerList{Kind: proto.String("compute#autoscalerList"), Items: items}, err
}
func (x regionAutoscalers) Delete(_ context.Context, r *computepb.DeleteRegionAutoscalerRequest) (*computepb.Operation, error) {
	return x.s.vm.autoscalers.delete(r.GetProject(), r.GetRegion(), r.GetAutoscaler())
}
func (x regionAutoscalers) Patch(ctx context.Context, r *computepb.PatchRegionAutoscalerRequest) (*computepb.Operation, error) {
	return x.s.vm.autoscalers.patch(ctx, r.GetProject(), r.GetRegion(), r.GetAutoscaler(), r.GetAutoscalerResource())
}
func (x regionAutoscalers) Update(_ context.Context, r *computepb.UpdateRegionAutoscalerRequest) (*computepb.Operation, error) {
	return x.s.vm.autoscalers.update(r.GetProject(), r.GetRegion(), r.GetAutoscaler(), r.GetAutoscalerResource(), false)
}
