package compute

import (
	"context"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

type regionBackendServices struct {
	computepb.UnimplementedRegionBackendServicesServer
	s *Service
}

func (x *regionBackendServices) Insert(_ context.Context, r *computepb.InsertRegionBackendServiceRequest) (*computepb.Operation, error) {
	return x.s.backends.insert(r.GetProject(), r.GetRegion(), r.GetBackendServiceResource())
}

func (x *regionBackendServices) Get(_ context.Context, r *computepb.GetRegionBackendServiceRequest) (*computepb.BackendService, error) {
	return x.s.backends.get(r.GetProject(), r.GetRegion(), r.GetBackendService())
}

func (x *regionBackendServices) List(_ context.Context, r *computepb.ListRegionBackendServicesRequest) (*computepb.BackendServiceList, error) {
	items, err := x.s.backends.list(r.GetProject(), r.GetRegion())
	return &computepb.BackendServiceList{Kind: proto.String("compute#backendServiceList"), Items: items}, err
}

func (x *regionBackendServices) Delete(_ context.Context, r *computepb.DeleteRegionBackendServiceRequest) (*computepb.Operation, error) {
	return x.s.backends.delete(r.GetProject(), r.GetRegion(), r.GetBackendService())
}

func (x *regionBackendServices) Update(_ context.Context, r *computepb.UpdateRegionBackendServiceRequest) (*computepb.Operation, error) {
	return x.s.backends.update(r.GetProject(), r.GetRegion(), r.GetBackendService(), r.GetBackendServiceResource(), false)
}

func (x *regionBackendServices) Patch(ctx context.Context, r *computepb.PatchRegionBackendServiceRequest) (*computepb.Operation, error) {
	return x.s.backends.patch(ctx, r.GetProject(), r.GetRegion(), r.GetBackendService(), r.GetBackendServiceResource())
}

type regionSSLCertificates struct {
	computepb.UnimplementedRegionSslCertificatesServer
	s *Service
}

func (x *regionSSLCertificates) Insert(_ context.Context, r *computepb.InsertRegionSslCertificateRequest) (*computepb.Operation, error) {
	return x.s.certs.insert(r.GetProject(), r.GetRegion(), r.GetSslCertificateResource())
}

func (x *regionSSLCertificates) Get(_ context.Context, r *computepb.GetRegionSslCertificateRequest) (*computepb.SslCertificate, error) {
	cert, err := x.s.certs.get(r.GetProject(), r.GetRegion(), r.GetSslCertificate())
	if err == nil {
		cert.PrivateKey = nil
	}
	return cert, err
}

func (x *regionSSLCertificates) List(_ context.Context, r *computepb.ListRegionSslCertificatesRequest) (*computepb.SslCertificateList, error) {
	items, err := x.s.certs.list(r.GetProject(), r.GetRegion())
	for _, cert := range items {
		cert.PrivateKey = nil
	}
	return &computepb.SslCertificateList{Kind: proto.String("compute#sslCertificateList"), Items: items}, err
}

func (x *regionSSLCertificates) Delete(_ context.Context, r *computepb.DeleteRegionSslCertificateRequest) (*computepb.Operation, error) {
	return x.s.certs.delete(r.GetProject(), r.GetRegion(), r.GetSslCertificate())
}

type regionURLMaps struct {
	computepb.UnimplementedRegionUrlMapsServer
	s *Service
}

func (x *regionURLMaps) Insert(_ context.Context, r *computepb.InsertRegionUrlMapRequest) (*computepb.Operation, error) {
	return x.s.urlMaps.insert(r.GetProject(), r.GetRegion(), r.GetUrlMapResource())
}

func (x *regionURLMaps) Get(_ context.Context, r *computepb.GetRegionUrlMapRequest) (*computepb.UrlMap, error) {
	return x.s.urlMaps.get(r.GetProject(), r.GetRegion(), r.GetUrlMap())
}

func (x *regionURLMaps) List(_ context.Context, r *computepb.ListRegionUrlMapsRequest) (*computepb.UrlMapList, error) {
	items, err := x.s.urlMaps.list(r.GetProject(), r.GetRegion())
	return &computepb.UrlMapList{Kind: proto.String("compute#urlMapList"), Items: items}, err
}

func (x *regionURLMaps) Delete(_ context.Context, r *computepb.DeleteRegionUrlMapRequest) (*computepb.Operation, error) {
	return x.s.urlMaps.delete(r.GetProject(), r.GetRegion(), r.GetUrlMap())
}

func (x *regionURLMaps) Update(_ context.Context, r *computepb.UpdateRegionUrlMapRequest) (*computepb.Operation, error) {
	return x.s.urlMaps.update(r.GetProject(), r.GetRegion(), r.GetUrlMap(), r.GetUrlMapResource(), false)
}

func (x *regionURLMaps) Patch(ctx context.Context, r *computepb.PatchRegionUrlMapRequest) (*computepb.Operation, error) {
	return x.s.urlMaps.patch(ctx, r.GetProject(), r.GetRegion(), r.GetUrlMap(), r.GetUrlMapResource())
}

type regionHTTPProxies struct {
	computepb.UnimplementedRegionTargetHttpProxiesServer
	s *Service
}

func (x *regionHTTPProxies) Insert(_ context.Context, r *computepb.InsertRegionTargetHttpProxyRequest) (*computepb.Operation, error) {
	return x.s.httpProxies.insert(r.GetProject(), r.GetRegion(), r.GetTargetHttpProxyResource())
}

func (x *regionHTTPProxies) Get(_ context.Context, r *computepb.GetRegionTargetHttpProxyRequest) (*computepb.TargetHttpProxy, error) {
	return x.s.httpProxies.get(r.GetProject(), r.GetRegion(), r.GetTargetHttpProxy())
}

func (x *regionHTTPProxies) List(_ context.Context, r *computepb.ListRegionTargetHttpProxiesRequest) (*computepb.TargetHttpProxyList, error) {
	items, err := x.s.httpProxies.list(r.GetProject(), r.GetRegion())
	return &computepb.TargetHttpProxyList{Kind: proto.String("compute#targetHttpProxyList"), Items: items}, err
}

func (x *regionHTTPProxies) Delete(_ context.Context, r *computepb.DeleteRegionTargetHttpProxyRequest) (*computepb.Operation, error) {
	return x.s.httpProxies.delete(r.GetProject(), r.GetRegion(), r.GetTargetHttpProxy())
}

func (x *regionHTTPProxies) SetUrlMap(_ context.Context, r *computepb.SetUrlMapRegionTargetHttpProxyRequest) (*computepb.Operation, error) {
	return x.s.httpProxies.change(r.GetProject(), r.GetRegion(), r.GetTargetHttpProxy(), "setUrlMap", func(p *computepb.TargetHttpProxy) error {
		p.UrlMap = proto.String(r.GetUrlMapReferenceResource().GetUrlMap())
		return nil
	})
}

type regionHTTPSProxies struct {
	computepb.UnimplementedRegionTargetHttpsProxiesServer
	s *Service
}

func (x *regionHTTPSProxies) Insert(_ context.Context, r *computepb.InsertRegionTargetHttpsProxyRequest) (*computepb.Operation, error) {
	return x.s.tlsProxies.insert(r.GetProject(), r.GetRegion(), r.GetTargetHttpsProxyResource())
}

func (x *regionHTTPSProxies) Get(_ context.Context, r *computepb.GetRegionTargetHttpsProxyRequest) (*computepb.TargetHttpsProxy, error) {
	return x.s.tlsProxies.get(r.GetProject(), r.GetRegion(), r.GetTargetHttpsProxy())
}

func (x *regionHTTPSProxies) List(_ context.Context, r *computepb.ListRegionTargetHttpsProxiesRequest) (*computepb.TargetHttpsProxyList, error) {
	items, err := x.s.tlsProxies.list(r.GetProject(), r.GetRegion())
	return &computepb.TargetHttpsProxyList{Kind: proto.String("compute#targetHttpsProxyList"), Items: items}, err
}

func (x *regionHTTPSProxies) Delete(_ context.Context, r *computepb.DeleteRegionTargetHttpsProxyRequest) (*computepb.Operation, error) {
	return x.s.tlsProxies.delete(r.GetProject(), r.GetRegion(), r.GetTargetHttpsProxy())
}

func (x *regionHTTPSProxies) Patch(ctx context.Context, r *computepb.PatchRegionTargetHttpsProxyRequest) (*computepb.Operation, error) {
	return x.s.tlsProxies.patch(ctx, r.GetProject(), r.GetRegion(), r.GetTargetHttpsProxy(), r.GetTargetHttpsProxyResource())
}

func (x *regionHTTPSProxies) SetUrlMap(_ context.Context, r *computepb.SetUrlMapRegionTargetHttpsProxyRequest) (*computepb.Operation, error) {
	return x.s.tlsProxies.change(r.GetProject(), r.GetRegion(), r.GetTargetHttpsProxy(), "setUrlMap", func(p *computepb.TargetHttpsProxy) error {
		p.UrlMap = proto.String(r.GetUrlMapReferenceResource().GetUrlMap())
		return nil
	})
}

func (x *regionHTTPSProxies) SetSslCertificates(_ context.Context, r *computepb.SetSslCertificatesRegionTargetHttpsProxyRequest) (*computepb.Operation, error) {
	return x.s.tlsProxies.change(r.GetProject(), r.GetRegion(), r.GetTargetHttpsProxy(), "setSslCertificates", func(p *computepb.TargetHttpsProxy) error {
		p.SslCertificates = r.GetRegionTargetHttpsProxiesSetSslCertificatesRequestResource().GetSslCertificates()
		return nil
	})
}

func (x *regionBackendServices) GetHealth(ctx context.Context, r *computepb.GetHealthRegionBackendServiceRequest) (*computepb.BackendServiceGroupHealth, error) {
	return x.s.backendHealth(ctx, r.GetProject(), r.GetRegion(), r.GetBackendService(), r.GetResourceGroupReferenceResource().GetGroup())
}

type regionalRules struct {
	computepb.UnimplementedForwardingRulesServer
	s *Service
}

func (x *regionalRules) Insert(_ context.Context, r *computepb.InsertForwardingRuleRequest) (*computepb.Operation, error) {
	return x.s.insertRule(r.GetProject(), r.GetRegion(), r.GetForwardingRuleResource())
}
func (x *regionalRules) Get(_ context.Context, r *computepb.GetForwardingRuleRequest) (*computepb.ForwardingRule, error) {
	return x.s.getForwardingRule(r.GetProject(), r.GetRegion(), r.GetForwardingRule())
}
func (x *regionalRules) List(_ context.Context, r *computepb.ListForwardingRulesRequest) (*computepb.ForwardingRuleList, error) {
	items, err := x.s.rules.list(r.GetProject(), r.GetRegion())
	if err == nil {
		err = x.s.refreshPSCStatuses(r.GetProject(), items)
	}
	return &computepb.ForwardingRuleList{Kind: proto.String("compute#forwardingRuleList"), Items: items}, err
}
func (x *regionalRules) Delete(_ context.Context, r *computepb.DeleteForwardingRuleRequest) (*computepb.Operation, error) {
	return x.s.deleteRule(r.GetProject(), r.GetRegion(), r.GetForwardingRule())
}
func (x *regionalRules) Patch(ctx context.Context, r *computepb.PatchForwardingRuleRequest) (*computepb.Operation, error) {
	return x.s.rules.patch(ctx, r.GetProject(), r.GetRegion(), r.GetForwardingRule(), r.GetForwardingRuleResource())
}
func (x *regionalRules) SetTarget(_ context.Context, r *computepb.SetTargetForwardingRuleRequest) (*computepb.Operation, error) {
	return x.s.setRuleTarget(r.GetProject(), r.GetRegion(), r.GetForwardingRule(), r.GetTargetReferenceResource().GetTarget())
}
func (x *regionalRules) SetLabels(_ context.Context, r *computepb.SetLabelsForwardingRuleRequest) (*computepb.Operation, error) {
	return x.s.setRuleLabels(r.GetProject(), r.GetRegion(), r.GetResource(), r.GetRegionSetLabelsRequestResource().GetLabels())
}
