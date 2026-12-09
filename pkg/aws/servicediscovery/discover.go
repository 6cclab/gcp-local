package servicediscovery

import (
	"context"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// selectInstances is what DiscoverInstances returns from a service's
// instances, in ID order (the order of instances).
//
//   - Health: when the service checks health, status keeps the HEALTHY
//     instances (the default), the UNHEALTHY ones, all of them, or the healthy
//     ones unless none is (HEALTHY_OR_ELSE_ALL). A service that doesn't check
//     health returns every instance, whatever status says.
//   - query: an instance must have every attribute with the value.
//   - optional: prefers the instances that have every attribute with the
//     value; if none does, they are ignored.
func selectInstances(instances []instanceRec, checksHealth bool, status string, query, optional map[string]string) []instanceRec {
	var out []instanceRec
	for _, inst := range instances {
		if hasAttributes(inst, query) {
			out = append(out, inst)
		}
	}
	if checksHealth {
		var healthy []instanceRec
		for _, inst := range out {
			if inst.Health == "HEALTHY" {
				healthy = append(healthy, inst)
			}
		}
		switch status {
		case "", "HEALTHY":
			out = healthy
		case "UNHEALTHY":
			var unhealthy []instanceRec
			for _, inst := range out {
				if inst.Health == "UNHEALTHY" {
					unhealthy = append(unhealthy, inst)
				}
			}
			out = unhealthy
		case "HEALTHY_OR_ELSE_ALL":
			if len(healthy) > 0 {
				out = healthy
			}
		}
	}
	if len(optional) > 0 {
		var preferred []instanceRec
		for _, inst := range out {
			if hasAttributes(inst, optional) {
				preferred = append(preferred, inst)
			}
		}
		if len(preferred) > 0 {
			out = preferred
		}
	}
	return out
}

func hasAttributes(inst instanceRec, want map[string]string) bool {
	for k, v := range want {
		if got, ok := inst.Attributes[k]; !ok || got != v {
			return false
		}
	}
	return true
}

type DiscoverInstancesInput struct {
	NamespaceName      string
	ServiceName        string
	MaxResults         *int
	QueryParameters    map[string]string
	OptionalParameters map[string]string
	HealthStatus       string
	OwnerAccount       string
}

type HttpInstanceSummary struct {
	InstanceId    string
	NamespaceName string
	ServiceName   string
	HealthStatus  string
	Attributes    map[string]string
}

type DiscoverInstancesOutput struct {
	Instances         []HttpInstanceSummary
	InstancesRevision int64
}

// byName finds a service by its namespace's and its own name.
func (s *Service) byName(ctx context.Context, o objects, namespace, name string) (namespaceRec, serviceRec, error) {
	namespaces, err := list[namespaceRec](ctx, o, kindNamespace, "")
	if err != nil {
		return namespaceRec{}, serviceRec{}, err
	}
	for _, ns := range namespaces {
		if ns.Name != namespace {
			continue
		}
		services, err := list[serviceRec](ctx, o, kindService, ns.ID)
		if err != nil {
			return ns, serviceRec{}, err
		}
		for _, svc := range services {
			if svc.Name == name {
				return ns, svc, nil
			}
		}
		return ns, serviceRec{}, errServiceNotFound()
	}
	return namespaceRec{}, serviceRec{}, sderr("NamespaceNotFound", "The namespace %s doesn't exist.", namespace)
}

func (s *Service) discoverInstances(ctx context.Context, in *DiscoverInstancesInput) (*DiscoverInstancesOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, _, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}
	switch in.HealthStatus {
	case "", "HEALTHY", "UNHEALTHY", "ALL", "HEALTHY_OR_ELSE_ALL":
	default:
		return nil, invalid("HealthStatus must be HEALTHY, UNHEALTHY, ALL or HEALTHY_OR_ELSE_ALL.")
	}
	max := 100
	if in.MaxResults != nil {
		if *in.MaxResults < 1 || *in.MaxResults > 1000 {
			return nil, invalid("MaxResults must be between 1 and 1000.")
		}
		max = *in.MaxResults
	}
	ns, svc, err := s.byName(ctx, o, in.NamespaceName, in.ServiceName)
	if err != nil {
		return nil, err
	}
	all, err := list[instanceRec](ctx, o, kindInstance, svc.ID)
	if err != nil {
		return nil, err
	}
	chosen := selectInstances(all, svc.checksHealth(), in.HealthStatus, in.QueryParameters, in.OptionalParameters)
	if len(chosen) > max {
		chosen = chosen[:max]
	}
	out := &DiscoverInstancesOutput{Instances: []HttpInstanceSummary{}, InstancesRevision: svc.Revision}
	for _, inst := range chosen {
		out.Instances = append(out.Instances, HttpInstanceSummary{InstanceId: inst.ID, NamespaceName: ns.Name, ServiceName: svc.Name,
			HealthStatus: inst.Health, Attributes: inst.Attributes})
	}
	return out, nil
}

type DiscoverInstancesRevisionInput struct {
	NamespaceName string
	ServiceName   string
	OwnerAccount  string
}
type DiscoverInstancesRevisionOutput struct{ InstancesRevision int64 }

func (s *Service) discoverInstancesRevision(ctx context.Context, in *DiscoverInstancesRevisionInput) (*DiscoverInstancesRevisionOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, _, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}
	_, svc, err := s.byName(ctx, o, in.NamespaceName, in.ServiceName)
	if err != nil {
		return nil, err
	}
	return &DiscoverInstancesRevisionOutput{svc.Revision}, nil
}

func (s *Service) registerDiscovery() {
	protocol.Register(s.table, "DiscoverInstances", s.discoverInstances)
	protocol.Register(s.table, "DiscoverInstancesRevision", s.discoverInstancesRevision)
}

// Tags.

type TagResourceInput struct {
	ResourceARN string
	Tags        []Tag
}
type UntagResourceInput struct {
	ResourceARN string
	TagKeys     []string
}
type ListTagsForResourceInput struct{ ResourceARN string }
type ListTagsForResourceOutput struct{ Tags []Tag }

// tagged finds the namespace or service an ARN names, and gives its tags and
// a way to save them.
func (s *Service) tagged(ctx context.Context, arn string) (tags *[]Tag, save func() error, err error) {
	o, c, err := s.objects(ctx)
	if err != nil {
		return nil, nil, err
	}
	missing := sderr("ResourceNotFoundException", "The resource %s doesn't exist.", arn)
	switch {
	case strings.HasPrefix(arn, "arn:") && idOf(c, kindNamespace, arn) != "" && strings.Contains(arn, ":namespace/"):
		var n namespaceRec
		if err := o.get(ctx, kindNamespace, idOf(c, kindNamespace, arn), &n); err != nil {
			if err == errMissing {
				return nil, nil, missing
			}
			return nil, nil, err
		}
		return &n.Tags, func() error { return o.put(ctx, kindNamespace, n.ID, "", n) }, nil
	case strings.HasPrefix(arn, "arn:") && idOf(c, kindService, arn) != "" && strings.Contains(arn, ":service/"):
		var r serviceRec
		if err := o.get(ctx, kindService, idOf(c, kindService, arn), &r); err != nil {
			if err == errMissing {
				return nil, nil, missing
			}
			return nil, nil, err
		}
		return &r.Tags, func() error { return o.put(ctx, kindService, r.ID, r.NamespaceID, r) }, nil
	}
	return nil, nil, missing
}

func (s *Service) registerTags() {
	protocol.Register(s.table, "TagResource", func(ctx context.Context, in *TagResourceInput) (*struct{}, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		tags, save, err := s.tagged(ctx, in.ResourceARN)
		if err != nil {
			return nil, err
		}
		if *tags, err = mergeTags(*tags, in.Tags); err != nil {
			return nil, err
		}
		return nil, save()
	})
	protocol.Register(s.table, "UntagResource", func(ctx context.Context, in *UntagResourceInput) (*struct{}, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		tags, save, err := s.tagged(ctx, in.ResourceARN)
		if err != nil {
			return nil, err
		}
		kept := (*tags)[:0:0]
		for _, t := range *tags {
			if !slices.Contains(in.TagKeys, t.Key) {
				kept = append(kept, t)
			}
		}
		*tags = kept
		return nil, save()
	})
	protocol.Register(s.table, "ListTagsForResource", func(ctx context.Context, in *ListTagsForResourceInput) (*ListTagsForResourceOutput, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		tags, _, err := s.tagged(ctx, in.ResourceARN)
		if err != nil {
			return nil, err
		}
		out := &ListTagsForResourceOutput{Tags: *tags}
		if out.Tags == nil {
			out.Tags = []Tag{}
		}
		return out, nil
	})
}
