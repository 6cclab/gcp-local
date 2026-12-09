package servicediscovery

import (
	"context"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// Reserved attribute names.
const (
	attrIPv4       = "AWS_INSTANCE_IPV4"
	attrIPv6       = "AWS_INSTANCE_IPV6"
	attrPort       = "AWS_INSTANCE_PORT"
	attrCNAME      = "AWS_INSTANCE_CNAME"
	attrAlias      = "AWS_ALIAS_DNS_NAME"
	attrInitHealth = "AWS_INIT_HEALTH_STATUS"
)

const maxAttributes = 30

type instanceRec struct {
	ID               string
	ServiceID        string
	CreatorRequestID string
	Attributes       map[string]string
	Health           string // HEALTHY, UNHEALTHY or UNKNOWN
}

// Instance is an instance in GetInstance.
type Instance struct {
	Id               string
	CreatorRequestId string `json:",omitempty"`
	Attributes       map[string]string
	CreatedByAccount string
}

type InstanceSummary struct {
	Id               string
	Attributes       map[string]string
	CreatedByAccount string
}

// validateInstance checks the attributes of an instance against the service
// it registers in: the DNS records of the service say which are required.
func validateInstance(svc serviceRec, id string, attrs map[string]string) error {
	if id == "" || len(id) > 64 {
		return invalid("The instance ID must have between 1 and 64 characters.")
	}
	custom := 0
	for k, v := range attrs {
		switch k {
		case attrIPv4:
			if ip := net.ParseIP(v); ip == nil || ip.To4() == nil || strings.Contains(v, ":") {
				return invalid("%s isn't a valid IPv4 address: %q.", k, v)
			}
		case attrIPv6:
			if ip := net.ParseIP(v); ip == nil || !strings.Contains(v, ":") {
				return invalid("%s isn't a valid IPv6 address: %q.", k, v)
			}
		case attrPort:
			if n, err := strconv.Atoi(v); err != nil || n < 1 || n > 65535 {
				return invalid("%s must be a port number between 1 and 65535.", k)
			}
		case attrInitHealth:
			if v != "HEALTHY" && v != "UNHEALTHY" {
				return invalid("%s must be HEALTHY or UNHEALTHY.", k)
			}
			if svc.CustomHealth == nil {
				return invalid("%s is only for a service with a HealthCheckCustomConfig.", k)
			}
		case attrCNAME, attrAlias:
		default:
			if strings.HasPrefix(k, "AWS_") {
				return invalid("%q isn't a reserved attribute name.", k)
			}
			custom++
		}
	}
	if custom > maxAttributes {
		return invalid("An instance can have at most %d custom attributes.", maxAttributes)
	}
	if svc.DnsConfig == nil {
		return nil
	}
	for _, r := range svc.DnsConfig.DnsRecords {
		switch r.Type {
		case "A":
			if attrs[attrIPv4] == "" && attrs[attrAlias] == "" {
				return invalid("The attributes must contain either %s or %s for an A record.", attrIPv4, attrAlias)
			}
		case "AAAA":
			if attrs[attrIPv6] == "" {
				return invalid("The attributes must contain %s for an AAAA record.", attrIPv6)
			}
		case "SRV":
			if attrs[attrPort] == "" {
				return invalid("The attributes must contain %s for an SRV record.", attrPort)
			}
			if attrs[attrIPv4] == "" && attrs[attrIPv6] == "" && attrs[attrCNAME] == "" {
				return invalid("The attributes must contain %s, %s or %s for an SRV record.", attrIPv4, attrIPv6, attrCNAME)
			}
		case "CNAME":
			if attrs[attrCNAME] == "" {
				return invalid("The attributes must contain %s for a CNAME record.", attrCNAME)
			}
		}
	}
	return nil
}

// initialHealth is the health of an instance that is registered.
func initialHealth(svc serviceRec, attrs map[string]string) string {
	switch {
	case svc.CustomHealth != nil:
		if attrs[attrInitHealth] == "UNHEALTHY" {
			return "UNHEALTHY"
		}
		return "HEALTHY"
	case svc.HealthCheck != nil:
		// Route 53 health checks aren't run: the instance counts as healthy.
		return "HEALTHY"
	}
	return "UNKNOWN"
}

type RegisterInstanceInput struct {
	ServiceId        string
	InstanceId       string
	CreatorRequestId string
	Attributes       map[string]string
}

func (s *Service) registerInstance(ctx context.Context, in *RegisterInstanceInput) (*OperationOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, c, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}
	svc, err := s.loadService(ctx, o, c, in.ServiceId)
	if err != nil {
		return nil, err
	}
	if err := validateInstance(svc, in.InstanceId, in.Attributes); err != nil {
		return nil, err
	}
	var ns namespaceRec
	if err := o.get(ctx, kindNamespace, svc.NamespaceID, &ns); err != nil {
		return nil, err
	}
	var old *instanceRec
	var previous instanceRec
	key := svc.ID + "/" + in.InstanceId
	if err := o.get(ctx, kindInstance, key, &previous); err == nil {
		old = &previous
	} else if err != errMissing {
		return nil, err
	}
	inst := instanceRec{ID: in.InstanceId, ServiceID: svc.ID, CreatorRequestID: in.CreatorRequestId, Attributes: maps.Clone(in.Attributes), Health: initialHealth(svc, in.Attributes)}
	if inst.Attributes == nil {
		inst.Attributes = map[string]string{}
	}
	if old != nil {
		inst.Health = old.Health
	}
	var before, after []instanceRec
	if old != nil {
		before = []instanceRec{*old}
	}
	after = []instanceRec{inst}
	if err := s.syncDNS(ctx, ns, svc, svc, before, after); err != nil {
		return nil, err
	}
	if err := o.put(ctx, kindInstance, key, svc.ID, inst); err != nil {
		return nil, err
	}
	svc.Revision++
	if err := o.put(ctx, kindService, svc.ID, svc.NamespaceID, svc); err != nil {
		return nil, err
	}
	op, err := s.operation(ctx, o, "REGISTER_INSTANCE", map[string]string{"INSTANCE": inst.ID})
	return &OperationOutput{op}, err
}

type InstanceKeyInput struct {
	ServiceId  string
	InstanceId string
}

func (s *Service) deregisterInstance(ctx context.Context, in *InstanceKeyInput) (*OperationOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, c, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}
	svc, err := s.loadService(ctx, o, c, in.ServiceId)
	if err != nil {
		return nil, err
	}
	var inst instanceRec
	key := svc.ID + "/" + in.InstanceId
	if err := o.get(ctx, kindInstance, key, &inst); err != nil {
		if err == errMissing {
			return nil, errInstanceNotFound()
		}
		return nil, err
	}
	var ns namespaceRec
	if err := o.get(ctx, kindNamespace, svc.NamespaceID, &ns); err != nil {
		return nil, err
	}
	if err := s.syncDNS(ctx, ns, svc, svc, []instanceRec{inst}, nil); err != nil {
		return nil, err
	}
	if err := o.del(ctx, kindInstance, key); err != nil {
		return nil, err
	}
	svc.Revision++
	if err := o.put(ctx, kindService, svc.ID, svc.NamespaceID, svc); err != nil {
		return nil, err
	}
	op, err := s.operation(ctx, o, "DEREGISTER_INSTANCE", map[string]string{"INSTANCE": inst.ID})
	return &OperationOutput{op}, err
}

type GetInstanceOutput struct {
	ResourceOwner string
	Instance      Instance
}

func (s *Service) getInstance(ctx context.Context, in *InstanceKeyInput) (*GetInstanceOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, c, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}
	svc, err := s.loadService(ctx, o, c, in.ServiceId)
	if err != nil {
		return nil, err
	}
	var inst instanceRec
	if err := o.get(ctx, kindInstance, svc.ID+"/"+in.InstanceId, &inst); err != nil {
		if err == errMissing {
			return nil, errInstanceNotFound()
		}
		return nil, err
	}
	return &GetInstanceOutput{c.Account, Instance{Id: inst.ID, CreatorRequestId: inst.CreatorRequestID, Attributes: inst.Attributes, CreatedByAccount: c.Account}}, nil
}

type ListInstancesInput struct {
	ServiceId  string
	NextToken  string
	MaxResults *int
}
type ListInstancesOutput struct {
	ResourceOwner string
	Instances     []InstanceSummary
	NextToken     string `json:",omitempty"`
}

func (s *Service) listInstances(ctx context.Context, in *ListInstancesInput) (*ListInstancesOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, c, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}
	svc, err := s.loadService(ctx, o, c, in.ServiceId)
	if err != nil {
		return nil, err
	}
	all, err := list[instanceRec](ctx, o, kindInstance, svc.ID)
	if err != nil {
		return nil, err
	}
	page, next, err := paginate(all, in.NextToken, in.MaxResults)
	if err != nil {
		return nil, err
	}
	out := &ListInstancesOutput{ResourceOwner: c.Account, NextToken: next}
	for _, inst := range page {
		out.Instances = append(out.Instances, InstanceSummary{Id: inst.ID, Attributes: inst.Attributes, CreatedByAccount: c.Account})
	}
	return out, nil
}

type UpdateInstanceCustomHealthStatusInput struct {
	ServiceId  string
	InstanceId string
	Status     string
}

func (s *Service) updateInstanceCustomHealthStatus(ctx context.Context, in *UpdateInstanceCustomHealthStatusInput) (*struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, c, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}
	svc, err := s.loadService(ctx, o, c, in.ServiceId)
	if err != nil {
		return nil, err
	}
	if in.Status != "HEALTHY" && in.Status != "UNHEALTHY" {
		return nil, invalid("Status must be HEALTHY or UNHEALTHY.")
	}
	if svc.CustomHealth == nil {
		return nil, sderr("CustomHealthNotFound", "The service has no custom health check: create it with a HealthCheckCustomConfig.")
	}
	var inst instanceRec
	key := svc.ID + "/" + in.InstanceId
	if err := o.get(ctx, kindInstance, key, &inst); err != nil {
		if err == errMissing {
			return nil, errInstanceNotFound()
		}
		return nil, err
	}
	inst.Health = in.Status
	if err := o.put(ctx, kindInstance, key, svc.ID, inst); err != nil {
		return nil, err
	}
	svc.Revision++
	return nil, o.put(ctx, kindService, svc.ID, svc.NamespaceID, svc)
}

type GetInstancesHealthStatusInput struct {
	ServiceId  string
	Instances  []string
	MaxResults *int
	NextToken  string
}
type GetInstancesHealthStatusOutput struct {
	Status    map[string]string
	NextToken string `json:",omitempty"`
}

func (s *Service) getInstancesHealthStatus(ctx context.Context, in *GetInstancesHealthStatusInput) (*GetInstancesHealthStatusOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, c, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}
	svc, err := s.loadService(ctx, o, c, in.ServiceId)
	if err != nil {
		return nil, err
	}
	all, err := list[instanceRec](ctx, o, kindInstance, svc.ID)
	if err != nil {
		return nil, err
	}
	if len(in.Instances) > 0 {
		var chosen []instanceRec
		for _, id := range in.Instances {
			i := slices.IndexFunc(all, func(x instanceRec) bool { return x.ID == id })
			if i < 0 {
				return nil, errInstanceNotFound()
			}
			chosen = append(chosen, all[i])
		}
		all = chosen
	}
	page, next, err := paginate(all, in.NextToken, in.MaxResults)
	if err != nil {
		return nil, err
	}
	out := &GetInstancesHealthStatusOutput{Status: map[string]string{}, NextToken: next}
	for _, inst := range page {
		out.Status[inst.ID] = inst.Health
	}
	return out, nil
}

// DNS records.

// recordKey names a record set: its name, type and set identifier.
func recordKey(r Record) string { return r.Name + "|" + r.Type + "|" + r.SetID }

// instanceRecords are the Route 53 records of an instance, from its service's
// DNS records: A and AAAA for the address, SRV for the port at a name of the
// instance's own (with an A record there, when the instance has an IPv4
// address), CNAME for the instance's CNAME.
func instanceRecords(ns namespaceRec, svc serviceRec, inst instanceRec) []Record {
	if svc.DnsConfig == nil || ns.Type == "HTTP" {
		return nil
	}
	name := svc.Name + "." + ns.Name
	host := inst.ID + "." + name
	weighted := svc.DnsConfig.RoutingPolicy == "WEIGHTED"
	var out []Record
	for _, r := range svc.DnsConfig.DnsRecords {
		record := Record{Name: name, Type: r.Type, TTL: r.TTL, SetID: inst.ID, Weighted: weighted}
		switch r.Type {
		case "A":
			if ip := inst.Attributes[attrIPv4]; ip != "" {
				record.Values = []string{ip}
				out = append(out, record)
			}
		case "AAAA":
			if ip := inst.Attributes[attrIPv6]; ip != "" {
				record.Values = []string{ip}
				out = append(out, record)
			}
		case "CNAME":
			if v := inst.Attributes[attrCNAME]; v != "" {
				record.Values = []string{v}
				out = append(out, record)
			}
		case "SRV":
			target := host
			if v := inst.Attributes[attrCNAME]; v != "" {
				target = v
			}
			record.Values = []string{"1 1 " + inst.Attributes[attrPort] + " " + target}
			out = append(out, record)
			if ip := inst.Attributes[attrIPv4]; ip != "" && inst.Attributes[attrCNAME] == "" {
				out = append(out, Record{Name: host, Type: "A", TTL: r.TTL, Values: []string{ip}})
			}
		}
	}
	return out
}

// diffRecords returns the records to upsert and the ones to remove to go from
// one set to another. A record whose key is in both and has the same values
// is left alone.
func diffRecords(before, after []Record) (upsert, remove []Record) {
	had := map[string]Record{}
	for _, r := range before {
		had[recordKey(r)] = r
	}
	keep := map[string]bool{}
	for _, r := range after {
		keep[recordKey(r)] = true
		if old, ok := had[recordKey(r)]; ok && slices.Equal(old.Values, r.Values) && old.TTL == r.TTL && old.Weighted == r.Weighted {
			continue
		}
		upsert = append(upsert, r)
	}
	for _, r := range before {
		if !keep[recordKey(r)] {
			remove = append(remove, r)
		}
	}
	return upsert, remove
}

// syncDNS moves a namespace's hosted zone from the records of one state of a
// service and its instances to another.
func (s *Service) syncDNS(ctx context.Context, ns namespaceRec, oldSvc, newSvc serviceRec, oldInstances, newInstances []instanceRec) error {
	if s.dns == nil || ns.HostedZoneID == "" {
		return nil
	}
	var before, after []Record
	for _, i := range oldInstances {
		before = append(before, instanceRecords(ns, oldSvc, i)...)
	}
	for _, i := range newInstances {
		after = append(after, instanceRecords(ns, newSvc, i)...)
	}
	upsert, remove := diffRecords(before, after)
	if len(upsert) == 0 && len(remove) == 0 {
		return nil
	}
	return s.dns.Change(ctx, ns.HostedZoneID, upsert, remove)
}

// Resolving, for the services that call instances.

// Endpoint is a registered instance that has an address and a port.
type Endpoint struct {
	ID   string
	Host string
	Port int
}

// Resolve lists the instances of a service, by its ARN, that have an
// AWS_INSTANCE_IPV4 and AWS_INSTANCE_PORT, are healthy when the service
// checks health, and so are to receive requests.
func (s *Service) Resolve(ctx context.Context, serviceARN string) ([]Endpoint, error) {
	a, err := awslocal.ParseARN(serviceARN)
	if err != nil || a.Service != "servicediscovery" || !strings.HasPrefix(a.Resource, "service/") {
		return nil, invalid("%q isn't a Cloud Map service ARN.", serviceARN)
	}
	ctx = protocol.WithCaller(ctx, protocol.Caller{Account: a.Account, Region: a.Region})
	s.mu.Lock()
	defer s.mu.Unlock()
	o, c, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}
	svc, err := s.loadService(ctx, o, c, serviceARN)
	if err != nil {
		return nil, err
	}
	all, err := list[instanceRec](ctx, o, kindInstance, svc.ID)
	if err != nil {
		return nil, err
	}
	var out []Endpoint
	for _, inst := range selectInstances(all, svc.checksHealth(), "HEALTHY", nil, nil) {
		port, _ := strconv.Atoi(inst.Attributes[attrPort])
		if ip := inst.Attributes[attrIPv4]; ip != "" && port > 0 {
			out = append(out, Endpoint{ID: inst.ID, Host: ip, Port: port})
		}
	}
	return out, nil
}

func (s *Service) registerInstances() {
	t := s.table
	protocol.Register(t, "RegisterInstance", s.registerInstance)
	protocol.Register(t, "DeregisterInstance", s.deregisterInstance)
	protocol.Register(t, "GetInstance", s.getInstance)
	protocol.Register(t, "ListInstances", s.listInstances)
	protocol.Register(t, "UpdateInstanceCustomHealthStatus", s.updateInstanceCustomHealthStatus)
	protocol.Register(t, "GetInstancesHealthStatus", s.getInstancesHealthStatus)
}
