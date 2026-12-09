package compute

import (
	"cloud.google.com/go/compute/apiv1/computepb"
	"context"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"math"
	"slices"
)

func (s *Service) registerLoadBalancing(r *rest.Handler) error {
	services := computepb.File_google_cloud_compute_v1_compute_proto.Services()

	if err := r.Register(services.ByName("TargetTcpProxies"), &lbTargetTcpProxies{s: s}); err != nil {
		return err
	}

	if err := r.Register(services.ByName("RegionTargetTcpProxies"), &lbRegionTargetTcpProxies{s: s}); err != nil {
		return err
	}

	if err := r.Register(services.ByName("TargetSslProxies"), &lbTargetSslProxies{s: s}); err != nil {
		return err
	}

	if err := r.Register(services.ByName("TargetGrpcProxies"), &lbTargetGrpcProxies{s: s}); err != nil {
		return err
	}

	if err := r.Register(services.ByName("TargetPools"), &lbTargetPools{s: s}); err != nil {
		return err
	}

	if err := r.Register(services.ByName("GlobalNetworkEndpointGroups"), &lbGlobalNetworkEndpointGroups{s: s}); err != nil {
		return err
	}

	if err := r.Register(services.ByName("SecurityPolicies"), &lbSecurityPolicies{s: s}); err != nil {
		return err
	}

	if err := r.Register(services.ByName("RegionSecurityPolicies"), &lbRegionSecurityPolicies{s: s}); err != nil {
		return err
	}

	return nil
}

type lbTargetTcpProxies struct {
	computepb.UnimplementedTargetTcpProxiesServer
	s *Service
}

func (x *lbTargetTcpProxies) Delete(_ context.Context, r *computepb.DeleteTargetTcpProxyRequest) (*computepb.Operation, error) {
	return x.s.tcpProxies.delete(r.GetProject(), "", r.GetTargetTcpProxy())
}

func (x *lbTargetTcpProxies) Get(_ context.Context, r *computepb.GetTargetTcpProxyRequest) (*computepb.TargetTcpProxy, error) {
	return x.s.tcpProxies.get(r.GetProject(), "", r.GetTargetTcpProxy())
}

func (x *lbTargetTcpProxies) Insert(_ context.Context, r *computepb.InsertTargetTcpProxyRequest) (*computepb.Operation, error) {
	return x.s.tcpProxies.insert(r.GetProject(), "", r.GetTargetTcpProxyResource())
}

func (x *lbTargetTcpProxies) List(_ context.Context, r *computepb.ListTargetTcpProxiesRequest) (*computepb.TargetTcpProxyList, error) {
	items, err := x.s.tcpProxies.list(r.GetProject(), "")
	return &computepb.TargetTcpProxyList{Kind: proto.String("compute#targetTcpProxyList"), Items: items}, err
}

func (x *lbTargetTcpProxies) SetBackendService(_ context.Context, r *computepb.SetBackendServiceTargetTcpProxyRequest) (*computepb.Operation, error) {
	return x.s.tcpProxies.change(r.GetProject(), "", r.GetTargetTcpProxy(), "setBackendService", func(p *computepb.TargetTcpProxy) error {
		p.Service = proto.String(r.GetTargetTcpProxiesSetBackendServiceRequestResource().GetService())
		return nil
	})
}

func (x *lbTargetTcpProxies) SetProxyHeader(_ context.Context, r *computepb.SetProxyHeaderTargetTcpProxyRequest) (*computepb.Operation, error) {
	return x.s.tcpProxies.change(r.GetProject(), "", r.GetTargetTcpProxy(), "setProxyHeader", func(p *computepb.TargetTcpProxy) error {
		p.ProxyHeader = proto.String(r.GetTargetTcpProxiesSetProxyHeaderRequestResource().GetProxyHeader())
		return nil
	})
}

type lbRegionTargetTcpProxies struct {
	computepb.UnimplementedRegionTargetTcpProxiesServer
	s *Service
}

func (x *lbRegionTargetTcpProxies) Delete(_ context.Context, r *computepb.DeleteRegionTargetTcpProxyRequest) (*computepb.Operation, error) {
	return x.s.tcpProxies.delete(r.GetProject(), r.GetRegion(), r.GetTargetTcpProxy())
}

func (x *lbRegionTargetTcpProxies) Get(_ context.Context, r *computepb.GetRegionTargetTcpProxyRequest) (*computepb.TargetTcpProxy, error) {
	return x.s.tcpProxies.get(r.GetProject(), r.GetRegion(), r.GetTargetTcpProxy())
}

func (x *lbRegionTargetTcpProxies) Insert(_ context.Context, r *computepb.InsertRegionTargetTcpProxyRequest) (*computepb.Operation, error) {
	return x.s.tcpProxies.insert(r.GetProject(), r.GetRegion(), r.GetTargetTcpProxyResource())
}

func (x *lbRegionTargetTcpProxies) List(_ context.Context, r *computepb.ListRegionTargetTcpProxiesRequest) (*computepb.TargetTcpProxyList, error) {
	items, err := x.s.tcpProxies.list(r.GetProject(), r.GetRegion())
	return &computepb.TargetTcpProxyList{Kind: proto.String("compute#targetTcpProxyList"), Items: items}, err
}

type lbTargetSslProxies struct {
	computepb.UnimplementedTargetSslProxiesServer
	s *Service
}

func (x *lbTargetSslProxies) Delete(_ context.Context, r *computepb.DeleteTargetSslProxyRequest) (*computepb.Operation, error) {
	return x.s.sslProxies.delete(r.GetProject(), "", r.GetTargetSslProxy())
}

func (x *lbTargetSslProxies) Get(_ context.Context, r *computepb.GetTargetSslProxyRequest) (*computepb.TargetSslProxy, error) {
	return x.s.sslProxies.get(r.GetProject(), "", r.GetTargetSslProxy())
}

func (x *lbTargetSslProxies) Insert(_ context.Context, r *computepb.InsertTargetSslProxyRequest) (*computepb.Operation, error) {
	return x.s.sslProxies.insert(r.GetProject(), "", r.GetTargetSslProxyResource())
}

func (x *lbTargetSslProxies) List(_ context.Context, r *computepb.ListTargetSslProxiesRequest) (*computepb.TargetSslProxyList, error) {
	items, err := x.s.sslProxies.list(r.GetProject(), "")
	return &computepb.TargetSslProxyList{Kind: proto.String("compute#targetSslProxyList"), Items: items}, err
}

func (x *lbTargetSslProxies) SetBackendService(_ context.Context, r *computepb.SetBackendServiceTargetSslProxyRequest) (*computepb.Operation, error) {
	return x.s.sslProxies.change(r.GetProject(), "", r.GetTargetSslProxy(), "setBackendService", func(p *computepb.TargetSslProxy) error {
		p.Service = proto.String(r.GetTargetSslProxiesSetBackendServiceRequestResource().GetService())
		return nil
	})
}

func (x *lbTargetSslProxies) SetCertificateMap(_ context.Context, r *computepb.SetCertificateMapTargetSslProxyRequest) (*computepb.Operation, error) {
	return x.s.sslProxies.change(r.GetProject(), "", r.GetTargetSslProxy(), "setCertificateMap", func(p *computepb.TargetSslProxy) error {
		p.CertificateMap = proto.String(r.GetTargetSslProxiesSetCertificateMapRequestResource().GetCertificateMap())
		return nil
	})
}

func (x *lbTargetSslProxies) SetProxyHeader(_ context.Context, r *computepb.SetProxyHeaderTargetSslProxyRequest) (*computepb.Operation, error) {
	return x.s.sslProxies.change(r.GetProject(), "", r.GetTargetSslProxy(), "setProxyHeader", func(p *computepb.TargetSslProxy) error {
		p.ProxyHeader = proto.String(r.GetTargetSslProxiesSetProxyHeaderRequestResource().GetProxyHeader())
		return nil
	})
}

func (x *lbTargetSslProxies) SetSslCertificates(_ context.Context, r *computepb.SetSslCertificatesTargetSslProxyRequest) (*computepb.Operation, error) {
	return x.s.sslProxies.change(r.GetProject(), "", r.GetTargetSslProxy(), "setSslCertificates", func(p *computepb.TargetSslProxy) error {
		p.SslCertificates = r.GetTargetSslProxiesSetSslCertificatesRequestResource().GetSslCertificates()
		return nil
	})
}

func (x *lbTargetSslProxies) SetSslPolicy(_ context.Context, r *computepb.SetSslPolicyTargetSslProxyRequest) (*computepb.Operation, error) {
	return x.s.sslProxies.change(r.GetProject(), "", r.GetTargetSslProxy(), "setSslPolicy", func(p *computepb.TargetSslProxy) error {
		p.SslPolicy = proto.String(r.GetSslPolicyReferenceResource().GetSslPolicy())
		return nil
	})
}

type lbTargetGrpcProxies struct {
	computepb.UnimplementedTargetGrpcProxiesServer
	s *Service
}

func (x *lbTargetGrpcProxies) Delete(_ context.Context, r *computepb.DeleteTargetGrpcProxyRequest) (*computepb.Operation, error) {
	return x.s.grpcProxies.delete(r.GetProject(), "", r.GetTargetGrpcProxy())
}

func (x *lbTargetGrpcProxies) Get(_ context.Context, r *computepb.GetTargetGrpcProxyRequest) (*computepb.TargetGrpcProxy, error) {
	return x.s.grpcProxies.get(r.GetProject(), "", r.GetTargetGrpcProxy())
}

func (x *lbTargetGrpcProxies) Insert(_ context.Context, r *computepb.InsertTargetGrpcProxyRequest) (*computepb.Operation, error) {
	return x.s.grpcProxies.insert(r.GetProject(), "", r.GetTargetGrpcProxyResource())
}

func (x *lbTargetGrpcProxies) List(_ context.Context, r *computepb.ListTargetGrpcProxiesRequest) (*computepb.TargetGrpcProxyList, error) {
	items, err := x.s.grpcProxies.list(r.GetProject(), "")
	return &computepb.TargetGrpcProxyList{Kind: proto.String("compute#targetGrpcProxyList"), Items: items}, err
}

func (x *lbTargetGrpcProxies) Patch(ctx context.Context, r *computepb.PatchTargetGrpcProxyRequest) (*computepb.Operation, error) {
	return x.s.grpcProxies.patch(ctx, r.GetProject(), "", r.GetTargetGrpcProxy(), r.GetTargetGrpcProxyResource())
}

type lbTargetPools struct {
	computepb.UnimplementedTargetPoolsServer
	s *Service
}

func (x *lbTargetPools) Delete(_ context.Context, r *computepb.DeleteTargetPoolRequest) (*computepb.Operation, error) {
	return x.s.targetPools.delete(r.GetProject(), r.GetRegion(), r.GetTargetPool())
}

func (x *lbTargetPools) Get(_ context.Context, r *computepb.GetTargetPoolRequest) (*computepb.TargetPool, error) {
	return x.s.targetPools.get(r.GetProject(), r.GetRegion(), r.GetTargetPool())
}

func (x *lbTargetPools) Insert(_ context.Context, r *computepb.InsertTargetPoolRequest) (*computepb.Operation, error) {
	return x.s.targetPools.insert(r.GetProject(), r.GetRegion(), r.GetTargetPoolResource())
}

func (x *lbTargetPools) List(_ context.Context, r *computepb.ListTargetPoolsRequest) (*computepb.TargetPoolList, error) {
	items, err := x.s.targetPools.list(r.GetProject(), r.GetRegion())
	return &computepb.TargetPoolList{Kind: proto.String("compute#targetPoolList"), Items: items}, err
}

type lbGlobalNetworkEndpointGroups struct {
	computepb.UnimplementedGlobalNetworkEndpointGroupsServer
	s *Service
}

func (x *lbGlobalNetworkEndpointGroups) AttachNetworkEndpoints(_ context.Context, r *computepb.AttachNetworkEndpointsGlobalNetworkEndpointGroupRequest) (*computepb.Operation, error) {
	return x.s.changeEndpoints(r.GetProject(), scopeOf(""), r.GetNetworkEndpointGroup(), r.GetGlobalNetworkEndpointGroupsAttachEndpointsRequestResource().GetNetworkEndpoints(), true)
}

func (x *lbGlobalNetworkEndpointGroups) Delete(_ context.Context, r *computepb.DeleteGlobalNetworkEndpointGroupRequest) (*computepb.Operation, error) {
	return x.s.negs.delete(r.GetProject(), "", r.GetNetworkEndpointGroup())
}

func (x *lbGlobalNetworkEndpointGroups) DetachNetworkEndpoints(_ context.Context, r *computepb.DetachNetworkEndpointsGlobalNetworkEndpointGroupRequest) (*computepb.Operation, error) {
	return x.s.changeEndpoints(r.GetProject(), scopeOf(""), r.GetNetworkEndpointGroup(), r.GetGlobalNetworkEndpointGroupsDetachEndpointsRequestResource().GetNetworkEndpoints(), false)
}

func (x *lbGlobalNetworkEndpointGroups) Get(_ context.Context, r *computepb.GetGlobalNetworkEndpointGroupRequest) (*computepb.NetworkEndpointGroup, error) {
	return x.s.negs.get(r.GetProject(), "", r.GetNetworkEndpointGroup())
}

func (x *lbGlobalNetworkEndpointGroups) Insert(_ context.Context, r *computepb.InsertGlobalNetworkEndpointGroupRequest) (*computepb.Operation, error) {
	return x.s.negs.insert(r.GetProject(), "", r.GetNetworkEndpointGroupResource())
}

func (x *lbGlobalNetworkEndpointGroups) List(_ context.Context, r *computepb.ListGlobalNetworkEndpointGroupsRequest) (*computepb.NetworkEndpointGroupList, error) {
	items, err := x.s.negs.list(r.GetProject(), "")
	return &computepb.NetworkEndpointGroupList{Kind: proto.String("compute#networkEndpointGroupList"), Items: items}, err
}

func (x *lbGlobalNetworkEndpointGroups) ListNetworkEndpoints(_ context.Context, r *computepb.ListNetworkEndpointsGlobalNetworkEndpointGroupsRequest) (*computepb.NetworkEndpointGroupsListNetworkEndpoints, error) {
	return x.s.listLBEndpoints(ref{r.GetProject(), scopeOf(""), "networkEndpointGroups", r.GetNetworkEndpointGroup()})
}

func (x *regionNEGs) AttachNetworkEndpoints(_ context.Context, r *computepb.AttachNetworkEndpointsRegionNetworkEndpointGroupRequest) (*computepb.Operation, error) {
	return x.s.changeEndpoints(r.GetProject(), scopeOf(r.GetRegion()), r.GetNetworkEndpointGroup(), r.GetRegionNetworkEndpointGroupsAttachEndpointsRequestResource().GetNetworkEndpoints(), true)
}

func (x *regionNEGs) DetachNetworkEndpoints(_ context.Context, r *computepb.DetachNetworkEndpointsRegionNetworkEndpointGroupRequest) (*computepb.Operation, error) {
	return x.s.changeEndpoints(r.GetProject(), scopeOf(r.GetRegion()), r.GetNetworkEndpointGroup(), r.GetRegionNetworkEndpointGroupsDetachEndpointsRequestResource().GetNetworkEndpoints(), false)
}

func (x *regionNEGs) ListNetworkEndpoints(_ context.Context, r *computepb.ListNetworkEndpointsRegionNetworkEndpointGroupsRequest) (*computepb.NetworkEndpointGroupsListNetworkEndpoints, error) {
	return x.s.listLBEndpoints(ref{r.GetProject(), scopeOf(r.GetRegion()), "networkEndpointGroups", r.GetNetworkEndpointGroup()})
}

type lbSecurityPolicies struct {
	computepb.UnimplementedSecurityPoliciesServer
	s *Service
}

func (x *lbSecurityPolicies) Delete(_ context.Context, r *computepb.DeleteSecurityPolicyRequest) (*computepb.Operation, error) {
	return x.s.securityPolicies.delete(r.GetProject(), "", r.GetSecurityPolicy())
}

func (x *lbSecurityPolicies) Get(_ context.Context, r *computepb.GetSecurityPolicyRequest) (*computepb.SecurityPolicy, error) {
	return x.s.securityPolicies.get(r.GetProject(), "", r.GetSecurityPolicy())
}

func (x *lbSecurityPolicies) Insert(_ context.Context, r *computepb.InsertSecurityPolicyRequest) (*computepb.Operation, error) {
	return x.s.securityPolicies.insert(r.GetProject(), "", r.GetSecurityPolicyResource())
}

func (x *lbSecurityPolicies) List(_ context.Context, r *computepb.ListSecurityPoliciesRequest) (*computepb.SecurityPolicyList, error) {
	items, err := x.s.securityPolicies.list(r.GetProject(), "")
	return &computepb.SecurityPolicyList{Kind: proto.String("compute#securityPolicyList"), Items: items}, err
}

func (x *lbSecurityPolicies) Patch(ctx context.Context, r *computepb.PatchSecurityPolicyRequest) (*computepb.Operation, error) {
	return x.s.securityPolicies.patch(ctx, r.GetProject(), "", r.GetSecurityPolicy(), r.GetSecurityPolicyResource())
}

type lbRegionSecurityPolicies struct {
	computepb.UnimplementedRegionSecurityPoliciesServer
	s *Service
}

func (x *lbRegionSecurityPolicies) Delete(_ context.Context, r *computepb.DeleteRegionSecurityPolicyRequest) (*computepb.Operation, error) {
	return x.s.securityPolicies.delete(r.GetProject(), r.GetRegion(), r.GetSecurityPolicy())
}

func (x *lbRegionSecurityPolicies) Get(_ context.Context, r *computepb.GetRegionSecurityPolicyRequest) (*computepb.SecurityPolicy, error) {
	return x.s.securityPolicies.get(r.GetProject(), r.GetRegion(), r.GetSecurityPolicy())
}

func (x *lbRegionSecurityPolicies) Insert(_ context.Context, r *computepb.InsertRegionSecurityPolicyRequest) (*computepb.Operation, error) {
	return x.s.securityPolicies.insert(r.GetProject(), r.GetRegion(), r.GetSecurityPolicyResource())
}

func (x *lbRegionSecurityPolicies) List(_ context.Context, r *computepb.ListRegionSecurityPoliciesRequest) (*computepb.SecurityPolicyList, error) {
	items, err := x.s.securityPolicies.list(r.GetProject(), r.GetRegion())
	return &computepb.SecurityPolicyList{Kind: proto.String("compute#securityPolicyList"), Items: items}, err
}

func (x *lbRegionSecurityPolicies) Patch(ctx context.Context, r *computepb.PatchRegionSecurityPolicyRequest) (*computepb.Operation, error) {
	return x.s.securityPolicies.patch(ctx, r.GetProject(), r.GetRegion(), r.GetSecurityPolicy(), r.GetSecurityPolicyResource())
}

func (s *Service) armorRuleEdit(project, region, name, action string, priority int32, rule *computepb.SecurityPolicyRule) (*computepb.Operation, error) {
	return s.securityPolicies.change(project, region, name, action, func(p *computepb.SecurityPolicy) error {
		i := slices.IndexFunc(p.Rules, func(r *computepb.SecurityPolicyRule) bool { return r.GetPriority() == priority })
		if action == "addRule" {
			if i >= 0 {
				return status.Error(codes.AlreadyExists, "A rule already exists at that priority.")
			}
			p.Rules = append(p.Rules, rule)
			return nil
		}
		if i < 0 {
			return status.Error(codes.NotFound, "No rule exists at that priority.")
		}
		if action == "removeRule" {
			if priority == math.MaxInt32 {
				return status.Error(codes.InvalidArgument, "The default rule cannot be removed.")
			}
			p.Rules = slices.Delete(p.Rules, i, i+1)
		} else {
			mergePatch(p.Rules[i].ProtoReflect(), rule.ProtoReflect())
		}
		return nil
	})
}

func (s *Service) getArmorRule(project, region, name string, priority int32) (*computepb.SecurityPolicyRule, error) {
	p, err := s.securityPolicies.get(project, region, name)
	if err != nil {
		return nil, err
	}
	for _, rule := range p.Rules {
		if rule.GetPriority() == priority {
			return rule, nil
		}
	}
	return nil, status.Error(codes.NotFound, "No rule exists at that priority.")
}

func (x *lbSecurityPolicies) AddRule(_ context.Context, r *computepb.AddRuleSecurityPolicyRequest) (*computepb.Operation, error) {
	return x.s.armorRuleEdit(r.GetProject(), "", r.GetSecurityPolicy(), "addRule", r.GetSecurityPolicyRuleResource().GetPriority(), r.GetSecurityPolicyRuleResource())
}
func (x *lbSecurityPolicies) GetRule(_ context.Context, r *computepb.GetRuleSecurityPolicyRequest) (*computepb.SecurityPolicyRule, error) {
	return x.s.getArmorRule(r.GetProject(), "", r.GetSecurityPolicy(), r.GetPriority())
}
func (x *lbSecurityPolicies) PatchRule(_ context.Context, r *computepb.PatchRuleSecurityPolicyRequest) (*computepb.Operation, error) {
	return x.s.armorRuleEdit(r.GetProject(), "", r.GetSecurityPolicy(), "patchRule", r.GetPriority(), r.GetSecurityPolicyRuleResource())
}
func (x *lbSecurityPolicies) RemoveRule(_ context.Context, r *computepb.RemoveRuleSecurityPolicyRequest) (*computepb.Operation, error) {
	return x.s.armorRuleEdit(r.GetProject(), "", r.GetSecurityPolicy(), "removeRule", r.GetPriority(), nil)
}
func (x *lbRegionSecurityPolicies) AddRule(_ context.Context, r *computepb.AddRuleRegionSecurityPolicyRequest) (*computepb.Operation, error) {
	return x.s.armorRuleEdit(r.GetProject(), r.GetRegion(), r.GetSecurityPolicy(), "addRule", r.GetSecurityPolicyRuleResource().GetPriority(), r.GetSecurityPolicyRuleResource())
}
func (x *lbRegionSecurityPolicies) GetRule(_ context.Context, r *computepb.GetRuleRegionSecurityPolicyRequest) (*computepb.SecurityPolicyRule, error) {
	return x.s.getArmorRule(r.GetProject(), r.GetRegion(), r.GetSecurityPolicy(), r.GetPriority())
}
func (x *lbRegionSecurityPolicies) PatchRule(_ context.Context, r *computepb.PatchRuleRegionSecurityPolicyRequest) (*computepb.Operation, error) {
	return x.s.armorRuleEdit(r.GetProject(), r.GetRegion(), r.GetSecurityPolicy(), "patchRule", r.GetPriority(), r.GetSecurityPolicyRuleResource())
}
func (x *lbRegionSecurityPolicies) RemoveRule(_ context.Context, r *computepb.RemoveRuleRegionSecurityPolicyRequest) (*computepb.Operation, error) {
	return x.s.armorRuleEdit(r.GetProject(), r.GetRegion(), r.GetSecurityPolicy(), "removeRule", r.GetPriority(), nil)
}
func (x *backendServices) SetSecurityPolicy(_ context.Context, r *computepb.SetSecurityPolicyBackendServiceRequest) (*computepb.Operation, error) {
	return x.s.backends.change(r.GetProject(), "", r.GetBackendService(), "setSecurityPolicy", func(p *computepb.BackendService) error {
		p.SecurityPolicy = proto.String(r.GetSecurityPolicyReferenceResource().GetSecurityPolicy())
		return nil
	})
}
func (x *backendServices) SetEdgeSecurityPolicy(_ context.Context, r *computepb.SetEdgeSecurityPolicyBackendServiceRequest) (*computepb.Operation, error) {
	return x.s.backends.change(r.GetProject(), "", r.GetBackendService(), "setEdgeSecurityPolicy", func(p *computepb.BackendService) error {
		p.EdgeSecurityPolicy = proto.String(r.GetSecurityPolicyReferenceResource().GetSecurityPolicy())
		return nil
	})
}
func (x *regionBackendServices) SetSecurityPolicy(_ context.Context, r *computepb.SetSecurityPolicyRegionBackendServiceRequest) (*computepb.Operation, error) {
	return x.s.backends.change(r.GetProject(), r.GetRegion(), r.GetBackendService(), "setSecurityPolicy", func(p *computepb.BackendService) error {
		p.SecurityPolicy = proto.String(r.GetSecurityPolicyReferenceResource().GetSecurityPolicy())
		return nil
	})
}
func (x *backendBuckets) SetEdgeSecurityPolicy(_ context.Context, r *computepb.SetEdgeSecurityPolicyBackendBucketRequest) (*computepb.Operation, error) {
	return x.s.buckets.change(r.GetProject(), "", r.GetBackendBucket(), "setEdgeSecurityPolicy", func(p *computepb.BackendBucket) error {
		p.EdgeSecurityPolicy = proto.String(r.GetSecurityPolicyReferenceResource().GetSecurityPolicy())
		return nil
	})
}

func (x *lbSecurityPolicies) SetLabels(_ context.Context, r *computepb.SetLabelsSecurityPolicyRequest) (*computepb.Operation, error) {
	return x.s.setArmorLabels(r.GetProject(), "", r.GetResource(), r.GetGlobalSetLabelsRequestResource().GetLabels(), r.GetGlobalSetLabelsRequestResource().GetLabelFingerprint())
}

func (x *lbRegionSecurityPolicies) SetLabels(_ context.Context, r *computepb.SetLabelsRegionSecurityPolicyRequest) (*computepb.Operation, error) {
	return x.s.setArmorLabels(r.GetProject(), r.GetRegion(), r.GetResource(), r.GetRegionSetLabelsRequestResource().GetLabels(), r.GetRegionSetLabelsRequestResource().GetLabelFingerprint())
}

func (s *Service) setArmorLabels(project, region, name string, labels map[string]string, previous string) (*computepb.Operation, error) {
	return s.securityPolicies.change(project, region, name, "setLabels", func(p *computepb.SecurityPolicy) error {
		if previous != "" && previous != p.GetLabelFingerprint() {
			return status.Error(codes.FailedPrecondition, "The security policy label fingerprint is stale.")
		}
		p.Labels = labels
		return nil
	})
}

func (s *Service) changePoolMembers(project, region, name, action string, links []string, health, add bool) (*computepb.Operation, error) {
	return s.targetPools.change(project, region, name, action, func(pool *computepb.TargetPool) error {
		members := &pool.Instances
		if health {
			members = &pool.HealthChecks
		}
		for _, value := range links {
			link := canonical(project, value)
			if add && !slices.Contains(*members, link) {
				*members = append(*members, link)
			} else if !add {
				*members = slices.DeleteFunc(*members, func(member string) bool { return member == link })
			}
		}
		return nil
	})
}

func (x *lbTargetPools) AddInstance(_ context.Context, r *computepb.AddInstanceTargetPoolRequest) (*computepb.Operation, error) {
	var links []string
	for _, item := range r.GetTargetPoolsAddInstanceRequestResource().GetInstances() {
		links = append(links, item.GetInstance())
	}
	return x.s.changePoolMembers(r.GetProject(), r.GetRegion(), r.GetTargetPool(), "addInstance", links, false, true)
}

func (x *lbTargetPools) RemoveInstance(_ context.Context, r *computepb.RemoveInstanceTargetPoolRequest) (*computepb.Operation, error) {
	var links []string
	for _, item := range r.GetTargetPoolsRemoveInstanceRequestResource().GetInstances() {
		links = append(links, item.GetInstance())
	}
	return x.s.changePoolMembers(r.GetProject(), r.GetRegion(), r.GetTargetPool(), "removeInstance", links, false, false)
}

func (x *lbTargetPools) AddHealthCheck(_ context.Context, r *computepb.AddHealthCheckTargetPoolRequest) (*computepb.Operation, error) {
	var links []string
	for _, item := range r.GetTargetPoolsAddHealthCheckRequestResource().GetHealthChecks() {
		links = append(links, item.GetHealthCheck())
	}
	return x.s.changePoolMembers(r.GetProject(), r.GetRegion(), r.GetTargetPool(), "addHealthCheck", links, true, true)
}

func (x *lbTargetPools) RemoveHealthCheck(_ context.Context, r *computepb.RemoveHealthCheckTargetPoolRequest) (*computepb.Operation, error) {
	var links []string
	for _, item := range r.GetTargetPoolsRemoveHealthCheckRequestResource().GetHealthChecks() {
		links = append(links, item.GetHealthCheck())
	}
	return x.s.changePoolMembers(r.GetProject(), r.GetRegion(), r.GetTargetPool(), "removeHealthCheck", links, true, false)
}

func (x *lbTargetPools) SetBackup(_ context.Context, r *computepb.SetBackupTargetPoolRequest) (*computepb.Operation, error) {
	return x.s.targetPools.change(r.GetProject(), r.GetRegion(), r.GetTargetPool(), "setBackup", func(p *computepb.TargetPool) error {
		p.BackupPool = r.GetTargetReferenceResource().Target
		p.FailoverRatio = r.FailoverRatio
		return nil
	})
}

func (x *lbTargetPools) GetHealth(ctx context.Context, r *computepb.GetHealthTargetPoolRequest) (*computepb.TargetPoolInstanceHealth, error) {
	p, err := x.s.targetPools.get(r.GetProject(), r.GetRegion(), r.GetTargetPool())
	if err != nil {
		return nil, err
	}
	instance := canonical(r.GetProject(), r.GetInstanceReferenceResource().GetInstance())
	if !slices.Contains(p.Instances, instance) {
		return nil, status.Error(codes.NotFound, "The instance is not in this target pool.")
	}
	b := poolBackend(p)
	state := "UNHEALTHY"
	for _, ep := range x.s.poolProbeEndpoints(ctx, p) {
		if ep.instance == instance && x.s.passthroughHealthy(b, ep, x.s.checksFor(b), ep.port) && ep.addr != "" {
			state = "HEALTHY"
			break
		}
	}
	return &computepb.TargetPoolInstanceHealth{Kind: proto.String("compute#targetPoolInstanceHealth"),
		HealthStatus: []*computepb.HealthStatus{{Instance: &instance, HealthState: &state}}}, nil
}
