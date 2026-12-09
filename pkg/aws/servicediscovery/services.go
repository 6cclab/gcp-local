package servicediscovery

import (
	"context"
	"regexp"
	"slices"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type DnsRecord struct {
	Type string
	TTL  int64
}

type DnsConfig struct {
	NamespaceId   string `json:",omitempty"`
	RoutingPolicy string `json:",omitempty"`
	DnsRecords    []DnsRecord
}

type HealthCheckConfig struct {
	Type             string
	ResourcePath     string `json:",omitempty"`
	FailureThreshold *int   `json:",omitempty"`
}

type HealthCheckCustomConfig struct {
	FailureThreshold *int `json:",omitempty"`
}

type serviceRec struct {
	ID               string
	Name             string
	NamespaceID      string
	Description      string
	CreatorRequestID string
	Type             string // HTTP or DNS_HTTP
	Created          time.Time
	DnsConfig        *DnsConfig
	HealthCheck      *HealthCheckConfig
	CustomHealth     *HealthCheckCustomConfig
	Tags             []Tag
	// Revision counts the changes to the service's instances and their
	// health, for DiscoverInstancesRevision.
	Revision   int64
	Attributes map[string]string
}

// checksHealth is whether the service has a health check of either kind,
// which is when DiscoverInstances filters on health.
func (r serviceRec) checksHealth() bool { return r.HealthCheck != nil || r.CustomHealth != nil }

type ServiceInfo struct {
	Id                      string
	Arn                     string
	ResourceOwner           string
	Name                    string
	NamespaceId             string
	Description             string `json:",omitempty"`
	InstanceCount           int
	DnsConfig               *DnsConfig `json:",omitempty"`
	Type                    string
	HealthCheckConfig       *HealthCheckConfig       `json:",omitempty"`
	HealthCheckCustomConfig *HealthCheckCustomConfig `json:",omitempty"`
	CreateDate              protocol.Time
	CreatorRequestId        string `json:",omitempty"`
	CreatedByAccount        string
}

type ServiceSummary struct {
	Id                      string
	Arn                     string
	ResourceOwner           string
	Name                    string
	Type                    string
	Description             string `json:",omitempty"`
	InstanceCount           int
	DnsConfig               *DnsConfig               `json:",omitempty"`
	HealthCheckConfig       *HealthCheckConfig       `json:",omitempty"`
	HealthCheckCustomConfig *HealthCheckCustomConfig `json:",omitempty"`
	CreateDate              protocol.Time
	CreatedByAccount        string
}

func (r serviceRec) wire(c protocol.Caller, instances int) ServiceInfo {
	return ServiceInfo{Id: r.ID, Arn: arnOf(c, kindService, r.ID), ResourceOwner: c.Account, Name: r.Name, NamespaceId: r.NamespaceID, Description: r.Description,
		InstanceCount: instances, DnsConfig: r.DnsConfig, Type: r.Type, HealthCheckConfig: r.HealthCheck, HealthCheckCustomConfig: r.CustomHealth,
		CreateDate: fmtTime(r.Created), CreatorRequestId: r.CreatorRequestID, CreatedByAccount: c.Account}
}

func (r serviceRec) summary(c protocol.Caller, instances int) ServiceSummary {
	return ServiceSummary{Id: r.ID, Arn: arnOf(c, kindService, r.ID), ResourceOwner: c.Account, Name: r.Name, Type: r.Type, Description: r.Description,
		InstanceCount: instances, DnsConfig: r.DnsConfig, HealthCheckConfig: r.HealthCheck, HealthCheckCustomConfig: r.CustomHealth,
		CreateDate: fmtTime(r.Created), CreatedByAccount: c.Account}
}

var serviceName = regexp.MustCompile(`^(?:[a-zA-Z0-9_][a-zA-Z0-9\-_]{0,61}[a-zA-Z0-9_]|[a-zA-Z0-9])(?:\.(?:[a-zA-Z0-9_][a-zA-Z0-9\-_]{0,61}[a-zA-Z0-9_]|[a-zA-Z0-9]))*$`)

// validateDNSConfig checks the DNS records a service asks for.
func validateDNSConfig(dns *DnsConfig, namespaceType string) error {
	if dns == nil || len(dns.DnsRecords) == 0 {
		return invalid("DnsConfig needs at least one DNS record.")
	}
	switch dns.RoutingPolicy {
	case "", "MULTIVALUE", "WEIGHTED":
	default:
		return invalid("RoutingPolicy must be MULTIVALUE or WEIGHTED.")
	}
	var types []string
	for _, r := range dns.DnsRecords {
		switch r.Type {
		case "A", "AAAA", "SRV", "CNAME":
		default:
			return invalid("%q isn't a DNS record type Cloud Map supports: use A, AAAA, SRV or CNAME.", r.Type)
		}
		if slices.Contains(types, r.Type) {
			return invalid("DnsConfig has the %s record type twice.", r.Type)
		}
		types = append(types, r.Type)
	}
	if slices.Contains(types, "CNAME") && len(types) > 1 {
		return invalid("A CNAME record can't be combined with other record types.")
	}
	if slices.Contains(types, "CNAME") && namespaceType != "DNS_PUBLIC" {
		return invalid("A CNAME record is only for services in a public DNS namespace.")
	}
	return nil
}

type CreateServiceInput struct {
	Name                    string
	NamespaceId             string
	CreatorRequestId        string
	Description             string
	DnsConfig               *DnsConfig
	HealthCheckConfig       *HealthCheckConfig
	HealthCheckCustomConfig *HealthCheckCustomConfig
	Tags                    []Tag
	Type                    string
}

type ServiceOutput struct{ Service ServiceInfo }

func validateHealthChecks(ns namespaceRec, check *HealthCheckConfig, custom *HealthCheckCustomConfig) error {
	if check != nil && custom != nil {
		return invalid("A service can have a HealthCheckConfig or a HealthCheckCustomConfig, not both.")
	}
	if check != nil {
		if ns.Type == "DNS_PRIVATE" {
			return invalid("HealthCheckConfig isn't supported for a private DNS namespace: use HealthCheckCustomConfig.")
		}
		switch check.Type {
		case "HTTP", "HTTPS", "TCP":
		default:
			return invalid("The health check type must be HTTP, HTTPS or TCP.")
		}
		if check.Type == "TCP" && check.ResourcePath != "" {
			return invalid("A TCP health check has no ResourcePath.")
		}
		if t := check.FailureThreshold; t != nil && (*t < 1 || *t > 10) {
			return invalid("FailureThreshold must be between 1 and 10.")
		}
	}
	if custom != nil {
		if t := custom.FailureThreshold; t != nil && (*t < 1 || *t > 10) {
			return invalid("FailureThreshold must be between 1 and 10.")
		}
	}
	return nil
}

func (s *Service) createService(ctx context.Context, in *CreateServiceInput) (*ServiceOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, c, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}
	if len(in.Name) > 127 || !serviceName.MatchString(in.Name) {
		return nil, invalid("The service name %q isn't valid.", in.Name)
	}
	nsRef := in.NamespaceId
	if in.DnsConfig != nil && in.DnsConfig.NamespaceId != "" {
		if nsRef != "" && idOf(c, kindNamespace, nsRef) != idOf(c, kindNamespace, in.DnsConfig.NamespaceId) {
			return nil, invalid("NamespaceId and DnsConfig.NamespaceId name different namespaces.")
		}
		nsRef = in.DnsConfig.NamespaceId
	}
	if nsRef == "" {
		return nil, invalid("NamespaceId is required.")
	}
	ns, err := s.loadNamespace(ctx, o, c, nsRef)
	if err != nil {
		return nil, err
	}
	if in.Type != "" && in.Type != "HTTP" {
		return nil, invalid("Type can only be HTTP.")
	}
	typ := "DNS_HTTP"
	switch {
	case ns.Type == "HTTP" || in.Type == "HTTP":
		if in.DnsConfig != nil {
			return nil, invalid("DnsConfig isn't supported here: a service in an HTTP namespace, or of type HTTP, has no DNS records.")
		}
		typ = "HTTP"
	default:
		if err := validateDNSConfig(in.DnsConfig, ns.Type); err != nil {
			return nil, err
		}
	}
	if err := validateHealthChecks(ns, in.HealthCheckConfig, in.HealthCheckCustomConfig); err != nil {
		return nil, err
	}
	if len(in.Tags) > maxTags {
		return nil, sderr("TooManyTagsException", "The request contains too many tags. A resource can have at most %d tags.", maxTags)
	}
	existing, err := list[serviceRec](ctx, o, kindService, ns.ID)
	if err != nil {
		return nil, err
	}
	for _, e := range existing {
		if e.Name == in.Name || in.CreatorRequestId != "" && e.CreatorRequestID == in.CreatorRequestId {
			err := sderr("ServiceAlreadyExists", "The service already exists.")
			err.Details = map[string]any{"CreatorRequestId": e.CreatorRequestID, "ServiceId": e.ID, "ServiceArn": arnOf(c, kindService, e.ID)}
			return nil, err
		}
	}
	r := serviceRec{ID: newID("srv-"), Name: in.Name, NamespaceID: ns.ID, Description: in.Description, CreatorRequestID: in.CreatorRequestId,
		Type: typ, Created: s.now(), HealthCheck: in.HealthCheckConfig, CustomHealth: in.HealthCheckCustomConfig, Tags: in.Tags}
	if in.DnsConfig != nil {
		dns := *in.DnsConfig
		if dns.RoutingPolicy == "" {
			dns.RoutingPolicy = "MULTIVALUE"
		}
		r.DnsConfig = &dns
	}
	// A Route 53 health check's failure threshold defaults to 1. A custom
	// one's is always 1: AWS no longer takes a value.
	one := 1
	if r.HealthCheck != nil && r.HealthCheck.FailureThreshold == nil {
		check := *r.HealthCheck
		check.FailureThreshold = &one
		r.HealthCheck = &check
	}
	if r.CustomHealth != nil {
		r.CustomHealth = &HealthCheckCustomConfig{FailureThreshold: &one}
	}
	if err := o.put(ctx, kindService, r.ID, ns.ID, r); err != nil {
		return nil, err
	}
	return &ServiceOutput{r.wire(c, 0)}, nil
}

func (s *Service) loadService(ctx context.Context, o objects, c protocol.Caller, ref string) (serviceRec, error) {
	var r serviceRec
	id := idOf(c, kindService, ref)
	if id == "" {
		return r, errServiceNotFound()
	}
	if err := o.get(ctx, kindService, id, &r); err != nil {
		if err == errMissing {
			return r, errServiceNotFound()
		}
		return r, err
	}
	return r, nil
}

func (s *Service) instanceCount(ctx context.Context, o objects, serviceID string) (int, error) {
	instances, err := list[instanceRec](ctx, o, kindInstance, serviceID)
	return len(instances), err
}

func (s *Service) getService(ctx context.Context, in *IDInput) (*ServiceOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, c, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}
	r, err := s.loadService(ctx, o, c, in.Id)
	if err != nil {
		return nil, err
	}
	count, err := s.instanceCount(ctx, o, r.ID)
	if err != nil {
		return nil, err
	}
	return &ServiceOutput{r.wire(c, count)}, nil
}

type ListServicesInput struct {
	NextToken  string
	MaxResults *int
	Filters    []filter
}
type ListServicesOutput struct {
	Services  []ServiceSummary
	NextToken string `json:",omitempty"`
}

func (s *Service) listServices(ctx context.Context, in *ListServicesInput) (*ListServicesOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, c, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}
	for _, f := range in.Filters {
		if err := checkFilter(f, "NAMESPACE_ID", "RESOURCE_OWNER"); err != nil {
			return nil, err
		}
	}
	all, err := list[serviceRec](ctx, o, kindService, "")
	if err != nil {
		return nil, err
	}
	var kept []serviceRec
	for _, r := range all {
		if serviceMatches(c, r, in.Filters) {
			kept = append(kept, r)
		}
	}
	page, next, err := paginate(kept, in.NextToken, in.MaxResults)
	if err != nil {
		return nil, err
	}
	out := &ListServicesOutput{NextToken: next}
	for _, r := range page {
		count, err := s.instanceCount(ctx, o, r.ID)
		if err != nil {
			return nil, err
		}
		out.Services = append(out.Services, r.summary(c, count))
	}
	return out, nil
}

// serviceMatches applies ListServices filters. NAMESPACE_ID takes IDs or
// ARNs, and every service here is the caller's own.
func serviceMatches(c protocol.Caller, r serviceRec, filters []filter) bool {
	for _, f := range filters {
		switch f.Name {
		case "NAMESPACE_ID":
			ids := filter{Name: f.Name, Condition: f.Condition}
			for _, v := range f.Values {
				ids.Values = append(ids.Values, idOf(c, kindNamespace, v))
			}
			if !ids.matches(r.NamespaceID) {
				return false
			}
		case "RESOURCE_OWNER":
			if !f.matches("SELF") {
				return false
			}
		}
	}
	return true
}

func (s *Service) deleteService(ctx context.Context, in *IDInput) (*struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, c, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}
	r, err := s.loadService(ctx, o, c, in.Id)
	if err != nil {
		return nil, err
	}
	count, err := s.instanceCount(ctx, o, r.ID)
	if err != nil {
		return nil, err
	}
	if count > 0 {
		return nil, sderr("ResourceInUse", "The service contains instances that must be deregistered before the service can be deleted.")
	}
	return nil, o.del(ctx, kindService, r.ID)
}

type ServiceChange struct {
	Description       *string
	DnsConfig         *struct{ DnsRecords []DnsRecord }
	HealthCheckConfig *HealthCheckConfig
}

type UpdateServiceInput struct {
	Id      string
	Service ServiceChange
}

func (s *Service) updateService(ctx context.Context, in *UpdateServiceInput) (*OperationOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, c, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}
	r, err := s.loadService(ctx, o, c, in.Id)
	if err != nil {
		return nil, err
	}
	var ns namespaceRec
	if err := o.get(ctx, kindNamespace, r.NamespaceID, &ns); err != nil {
		return nil, err
	}
	before := r
	if d := in.Service.Description; d != nil {
		r.Description = *d
	}
	if dns := in.Service.DnsConfig; dns != nil {
		if r.DnsConfig == nil {
			return nil, invalid("The service has no DnsConfig to change.")
		}
		merged := *r.DnsConfig
		merged.DnsRecords = dns.DnsRecords
		if err := validateDNSConfig(&merged, ns.Type); err != nil {
			return nil, err
		}
		r.DnsConfig = &merged
	}
	if check := in.Service.HealthCheckConfig; check != nil {
		if r.CustomHealth != nil {
			return nil, invalid("A service with a HealthCheckCustomConfig can't have a HealthCheckConfig.")
		}
		if err := validateHealthChecks(ns, check, nil); err != nil {
			return nil, err
		}
		r.HealthCheck = check
	}
	instances, err := list[instanceRec](ctx, o, kindInstance, r.ID)
	if err != nil {
		return nil, err
	}
	if err := s.syncDNS(ctx, ns, before, r, instances, instances); err != nil {
		return nil, err
	}
	op, err := s.operation(ctx, o, "UPDATE_SERVICE", map[string]string{"SERVICE": r.ID})
	if err != nil {
		return nil, err
	}
	return &OperationOutput{op}, o.put(ctx, kindService, r.ID, r.NamespaceID, r)
}

// Service attributes.

const maxServiceAttributes = 30

type serviceAttributesInput struct {
	ServiceId  string
	Attributes map[string]string
}
type ServiceAttributes struct {
	ServiceArn    string
	ResourceOwner string
	Attributes    map[string]string `json:",omitempty"`
}
type GetServiceAttributesInput struct{ ServiceId string }
type GetServiceAttributesOutput struct{ ServiceAttributes ServiceAttributes }
type DeleteServiceAttributesInput struct {
	ServiceId  string
	Attributes []string
}

func (s *Service) getServiceAttributes(ctx context.Context, in *GetServiceAttributesInput) (*GetServiceAttributesOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, c, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}
	r, err := s.loadService(ctx, o, c, in.ServiceId)
	if err != nil {
		return nil, err
	}
	return &GetServiceAttributesOutput{ServiceAttributes{ServiceArn: arnOf(c, kindService, r.ID), ResourceOwner: c.Account, Attributes: r.Attributes}}, nil
}

func (s *Service) updateServiceAttributes(ctx context.Context, in *serviceAttributesInput) (*struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, c, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}
	r, err := s.loadService(ctx, o, c, in.ServiceId)
	if err != nil {
		return nil, err
	}
	merged := map[string]string{}
	for k, v := range r.Attributes {
		merged[k] = v
	}
	for k, v := range in.Attributes {
		merged[k] = v
	}
	if len(merged) > maxServiceAttributes {
		return nil, sderr("ServiceAttributesLimitExceededException", "A service can have at most %d attributes.", maxServiceAttributes)
	}
	r.Attributes = merged
	return nil, o.put(ctx, kindService, r.ID, r.NamespaceID, r)
}

func (s *Service) deleteServiceAttributes(ctx context.Context, in *DeleteServiceAttributesInput) (*struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, c, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}
	r, err := s.loadService(ctx, o, c, in.ServiceId)
	if err != nil {
		return nil, err
	}
	for _, k := range in.Attributes {
		delete(r.Attributes, k)
	}
	return nil, o.put(ctx, kindService, r.ID, r.NamespaceID, r)
}

func (s *Service) registerServices() {
	t := s.table
	protocol.Register(t, "CreateService", s.createService)
	protocol.Register(t, "GetService", s.getService)
	protocol.Register(t, "ListServices", s.listServices)
	protocol.Register(t, "DeleteService", s.deleteService)
	protocol.Register(t, "UpdateService", s.updateService)
	protocol.Register(t, "GetServiceAttributes", s.getServiceAttributes)
	protocol.Register(t, "UpdateServiceAttributes", s.updateServiceAttributes)
	protocol.Register(t, "DeleteServiceAttributes", s.deleteServiceAttributes)
}
