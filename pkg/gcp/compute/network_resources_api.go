package compute

import (
	"context"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

type networkVpnGateways struct {
	computepb.UnimplementedVpnGatewaysServer
	resources collection[*computepb.VpnGateway]
}

func (x *networkVpnGateways) Delete(_ context.Context, r *computepb.DeleteVpnGatewayRequest) (*computepb.Operation, error) {
	return x.resources.delete(r.GetProject(), r.GetRegion(), r.GetVpnGateway())
}

func (x *networkVpnGateways) Get(_ context.Context, r *computepb.GetVpnGatewayRequest) (*computepb.VpnGateway, error) {
	return x.resources.get(r.GetProject(), r.GetRegion(), r.GetVpnGateway())
}

func (x *networkVpnGateways) Insert(_ context.Context, r *computepb.InsertVpnGatewayRequest) (*computepb.Operation, error) {
	return x.resources.insert(r.GetProject(), r.GetRegion(), r.GetVpnGatewayResource())
}

func (x *networkVpnGateways) List(_ context.Context, r *computepb.ListVpnGatewaysRequest) (*computepb.VpnGatewayList, error) {
	items, err := x.resources.list(r.GetProject(), r.GetRegion())
	return &computepb.VpnGatewayList{Kind: proto.String("compute#vpnGatewayList"), Items: items}, err
}

type networkTargetVpnGateways struct {
	computepb.UnimplementedTargetVpnGatewaysServer
	resources collection[*computepb.TargetVpnGateway]
}

func (x *networkTargetVpnGateways) Delete(_ context.Context, r *computepb.DeleteTargetVpnGatewayRequest) (*computepb.Operation, error) {
	return x.resources.delete(r.GetProject(), r.GetRegion(), r.GetTargetVpnGateway())
}

func (x *networkTargetVpnGateways) Get(_ context.Context, r *computepb.GetTargetVpnGatewayRequest) (*computepb.TargetVpnGateway, error) {
	return x.resources.get(r.GetProject(), r.GetRegion(), r.GetTargetVpnGateway())
}

func (x *networkTargetVpnGateways) Insert(_ context.Context, r *computepb.InsertTargetVpnGatewayRequest) (*computepb.Operation, error) {
	return x.resources.insert(r.GetProject(), r.GetRegion(), r.GetTargetVpnGatewayResource())
}

func (x *networkTargetVpnGateways) List(_ context.Context, r *computepb.ListTargetVpnGatewaysRequest) (*computepb.TargetVpnGatewayList, error) {
	items, err := x.resources.list(r.GetProject(), r.GetRegion())
	return &computepb.TargetVpnGatewayList{Kind: proto.String("compute#targetVpnGatewayList"), Items: items}, err
}

type networkExternalVpnGateways struct {
	computepb.UnimplementedExternalVpnGatewaysServer
	resources collection[*computepb.ExternalVpnGateway]
}

func (x *networkExternalVpnGateways) Delete(_ context.Context, r *computepb.DeleteExternalVpnGatewayRequest) (*computepb.Operation, error) {
	return x.resources.delete(r.GetProject(), "", r.GetExternalVpnGateway())
}

func (x *networkExternalVpnGateways) Get(_ context.Context, r *computepb.GetExternalVpnGatewayRequest) (*computepb.ExternalVpnGateway, error) {
	return x.resources.get(r.GetProject(), "", r.GetExternalVpnGateway())
}

func (x *networkExternalVpnGateways) Insert(_ context.Context, r *computepb.InsertExternalVpnGatewayRequest) (*computepb.Operation, error) {
	return x.resources.insert(r.GetProject(), "", r.GetExternalVpnGatewayResource())
}

func (x *networkExternalVpnGateways) List(_ context.Context, r *computepb.ListExternalVpnGatewaysRequest) (*computepb.ExternalVpnGatewayList, error) {
	items, err := x.resources.list(r.GetProject(), "")
	return &computepb.ExternalVpnGatewayList{Kind: proto.String("compute#externalVpnGatewayList"), Items: items}, err
}

type networkVpnTunnels struct {
	computepb.UnimplementedVpnTunnelsServer
	resources collection[*computepb.VpnTunnel]
}

func (x *networkVpnTunnels) Delete(_ context.Context, r *computepb.DeleteVpnTunnelRequest) (*computepb.Operation, error) {
	return x.resources.delete(r.GetProject(), r.GetRegion(), r.GetVpnTunnel())
}

func (x *networkVpnTunnels) Get(_ context.Context, r *computepb.GetVpnTunnelRequest) (*computepb.VpnTunnel, error) {
	return x.resources.s.getVpnTunnel(r.GetProject(), r.GetRegion(), r.GetVpnTunnel())
}

func (x *networkVpnTunnels) Insert(_ context.Context, r *computepb.InsertVpnTunnelRequest) (*computepb.Operation, error) {
	return x.resources.insert(r.GetProject(), r.GetRegion(), r.GetVpnTunnelResource())
}

func (x *networkVpnTunnels) List(_ context.Context, r *computepb.ListVpnTunnelsRequest) (*computepb.VpnTunnelList, error) {
	items, err := x.resources.s.listVpnTunnels(r.GetProject(), r.GetRegion())
	return &computepb.VpnTunnelList{Kind: proto.String("compute#vpnTunnelList"), Items: items}, err
}

type networkInterconnects struct {
	computepb.UnimplementedInterconnectsServer
	resources collection[*computepb.Interconnect]
}

func (x *networkInterconnects) Delete(_ context.Context, r *computepb.DeleteInterconnectRequest) (*computepb.Operation, error) {
	return x.resources.delete(r.GetProject(), "", r.GetInterconnect())
}

func (x *networkInterconnects) Get(_ context.Context, r *computepb.GetInterconnectRequest) (*computepb.Interconnect, error) {
	return x.resources.get(r.GetProject(), "", r.GetInterconnect())
}

func (x *networkInterconnects) Insert(_ context.Context, r *computepb.InsertInterconnectRequest) (*computepb.Operation, error) {
	return x.resources.insert(r.GetProject(), "", r.GetInterconnectResource())
}

func (x *networkInterconnects) List(_ context.Context, r *computepb.ListInterconnectsRequest) (*computepb.InterconnectList, error) {
	items, err := x.resources.list(r.GetProject(), "")
	return &computepb.InterconnectList{Kind: proto.String("compute#interconnectList"), Items: items}, err
}

func (x *networkInterconnects) Patch(ctx context.Context, r *computepb.PatchInterconnectRequest) (*computepb.Operation, error) {
	return x.resources.patch(ctx, r.GetProject(), "", r.GetInterconnect(), r.GetInterconnectResource())
}

type networkInterconnectAttachments struct {
	computepb.UnimplementedInterconnectAttachmentsServer
	resources collection[*computepb.InterconnectAttachment]
}

func (x *networkInterconnectAttachments) Delete(_ context.Context, r *computepb.DeleteInterconnectAttachmentRequest) (*computepb.Operation, error) {
	return x.resources.delete(r.GetProject(), r.GetRegion(), r.GetInterconnectAttachment())
}

func (x *networkInterconnectAttachments) Get(_ context.Context, r *computepb.GetInterconnectAttachmentRequest) (*computepb.InterconnectAttachment, error) {
	return x.resources.get(r.GetProject(), r.GetRegion(), r.GetInterconnectAttachment())
}

func (x *networkInterconnectAttachments) Insert(_ context.Context, r *computepb.InsertInterconnectAttachmentRequest) (*computepb.Operation, error) {
	return x.resources.insert(r.GetProject(), r.GetRegion(), r.GetInterconnectAttachmentResource())
}

func (x *networkInterconnectAttachments) List(_ context.Context, r *computepb.ListInterconnectAttachmentsRequest) (*computepb.InterconnectAttachmentList, error) {
	items, err := x.resources.list(r.GetProject(), r.GetRegion())
	return &computepb.InterconnectAttachmentList{Kind: proto.String("compute#interconnectAttachmentList"), Items: items}, err
}

func (x *networkInterconnectAttachments) Patch(ctx context.Context, r *computepb.PatchInterconnectAttachmentRequest) (*computepb.Operation, error) {
	return x.resources.patch(ctx, r.GetProject(), r.GetRegion(), r.GetInterconnectAttachment(), r.GetInterconnectAttachmentResource())
}

type networkServiceAttachments struct {
	computepb.UnimplementedServiceAttachmentsServer
	resources collection[*computepb.ServiceAttachment]
}

func (x *networkServiceAttachments) Delete(_ context.Context, r *computepb.DeleteServiceAttachmentRequest) (*computepb.Operation, error) {
	return x.resources.delete(r.GetProject(), r.GetRegion(), r.GetServiceAttachment())
}

func (x *networkServiceAttachments) Get(_ context.Context, r *computepb.GetServiceAttachmentRequest) (*computepb.ServiceAttachment, error) {
	attachment, err := x.resources.get(r.GetProject(), r.GetRegion(), r.GetServiceAttachment())
	if err != nil {
		return nil, err
	}
	return attachment, x.resources.s.serviceAttachmentEndpoints(attachment)
}

func (x *networkServiceAttachments) Insert(_ context.Context, r *computepb.InsertServiceAttachmentRequest) (*computepb.Operation, error) {
	return x.resources.insert(r.GetProject(), r.GetRegion(), r.GetServiceAttachmentResource())
}

func (x *networkServiceAttachments) List(_ context.Context, r *computepb.ListServiceAttachmentsRequest) (*computepb.ServiceAttachmentList, error) {
	items, err := x.resources.list(r.GetProject(), r.GetRegion())
	if err != nil {
		return nil, err
	}
	for _, attachment := range items {
		if err := x.resources.s.serviceAttachmentEndpoints(attachment); err != nil {
			return nil, err
		}
	}
	return &computepb.ServiceAttachmentList{Kind: proto.String("compute#serviceAttachmentList"), Items: items}, nil
}

func (x *networkServiceAttachments) Patch(ctx context.Context, r *computepb.PatchServiceAttachmentRequest) (*computepb.Operation, error) {
	return x.resources.patch(ctx, r.GetProject(), r.GetRegion(), r.GetServiceAttachment(), r.GetServiceAttachmentResource())
}

type networkNetworkFirewallPolicies struct {
	computepb.UnimplementedNetworkFirewallPoliciesServer
	resources collection[*computepb.FirewallPolicy]
}

func (x *networkNetworkFirewallPolicies) Delete(_ context.Context, r *computepb.DeleteNetworkFirewallPolicyRequest) (*computepb.Operation, error) {
	return x.resources.delete(r.GetProject(), "", r.GetFirewallPolicy())
}

func (x *networkNetworkFirewallPolicies) Get(_ context.Context, r *computepb.GetNetworkFirewallPolicyRequest) (*computepb.FirewallPolicy, error) {
	return x.resources.get(r.GetProject(), "", r.GetFirewallPolicy())
}

func (x *networkNetworkFirewallPolicies) Insert(_ context.Context, r *computepb.InsertNetworkFirewallPolicyRequest) (*computepb.Operation, error) {
	return x.resources.insert(r.GetProject(), "", r.GetFirewallPolicyResource())
}

func (x *networkNetworkFirewallPolicies) List(_ context.Context, r *computepb.ListNetworkFirewallPoliciesRequest) (*computepb.FirewallPolicyList, error) {
	items, err := x.resources.list(r.GetProject(), "")
	return &computepb.FirewallPolicyList{Kind: proto.String("compute#networkFirewallPolicyList"), Items: items}, err
}

func (x *networkNetworkFirewallPolicies) Patch(ctx context.Context, r *computepb.PatchNetworkFirewallPolicyRequest) (*computepb.Operation, error) {
	return x.resources.patch(ctx, r.GetProject(), "", r.GetFirewallPolicy(), r.GetFirewallPolicyResource())
}

type networkRegionNetworkFirewallPolicies struct {
	computepb.UnimplementedRegionNetworkFirewallPoliciesServer
	resources collection[*computepb.FirewallPolicy]
}

func (x *networkRegionNetworkFirewallPolicies) Delete(_ context.Context, r *computepb.DeleteRegionNetworkFirewallPolicyRequest) (*computepb.Operation, error) {
	return x.resources.delete(r.GetProject(), r.GetRegion(), r.GetFirewallPolicy())
}

func (x *networkRegionNetworkFirewallPolicies) Get(_ context.Context, r *computepb.GetRegionNetworkFirewallPolicyRequest) (*computepb.FirewallPolicy, error) {
	return x.resources.get(r.GetProject(), r.GetRegion(), r.GetFirewallPolicy())
}

func (x *networkRegionNetworkFirewallPolicies) Insert(_ context.Context, r *computepb.InsertRegionNetworkFirewallPolicyRequest) (*computepb.Operation, error) {
	return x.resources.insert(r.GetProject(), r.GetRegion(), r.GetFirewallPolicyResource())
}

func (x *networkRegionNetworkFirewallPolicies) List(_ context.Context, r *computepb.ListRegionNetworkFirewallPoliciesRequest) (*computepb.FirewallPolicyList, error) {
	items, err := x.resources.list(r.GetProject(), r.GetRegion())
	return &computepb.FirewallPolicyList{Kind: proto.String("compute#networkFirewallPolicyList"), Items: items}, err
}

func (x *networkRegionNetworkFirewallPolicies) Patch(ctx context.Context, r *computepb.PatchRegionNetworkFirewallPolicyRequest) (*computepb.Operation, error) {
	return x.resources.patch(ctx, r.GetProject(), r.GetRegion(), r.GetFirewallPolicy(), r.GetFirewallPolicyResource())
}

func (s *Service) registerNetworking(h *rest.Handler) error {
	descriptors := computepb.File_google_cloud_compute_v1_compute_proto.Services()
	for name, handler := range map[protoreflect.Name]any{
		"VpnGateways":                   &networkVpnGateways{resources: collection[*computepb.VpnGateway]{s, "vpnGateways", "compute#vpnGateway", "VpnGateway", func() *computepb.VpnGateway { return &computepb.VpnGateway{} }, s.prepareVpnGatewayLocked}},
		"TargetVpnGateways":             &networkTargetVpnGateways{resources: collection[*computepb.TargetVpnGateway]{s, "targetVpnGateways", "compute#targetVpnGateway", "TargetVpnGateway", func() *computepb.TargetVpnGateway { return &computepb.TargetVpnGateway{} }, s.prepareTargetVpnGatewayLocked}},
		"ExternalVpnGateways":           &networkExternalVpnGateways{resources: collection[*computepb.ExternalVpnGateway]{s, "externalVpnGateways", "compute#externalVpnGateway", "ExternalVpnGateway", func() *computepb.ExternalVpnGateway { return &computepb.ExternalVpnGateway{} }, s.prepareExternalVpnGatewayLocked}},
		"VpnTunnels":                    &networkVpnTunnels{resources: collection[*computepb.VpnTunnel]{s, "vpnTunnels", "compute#vpnTunnel", "VpnTunnel", func() *computepb.VpnTunnel { return &computepb.VpnTunnel{} }, s.prepareVpnTunnelLocked}},
		"Interconnects":                 &networkInterconnects{resources: collection[*computepb.Interconnect]{s, "interconnects", "compute#interconnect", "Interconnect", func() *computepb.Interconnect { return &computepb.Interconnect{} }, s.prepareInterconnectLocked}},
		"InterconnectAttachments":       &networkInterconnectAttachments{resources: collection[*computepb.InterconnectAttachment]{s, "interconnectAttachments", "compute#interconnectAttachment", "InterconnectAttachment", func() *computepb.InterconnectAttachment { return &computepb.InterconnectAttachment{} }, s.prepareInterconnectAttachmentLocked}},
		"ServiceAttachments":            &networkServiceAttachments{resources: collection[*computepb.ServiceAttachment]{s, "serviceAttachments", "compute#serviceAttachment", "ServiceAttachment", func() *computepb.ServiceAttachment { return &computepb.ServiceAttachment{} }, s.prepareServiceAttachmentLocked}},
		"NetworkFirewallPolicies":       &networkNetworkFirewallPolicies{resources: collection[*computepb.FirewallPolicy]{s, "firewallPolicies", "compute#networkFirewallPolicy", "FirewallPolicy", func() *computepb.FirewallPolicy { return &computepb.FirewallPolicy{} }, s.prepareFirewallPolicyLocked}},
		"RegionNetworkFirewallPolicies": &networkRegionNetworkFirewallPolicies{resources: collection[*computepb.FirewallPolicy]{s, "firewallPolicies", "compute#networkFirewallPolicy", "FirewallPolicy", func() *computepb.FirewallPolicy { return &computepb.FirewallPolicy{} }, s.prepareFirewallPolicyLocked}},
		"FirewallPolicies":              &hierarchicalPolicies{s: s},
		"GlobalOrganizationOperations":  &firewallOrganizationOperations{s: s},
		"InterconnectLocations":         &interconnectLocations{},
	} {
		if err := h.Register(descriptors.ByName(name), handler); err != nil {
			return err
		}
	}
	return nil
}

func (x *networkNetworkFirewallPolicies) AddRule(ctx context.Context, r *computepb.AddRuleNetworkFirewallPolicyRequest) (*computepb.Operation, error) {
	return changePolicyRule(ctx, x.resources, r.GetProject(), "", r.GetFirewallPolicy(), "addRule", r.GetFirewallPolicyRuleResource().GetPriority(), r.GetFirewallPolicyRuleResource())
}

func (x *networkNetworkFirewallPolicies) PatchRule(ctx context.Context, r *computepb.PatchRuleNetworkFirewallPolicyRequest) (*computepb.Operation, error) {
	return changePolicyRule(ctx, x.resources, r.GetProject(), "", r.GetFirewallPolicy(), "patchRule", r.GetPriority(), r.GetFirewallPolicyRuleResource())
}

func (x *networkNetworkFirewallPolicies) RemoveRule(ctx context.Context, r *computepb.RemoveRuleNetworkFirewallPolicyRequest) (*computepb.Operation, error) {
	return changePolicyRule(ctx, x.resources, r.GetProject(), "", r.GetFirewallPolicy(), "removeRule", r.GetPriority(), nil)
}

func (x *networkNetworkFirewallPolicies) GetRule(_ context.Context, r *computepb.GetRuleNetworkFirewallPolicyRequest) (*computepb.FirewallPolicyRule, error) {
	return getPolicyRule(x.resources, r.GetProject(), "", r.GetFirewallPolicy(), r.GetPriority())
}

func (x *networkNetworkFirewallPolicies) AddAssociation(_ context.Context, r *computepb.AddAssociationNetworkFirewallPolicyRequest) (*computepb.Operation, error) {
	return addPolicyAssociation(x.resources, r.GetProject(), "", r.GetFirewallPolicy(), r.GetFirewallPolicyAssociationResource(), r.GetReplaceExistingAssociation())
}

func (x *networkNetworkFirewallPolicies) GetAssociation(_ context.Context, r *computepb.GetAssociationNetworkFirewallPolicyRequest) (*computepb.FirewallPolicyAssociation, error) {
	return getPolicyAssociation(x.resources, r.GetProject(), "", r.GetFirewallPolicy(), r.GetName())
}

func (x *networkNetworkFirewallPolicies) RemoveAssociation(_ context.Context, r *computepb.RemoveAssociationNetworkFirewallPolicyRequest) (*computepb.Operation, error) {
	return removePolicyAssociation(x.resources, r.GetProject(), "", r.GetFirewallPolicy(), r.GetName())
}

func (x *networkRegionNetworkFirewallPolicies) AddRule(ctx context.Context, r *computepb.AddRuleRegionNetworkFirewallPolicyRequest) (*computepb.Operation, error) {
	return changePolicyRule(ctx, x.resources, r.GetProject(), r.GetRegion(), r.GetFirewallPolicy(), "addRule", r.GetFirewallPolicyRuleResource().GetPriority(), r.GetFirewallPolicyRuleResource())
}

func (x *networkRegionNetworkFirewallPolicies) PatchRule(ctx context.Context, r *computepb.PatchRuleRegionNetworkFirewallPolicyRequest) (*computepb.Operation, error) {
	return changePolicyRule(ctx, x.resources, r.GetProject(), r.GetRegion(), r.GetFirewallPolicy(), "patchRule", r.GetPriority(), r.GetFirewallPolicyRuleResource())
}

func (x *networkRegionNetworkFirewallPolicies) RemoveRule(ctx context.Context, r *computepb.RemoveRuleRegionNetworkFirewallPolicyRequest) (*computepb.Operation, error) {
	return changePolicyRule(ctx, x.resources, r.GetProject(), r.GetRegion(), r.GetFirewallPolicy(), "removeRule", r.GetPriority(), nil)
}

func (x *networkRegionNetworkFirewallPolicies) GetRule(_ context.Context, r *computepb.GetRuleRegionNetworkFirewallPolicyRequest) (*computepb.FirewallPolicyRule, error) {
	return getPolicyRule(x.resources, r.GetProject(), r.GetRegion(), r.GetFirewallPolicy(), r.GetPriority())
}

func (x *networkRegionNetworkFirewallPolicies) AddAssociation(_ context.Context, r *computepb.AddAssociationRegionNetworkFirewallPolicyRequest) (*computepb.Operation, error) {
	return addPolicyAssociation(x.resources, r.GetProject(), r.GetRegion(), r.GetFirewallPolicy(), r.GetFirewallPolicyAssociationResource(), r.GetReplaceExistingAssociation())
}

func (x *networkRegionNetworkFirewallPolicies) GetAssociation(_ context.Context, r *computepb.GetAssociationRegionNetworkFirewallPolicyRequest) (*computepb.FirewallPolicyAssociation, error) {
	return getPolicyAssociation(x.resources, r.GetProject(), r.GetRegion(), r.GetFirewallPolicy(), r.GetName())
}

func (x *networkRegionNetworkFirewallPolicies) RemoveAssociation(_ context.Context, r *computepb.RemoveAssociationRegionNetworkFirewallPolicyRequest) (*computepb.Operation, error) {
	return removePolicyAssociation(x.resources, r.GetProject(), r.GetRegion(), r.GetFirewallPolicy(), r.GetName())
}

func (x *hierarchicalPolicies) AddRule(ctx context.Context, r *computepb.AddRuleFirewallPolicyRequest) (*computepb.Operation, error) {
	return changePolicyRule(ctx, x.s.hierarchicalPolicies(), hierarchyFirewallStore, "", r.GetFirewallPolicy(), "addRule", r.GetFirewallPolicyRuleResource().GetPriority(), r.GetFirewallPolicyRuleResource())
}

func (x *hierarchicalPolicies) PatchRule(ctx context.Context, r *computepb.PatchRuleFirewallPolicyRequest) (*computepb.Operation, error) {
	return changePolicyRule(ctx, x.s.hierarchicalPolicies(), hierarchyFirewallStore, "", r.GetFirewallPolicy(), "patchRule", r.GetPriority(), r.GetFirewallPolicyRuleResource())
}

func (x *hierarchicalPolicies) RemoveRule(ctx context.Context, r *computepb.RemoveRuleFirewallPolicyRequest) (*computepb.Operation, error) {
	return changePolicyRule(ctx, x.s.hierarchicalPolicies(), hierarchyFirewallStore, "", r.GetFirewallPolicy(), "removeRule", r.GetPriority(), nil)
}

func (x *hierarchicalPolicies) GetRule(_ context.Context, r *computepb.GetRuleFirewallPolicyRequest) (*computepb.FirewallPolicyRule, error) {
	return getPolicyRule(x.s.hierarchicalPolicies(), hierarchyFirewallStore, "", r.GetFirewallPolicy(), r.GetPriority())
}
