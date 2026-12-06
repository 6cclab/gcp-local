package compute

import (
	"errors"
	"net"
	"strconv"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// IngressBackend describes the published NodePort of a GKE Ingress backend.
type IngressBackend struct {
	Name, Address string
}

// SyncGKEIngress reconciles the Compute resources for a single GKE Ingress.
func (s *Service) SyncGKEIngress(project, zone string, routes *computepb.UrlMap, backends []IngressBackend) (string, error) {
	name := routes.GetName()
	scope := zoneScope(zone)
	for _, b := range backends {
		host, rawPort, err := net.SplitHostPort(b.Address)
		if err != nil {
			return "", err
		}
		port, err := strconv.ParseInt(rawPort, 10, 32)
		if err != nil {
			return "", err
		}
		neg := &computepb.NetworkEndpointGroup{Name: proto.String(b.Name)}
		if err := insertIngressResource(s.negs, project, scope, b.Name, neg); err != nil {
			return "", err
		}
		ref := ref{project, scope, "networkEndpointGroups", b.Name}
		current, err := s.negEndpoints(ref)
		if err != nil {
			return "", err
		}
		endpoint := &computepb.NetworkEndpoint{IpAddress: proto.String(host), Port: proto.Int32(int32(port))}
		if len(current) != 1 || !proto.Equal(current[0], endpoint) {
			if _, err := s.changeEndpoints(project, scope, b.Name, []*computepb.NetworkEndpoint{endpoint}, true); err != nil {
				return "", err
			}
			var stale []*computepb.NetworkEndpoint
			for _, item := range current {
				if !proto.Equal(item, endpoint) {
					stale = append(stale, item)
				}
			}
			if len(stale) > 0 {
				if _, err := s.changeEndpoints(project, scope, b.Name, stale, false); err != nil {
					return "", err
				}
			}
		}
		backend := &computepb.BackendService{
			Name:     proto.String(b.Name),
			Backends: []*computepb.Backend{{Group: proto.String(selfLink(project, scope, ref.Collection, b.Name))}},
		}
		if err := insertIngressResource(s.backends, project, "", b.Name, backend); err != nil {
			return "", err
		}
	}
	current, err := s.urlMaps.get(project, "", name)
	switch status.Code(err) {
	case codes.NotFound:
		_, err = s.urlMaps.insert(project, "", routes)
	case codes.OK:
		if current.GetDefaultService() != routes.GetDefaultService() || !proto.Equal(current.DefaultRouteAction, routes.DefaultRouteAction) || !equalIngressList(current.HostRules, routes.HostRules) || !equalIngressList(current.PathMatchers, routes.PathMatchers) {
			_, err = s.urlMaps.update(project, "", name, routes, false)
		}
	}
	if err != nil {
		return "", err
	}
	proxy := &computepb.TargetHttpProxy{Name: routes.Name, UrlMap: proto.String(selfLink(project, "global", "urlMaps", name))}
	if err := insertIngressResource(s.httpProxies, project, "", name, proxy); err != nil {
		return "", err
	}
	rule, err := s.rules.get(project, "", name)
	if status.Code(err) == codes.NotFound {
		target := selfLink(project, "global", "targetHttpProxies", name)
		if _, err := s.insertRule(project, "", &computepb.ForwardingRule{Name: routes.Name, Target: &target}); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	} else if err := s.openListener(project, rule); err != nil {
		return "", err
	}
	for _, lb := range s.LoadBalancers(project) {
		if lb.ForwardingRule == name {
			return strings.TrimPrefix(lb.URL, "http://"), nil
		}
	}
	return "", errors.New("The ingress forwarding rule has no local listener.")
}

func equalIngressList[T proto.Message](a, b []T) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !proto.Equal(a[i], b[i]) {
			return false
		}
	}
	return true
}

func insertIngressResource[T proto.Message](c collection[T], project, region, name string, body T) error {
	_, err := c.get(project, region, name)
	if status.Code(err) == codes.NotFound {
		_, err = c.insert(project, region, body)
	}
	return err
}

// PruneGKEIngress deletes resources no longer wanted by a cluster's ingress controller.
func (s *Service) PruneGKEIngress(project, zone, prefix string, keep map[string]bool) error {
	// Delete dependents before their backends. UIDs in names isolate ingress
	// resources from other clusters and from recreated Ingress objects.
	rules, err := s.rules.list(project, "")
	if err != nil {
		return err
	}
	for _, r := range rules {
		if strings.HasPrefix(r.GetName(), prefix) && !keep[r.GetName()] {
			if _, err := s.deleteRule(project, "", r.GetName()); err != nil {
				return err
			}
		}
	}
	return errors.Join(
		pruneIngressResources(s.httpProxies, project, "", prefix, keep),
		pruneIngressResources(s.urlMaps, project, "", prefix, keep),
		pruneIngressResources(s.backends, project, "", prefix, keep),
		pruneIngressResources(s.negs, project, zoneScope(zone), prefix, keep),
	)
}

func pruneIngressResources[T proto.Message](collection collection[T], project, region, prefix string, keep map[string]bool) error {
	items, err := collection.list(project, region)
	if err != nil {
		return err
	}
	var errs []error
	for _, item := range items {
		name := strField(item, "name")
		if strings.HasPrefix(name, prefix) && !keep[name] {
			_, err := collection.delete(project, region, name)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
