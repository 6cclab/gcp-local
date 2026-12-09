package gke

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"
	pb "cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/protobuf/proto"
	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"

	"github.com/6cclab/stackyard/pkg/gcp/compute"
)

const ingressLabel = "gcp-local.gke-ingress"
const ingressURL = "gcp-local.dev/ingress-url"

func (d *Docker) SetIngressCompute(service *compute.Service) {
	d.ingress = service
}

func ingressZone(c *pb.Cluster) string {
	zone := c.Location
	if len(zone[strings.LastIndexByte(zone, '-')+1:]) != 1 {
		zone += "-a"
	}
	return zone
}

func ingressPrefix(cluster string) string {
	return "gke-ing-" + shortHash(cluster) + "-"
}

func gceIngress(ingress networking.Ingress) bool {
	if ingress.Spec.IngressClassName != nil {
		return *ingress.Spec.IngressClassName == "gce"
	}
	return ingress.Annotations["kubernetes.io/ingress.class"] == "gce"
}

func (d *Docker) SyncIngresses(ctx context.Context, project string, cluster *pb.Cluster) error {
	if d.ingress == nil {
		return nil
	}
	name := d.clusterName(project, cluster)
	server := name + "-server"
	raw, err := d.kubectl(ctx, server, "get", "ingresses", "-A", "-o", "json")
	if err != nil {
		return err
	}
	var ingresses networking.IngressList
	if err := json.Unmarshal(raw, &ingresses); err != nil {
		return err
	}
	labels := d.labels(project, name)
	labels[ingressLabel] = "true"
	running, err := d.docker.Running(ctx, labels)
	if err != nil {
		return err
	}
	prefix, zone := ingressPrefix(name), ingressZone(cluster)
	keep, relays := map[string]bool{}, map[string]bool{}
	var errs []error
	for _, ingress := range ingresses.Items {
		if !gceIngress(ingress) {
			continue
		}
		base := prefix + shortHash(string(ingress.UID))
		keep[base] = true
		routes, backends, err := d.ingressRoutes(ctx, project, name, server, base, ingress, labels, running, keep, relays)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if routes == nil {
			continue
		}
		address, err := d.ingress.SyncGKEIngress(project, zone, routes, backends)
		if err == nil {
			err = d.publishIngressStatus(ctx, server, ingress, address)
		}
		errs = append(errs, err)
	}
	// Retain the previous configuration when a reconcile cannot resolve it.
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if err := d.ingress.PruneGKEIngress(project, zone, prefix, keep); err != nil {
		return err
	}
	for _, relay := range running {
		if !relays[relay] {
			errs = append(errs, d.docker.Stop(ctx, relay))
		}
	}
	return errors.Join(errs...)
}

func (d *Docker) ingressRoutes(ctx context.Context, project, cluster, server, base string, ingress networking.Ingress, labels map[string]string, running []string, keep, relays map[string]bool) (*computepb.UrlMap, []compute.IngressBackend, error) {
	routes := &computepb.UrlMap{Name: proto.String(base)}
	var backends []compute.IngressBackend
	links := map[string]string{}
	resolve := func(backend networking.IngressBackend) (string, error) {
		service := backend.Service
		if service == nil {
			return "", errors.New("GCE ingress requires a Kubernetes Service backend.")
		}
		key := fmt.Sprintf("%s/%s/%d", service.Name, service.Port.Name, service.Port.Number)
		if link := links[key]; link != "" {
			return link, nil
		}
		raw, err := d.kubectl(ctx, server, "-n", ingress.Namespace, "get", "service", service.Name, "-o", "json")
		if err != nil {
			return "", err
		}
		var svc core.Service
		if err := json.Unmarshal(raw, &svc); err != nil {
			return "", err
		}
		for _, port := range svc.Spec.Ports {
			if port.Protocol != core.ProtocolTCP || port.NodePort == 0 || !(service.Port.Name != "" && service.Port.Name == port.Name || service.Port.Number == port.Port) {
				continue
			}
			name := base + "-" + shortHash(key)
			relay := name + "-" + strconv.Itoa(int(port.NodePort))
			address, err := d.publish(ctx, cluster, relay, server, "tcp", strconv.Itoa(int(port.NodePort)), slices.Contains(running, relay), labels)
			if err != nil {
				return "", err
			}
			relays[relay], keep[name] = true, true
			backends = append(backends, compute.IngressBackend{Name: name, Address: address})
			link := computeRoot + "projects/" + project + "/global/backendServices/" + name
			links[key] = link
			return link, nil
		}
		return "", fmt.Errorf("Ingress %s/%s backend %s requires a TCP NodePort for its service port.", ingress.Namespace, ingress.Name, service.Name)
	}
	if backend := ingress.Spec.DefaultBackend; backend != nil {
		link, err := resolve(*backend)
		if err != nil {
			return nil, nil, err
		}
		routes.DefaultService = &link
	}
	defaultBackendLink := routes.DefaultService
	for _, rule := range ingress.Spec.Rules {
		if rule.HTTP == nil {
			continue
		}
		host := rule.Host
		if host == "" {
			host = "*"
		}
		name := "host-" + shortHash(host)
		matcher := &computepb.PathMatcher{Name: &name, DefaultService: defaultBackendLink}
		paths := slices.Clone(rule.HTTP.Paths)
		sort.SliceStable(paths, func(i, j int) bool {
			if len(paths[i].Path) == len(paths[j].Path) {
				return exactIngressPath(paths[i]) && !exactIngressPath(paths[j])
			}
			return len(paths[i].Path) > len(paths[j].Path)
		})
		for i, path := range paths {
			link, err := resolve(path.Backend)
			if err != nil {
				return nil, nil, err
			}
			if routes.DefaultService == nil {
				routes.DefaultService = &link
				routes.DefaultRouteAction = &computepb.HttpRouteAction{FaultInjectionPolicy: &computepb.HttpFaultInjection{Abort: &computepb.HttpFaultAbort{Percentage: proto.Float64(100), HttpStatus: proto.Uint32(404)}}}
			}
			match := &computepb.HttpRouteRuleMatch{}
			switch {
			case exactIngressPath(path):
				match.FullPathMatch = proto.String(path.Path)
			case path.Path == "/" || path.Path == "":
				match.PrefixMatch = proto.String("/")
			default:
				prefix := strings.TrimRight(path.Path, "/")
				match.RegexMatch = proto.String("^" + regexp.QuoteMeta(prefix) + "(/|$)")
			}
			matcher.RouteRules = append(matcher.RouteRules, &computepb.HttpRouteRule{
				Priority: proto.Int32(int32(i)), Service: &link, MatchRules: []*computepb.HttpRouteRuleMatch{match},
			})
		}
		routes.HostRules = append(routes.HostRules, &computepb.HostRule{Hosts: []string{host}, PathMatcher: &name})
		routes.PathMatchers = append(routes.PathMatchers, matcher)
	}
	if routes.DefaultService == nil {
		return nil, nil, nil
	}
	return routes, backends, nil
}

func exactIngressPath(path networking.HTTPIngressPath) bool {
	return path.PathType != nil && *path.PathType == networking.PathTypeExact
}

func (d *Docker) publishIngressStatus(ctx context.Context, server string, ingress networking.Ingress, address string) error {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	value := "http://" + address
	if ingress.Annotations[ingressURL] != value {
		if _, err := d.kubectl(ctx, server, "-n", ingress.Namespace, "annotate", "ingress", ingress.Name, ingressURL+"="+value, "--overwrite"); err != nil {
			return err
		}
	}
	entry := networking.IngressLoadBalancerIngress{IP: host}
	if net.ParseIP(host) == nil {
		entry.IP, entry.Hostname = "", host
	}
	if number, err := strconv.Atoi(port); err == nil {
		entry.Ports = []networking.IngressPortStatus{{Port: int32(number), Protocol: core.ProtocolTCP}}
	}
	desired := networking.IngressStatus{LoadBalancer: networking.IngressLoadBalancerStatus{Ingress: []networking.IngressLoadBalancerIngress{entry}}}
	before, _ := json.Marshal(ingress.Status)
	after, _ := json.Marshal(desired)
	if string(before) != string(after) {
		_, err = d.kubectl(ctx, server, "-n", ingress.Namespace, "patch", "ingress", ingress.Name,
			"--subresource=status", "--type=merge", "-p", `{"status":`+string(after)+`}`)
	}
	return err
}
