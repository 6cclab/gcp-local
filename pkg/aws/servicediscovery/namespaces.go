package servicediscovery

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// Wire shapes shared by namespaces and services.

type SOA struct{ TTL int64 }

type DnsProperties struct {
	HostedZoneId string `json:",omitempty"`
	SOA          *SOA   `json:",omitempty"`
}

type HttpProperties struct{ HttpName string }

type NamespaceProperties struct {
	DnsProperties  *DnsProperties  `json:",omitempty"`
	HttpProperties *HttpProperties `json:",omitempty"`
}

type Namespace struct {
	Id               string
	Arn              string
	ResourceOwner    string
	Name             string
	Type             string
	Description      string `json:",omitempty"`
	ServiceCount     int
	Properties       *NamespaceProperties `json:",omitempty"`
	CreateDate       protocol.Time
	CreatorRequestId string `json:",omitempty"`
}

type NamespaceSummary struct {
	Id            string
	Arn           string
	ResourceOwner string
	Name          string
	Type          string
	Description   string `json:",omitempty"`
	ServiceCount  int
	Properties    *NamespaceProperties `json:",omitempty"`
	CreateDate    protocol.Time
}

type namespaceRec struct {
	ID               string
	Name             string
	Type             string // HTTP, DNS_PRIVATE or DNS_PUBLIC
	Description      string
	CreatorRequestID string
	CreateOperation  string
	Created          time.Time
	Tags             []Tag
	HostedZoneID     string
	SOATTL           int64
	VPC              string
}

func (n namespaceRec) properties() *NamespaceProperties {
	if n.Type == "HTTP" {
		return &NamespaceProperties{HttpProperties: &HttpProperties{HttpName: n.Name}}
	}
	return &NamespaceProperties{DnsProperties: &DnsProperties{HostedZoneId: n.HostedZoneID, SOA: &SOA{TTL: n.SOATTL}},
		HttpProperties: &HttpProperties{HttpName: n.Name}}
}

func (n namespaceRec) wire(c protocol.Caller, services int) Namespace {
	return Namespace{Id: n.ID, Arn: arnOf(c, kindNamespace, n.ID), ResourceOwner: c.Account, Name: n.Name, Type: n.Type, Description: n.Description,
		ServiceCount: services, Properties: n.properties(), CreateDate: fmtTime(n.Created), CreatorRequestId: n.CreatorRequestID}
}

func (n namespaceRec) summary(c protocol.Caller, services int) NamespaceSummary {
	return NamespaceSummary{Id: n.ID, Arn: arnOf(c, kindNamespace, n.ID), ResourceOwner: c.Account, Name: n.Name, Type: n.Type, Description: n.Description,
		ServiceCount: services, Properties: n.properties(), CreateDate: fmtTime(n.Created)}
}

// Operations.

type operationRec struct {
	ID      string
	Type    string
	Status  string
	Created time.Time
	Updated time.Time
	Targets map[string]string
}

type Operation struct {
	Id           string
	OwnerAccount string
	Type         string
	Status       string
	CreateDate   protocol.Time
	UpdateDate   protocol.Time
	Targets      map[string]string `json:",omitempty"`
}

// operation records an operation that has already finished.
func (s *Service) operation(ctx context.Context, o objects, typ string, targets map[string]string) (string, error) {
	now := s.now()
	op := operationRec{ID: newOperationID(), Type: typ, Status: "SUCCESS", Created: now, Updated: now, Targets: targets}
	return op.ID, o.put(ctx, kindOperation, op.ID, "", op)
}

type OperationOutput struct{ OperationId string }

type GetOperationInput struct{ OperationId string }
type GetOperationOutput struct{ Operation Operation }

type ListOperationsInput struct {
	NextToken  string
	MaxResults *int
	Filters    []filter
}
type OperationSummary struct {
	Id     string
	Status string
}
type ListOperationsOutput struct {
	Operations []OperationSummary
	NextToken  string `json:",omitempty"`
}

func (s *Service) getOperation(ctx context.Context, in *GetOperationInput) (*GetOperationOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, c, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}
	var op operationRec
	if err := o.get(ctx, kindOperation, in.OperationId, &op); err != nil {
		if err == errMissing {
			return nil, sderr("OperationNotFound", "No operation exists with the specified ID.")
		}
		return nil, err
	}
	return &GetOperationOutput{Operation{Id: op.ID, OwnerAccount: c.Account, Type: op.Type, Status: op.Status,
		CreateDate: fmtTime(op.Created), UpdateDate: fmtTime(op.Updated), Targets: op.Targets}}, nil
}

func (s *Service) listOperations(ctx context.Context, in *ListOperationsInput) (*ListOperationsOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, _, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}
	for _, f := range in.Filters {
		if err := checkFilter(f, "NAMESPACE_ID", "SERVICE_ID", "STATUS", "TYPE", "UPDATE_DATE"); err != nil {
			return nil, err
		}
	}
	all, err := list[operationRec](ctx, o, kindOperation, "")
	if err != nil {
		return nil, err
	}
	var kept []operationRec
	for _, op := range all {
		if operationMatches(op, in.Filters) {
			kept = append(kept, op)
		}
	}
	page, next, err := paginate(kept, in.NextToken, in.MaxResults)
	if err != nil {
		return nil, err
	}
	out := &ListOperationsOutput{NextToken: next}
	for _, op := range page {
		out.Operations = append(out.Operations, OperationSummary{Id: op.ID, Status: op.Status})
	}
	return out, nil
}

// operationMatches applies ListOperations filters. UPDATE_DATE values are
// Unix epoch seconds.
func operationMatches(op operationRec, filters []filter) bool {
	for _, f := range filters {
		var value string
		switch f.Name {
		case "NAMESPACE_ID":
			value = op.Targets["NAMESPACE"]
		case "SERVICE_ID":
			value = op.Targets["SERVICE"]
		case "STATUS":
			value = op.Status
		case "TYPE":
			value = op.Type
		case "UPDATE_DATE":
			if !betweenEpoch(f, op.Updated) {
				return false
			}
			continue
		}
		if !f.matches(value) {
			return false
		}
	}
	return true
}

func betweenEpoch(f filter, t time.Time) bool {
	if len(f.Values) != 2 {
		return false
	}
	from, err := strconv.ParseInt(f.Values[0], 10, 64)
	if err != nil {
		return false
	}
	to, err := strconv.ParseInt(f.Values[1], 10, 64)
	if err != nil {
		return false
	}
	return t.Unix() >= from && t.Unix() <= to
}

// Namespaces.

type CreateNamespaceInput struct {
	Name             string
	CreatorRequestId string
	Description      string
	Vpc              string
	Tags             []Tag
	Properties       *struct {
		DnsProperties *struct{ SOA *SOA }
	}
}

var (
	publicName = regexp.MustCompile(`^([a-zA-Z0-9]([a-zA-Z0-9\-]{0,61}[a-zA-Z0-9])?\.)+[a-zA-Z0-9]([a-zA-Z0-9\-]{0,61}[a-zA-Z0-9])?$`)
)

// printable is a name of 1 to 1024 visible ASCII characters.
func printable(name string) bool {
	if name == "" || len(name) > 1024 {
		return false
	}
	for _, r := range name {
		if r < '!' || r > '~' {
			return false
		}
	}
	return true
}

func (s *Service) createNamespace(typ string) func(context.Context, *CreateNamespaceInput) (*OperationOutput, error) {
	return func(ctx context.Context, in *CreateNamespaceInput) (*OperationOutput, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		o, c, err := s.objects(ctx)
		if err != nil {
			return nil, err
		}
		switch {
		case in.Name == "" || strings.HasPrefix(in.Name, "arn:") || !printable(in.Name):
			return nil, invalid("The namespace name %q isn't valid.", in.Name)
		case typ == "DNS_PUBLIC" && !publicName.MatchString(in.Name):
			return nil, invalid("The name of a public DNS namespace must be a domain name, such as example.com.")
		case typ != "HTTP" && len(in.Name) > 253:
			return nil, invalid("The name of a DNS namespace can have at most 253 characters.")
		case typ == "DNS_PRIVATE" && in.Vpc == "":
			return nil, invalid("Vpc is required for a private DNS namespace.")
		}
		existing, err := list[namespaceRec](ctx, o, kindNamespace, "")
		if err != nil {
			return nil, err
		}
		for _, n := range existing {
			if in.CreatorRequestId != "" && n.CreatorRequestID == in.CreatorRequestId {
				e := sderr("DuplicateRequest", "The operation is already in progress.")
				e.Details = map[string]any{"DuplicateOperationId": n.CreateOperation}
				return nil, e
			}
			if n.Name == in.Name {
				e := sderr("NamespaceAlreadyExists", "The namespace %s already exists.", in.Name)
				e.Details = map[string]any{"CreatorRequestId": n.CreatorRequestID, "NamespaceId": n.ID}
				return nil, e
			}
		}
		if len(in.Tags) > maxTags {
			return nil, sderr("TooManyTagsException", "The request contains too many tags. A resource can have at most %d tags.", maxTags)
		}
		n := namespaceRec{ID: newID("ns-"), Name: in.Name, Type: typ, Description: in.Description, CreatorRequestID: in.CreatorRequestId,
			Created: s.now(), Tags: in.Tags, VPC: in.Vpc, SOATTL: 15}
		if in.Properties != nil && in.Properties.DnsProperties != nil && in.Properties.DnsProperties.SOA != nil {
			n.SOATTL = in.Properties.DnsProperties.SOA.TTL
		}
		if typ != "HTTP" && s.dns != nil {
			vpc := ""
			if typ == "DNS_PRIVATE" {
				vpc = in.Vpc
			}
			if n.HostedZoneID, err = s.dns.CreateZone(ctx, in.Name, vpc, c.Region); err != nil {
				return nil, err
			}
		}
		op, err := s.operation(ctx, o, "CREATE_NAMESPACE", map[string]string{"NAMESPACE": n.ID})
		if err != nil {
			return nil, err
		}
		n.CreateOperation = op
		return &OperationOutput{op}, o.put(ctx, kindNamespace, n.ID, "", n)
	}
}

func (s *Service) loadNamespace(ctx context.Context, o objects, c protocol.Caller, ref string) (namespaceRec, error) {
	var n namespaceRec
	id := idOf(c, kindNamespace, ref)
	if id == "" {
		return n, errNamespaceNotFound()
	}
	if err := o.get(ctx, kindNamespace, id, &n); err != nil {
		if err == errMissing {
			return n, errNamespaceNotFound()
		}
		return n, err
	}
	return n, nil
}

func (s *Service) serviceCount(ctx context.Context, o objects, namespaceID string) (int, error) {
	services, err := list[serviceRec](ctx, o, kindService, namespaceID)
	return len(services), err
}

type IDInput struct{ Id string }

type GetNamespaceOutput struct{ Namespace Namespace }

func (s *Service) getNamespace(ctx context.Context, in *IDInput) (*GetNamespaceOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, c, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}
	n, err := s.loadNamespace(ctx, o, c, in.Id)
	if err != nil {
		return nil, err
	}
	count, err := s.serviceCount(ctx, o, n.ID)
	if err != nil {
		return nil, err
	}
	return &GetNamespaceOutput{n.wire(c, count)}, nil
}

type ListNamespacesInput struct {
	NextToken  string
	MaxResults *int
	Filters    []filter
}
type ListNamespacesOutput struct {
	Namespaces []NamespaceSummary
	NextToken  string `json:",omitempty"`
}

func (s *Service) listNamespaces(ctx context.Context, in *ListNamespacesInput) (*ListNamespacesOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, c, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}
	for _, f := range in.Filters {
		if err := checkFilter(f, "TYPE", "NAME", "HTTP_NAME", "RESOURCE_OWNER"); err != nil {
			return nil, err
		}
	}
	all, err := list[namespaceRec](ctx, o, kindNamespace, "")
	if err != nil {
		return nil, err
	}
	var kept []namespaceRec
	for _, n := range all {
		if namespaceMatches(n, in.Filters) {
			kept = append(kept, n)
		}
	}
	page, next, err := paginate(kept, in.NextToken, in.MaxResults)
	if err != nil {
		return nil, err
	}
	out := &ListNamespacesOutput{NextToken: next}
	for _, n := range page {
		count, err := s.serviceCount(ctx, o, n.ID)
		if err != nil {
			return nil, err
		}
		out.Namespaces = append(out.Namespaces, n.summary(c, count))
	}
	return out, nil
}

// namespaceMatches applies ListNamespaces filters. Namespaces here are all
// the caller's own, so RESOURCE_OWNER SELF matches and OTHER_ACCOUNTS doesn't.
func namespaceMatches(n namespaceRec, filters []filter) bool {
	for _, f := range filters {
		var ok bool
		switch f.Name {
		case "TYPE":
			ok = f.matches(n.Type)
		case "NAME":
			ok = f.matches(n.Name)
		case "HTTP_NAME":
			ok = f.matches(n.Name)
		case "RESOURCE_OWNER":
			ok = f.matches("SELF")
		}
		if !ok {
			return false
		}
	}
	return true
}

func (s *Service) deleteNamespace(ctx context.Context, in *IDInput) (*OperationOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, c, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}
	n, err := s.loadNamespace(ctx, o, c, in.Id)
	if err != nil {
		return nil, err
	}
	count, err := s.serviceCount(ctx, o, n.ID)
	if err != nil {
		return nil, err
	}
	if count > 0 {
		return nil, sderr("ResourceInUse", "The namespace has services. Delete them first.")
	}
	if n.HostedZoneID != "" && s.dns != nil {
		if err := s.dns.DeleteZone(ctx, n.HostedZoneID); err != nil {
			return nil, err
		}
	}
	if err := o.del(ctx, kindNamespace, n.ID); err != nil {
		return nil, err
	}
	op, err := s.operation(ctx, o, "DELETE_NAMESPACE", map[string]string{"NAMESPACE": n.ID})
	return &OperationOutput{op}, err
}

// NamespaceChange is what an update changes.
type NamespaceChange struct {
	Description *string
	Properties  *struct {
		DnsProperties *struct{ SOA *SOA }
	}
}

type UpdateNamespaceInput struct {
	Id               string
	UpdaterRequestId string
	Namespace        NamespaceChange
}

func (s *Service) updateNamespace(typ string) func(context.Context, *UpdateNamespaceInput) (*OperationOutput, error) {
	return func(ctx context.Context, in *UpdateNamespaceInput) (*OperationOutput, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		o, c, err := s.objects(ctx)
		if err != nil {
			return nil, err
		}
		n, err := s.loadNamespace(ctx, o, c, in.Id)
		if err != nil {
			return nil, err
		}
		if n.Type != typ {
			return nil, invalid("The namespace is not a %s namespace.", strings.ToLower(strings.ReplaceAll(typ, "_", " ")))
		}
		if in.Namespace.Description != nil {
			n.Description = *in.Namespace.Description
		}
		if p := in.Namespace.Properties; p != nil && p.DnsProperties != nil && p.DnsProperties.SOA != nil {
			n.SOATTL = p.DnsProperties.SOA.TTL
		}
		op, err := s.operation(ctx, o, "UPDATE_NAMESPACE", map[string]string{"NAMESPACE": n.ID})
		if err != nil {
			return nil, err
		}
		return &OperationOutput{op}, o.put(ctx, kindNamespace, n.ID, "", n)
	}
}

func (s *Service) registerNamespaces() {
	t := s.table
	protocol.Register(t, "CreateHttpNamespace", s.createNamespace("HTTP"))
	protocol.Register(t, "CreatePrivateDnsNamespace", s.createNamespace("DNS_PRIVATE"))
	protocol.Register(t, "CreatePublicDnsNamespace", s.createNamespace("DNS_PUBLIC"))
	protocol.Register(t, "GetNamespace", s.getNamespace)
	protocol.Register(t, "ListNamespaces", s.listNamespaces)
	protocol.Register(t, "DeleteNamespace", s.deleteNamespace)
	protocol.Register(t, "UpdateHttpNamespace", s.updateNamespace("HTTP"))
	protocol.Register(t, "UpdatePrivateDnsNamespace", s.updateNamespace("DNS_PRIVATE"))
	protocol.Register(t, "UpdatePublicDnsNamespace", s.updateNamespace("DNS_PUBLIC"))
	protocol.Register(t, "GetOperation", s.getOperation)
	protocol.Register(t, "ListOperations", s.listOperations)
}
