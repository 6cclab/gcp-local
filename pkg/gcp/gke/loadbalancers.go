package gke

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"

	pb "cloud.google.com/go/container/apiv1/containerpb"
	core "k8s.io/api/core/v1"

	"github.com/6cclab/stackyard/pkg/containers"
)

const (
	relayImage     = "alpine/socat:1.8.0.3"
	relayLabel     = "gcp-local.gke-service-port"
	portAnnotation = "gcp-local.dev/host-ports"
)

// SyncLoadBalancers publishes k3s ServiceLB ports across the Docker bridge.
// Docker assigns a free loopback port so several local clusters can expose
// the same Service port simultaneously.
func (d *Docker) SyncLoadBalancers(ctx context.Context, project string, cluster *pb.Cluster) error {
	name := d.clusterName(project, cluster)
	server := name + "-server"
	raw, err := d.kubectl(ctx, server, "get", "services", "--all-namespaces", "-o", "json")
	if err != nil {
		return err
	}
	var services core.ServiceList
	if err := json.Unmarshal(raw, &services); err != nil {
		return err
	}
	labels := d.labels(project, name)
	labels[relayLabel] = "true"
	running, err := d.docker.Running(ctx, labels)
	if err != nil {
		return err
	}
	wanted := map[string]bool{}
	var errs []error
	for _, svc := range services.Items {
		ports := map[string]string{}
		if svc.Spec.Type == core.ServiceTypeLoadBalancer {
			for _, ingress := range svc.Status.LoadBalancer.Ingress {
				ip := net.ParseIP(ingress.IP)
				if ip.To4() == nil {
					continue
				}
				for _, p := range svc.Spec.Ports {
					protocol := strings.ToLower(string(p.Protocol))
					if protocol != "tcp" && protocol != "udp" {
						continue
					}
					port := strconv.Itoa(int(p.Port))
					relay := name + "-lb-" + shortHash(string(svc.UID)+"/"+ingress.IP+"/"+protocol+"/"+port)
					wanted[relay] = true
					addr, err := d.publish(ctx, name, relay, ingress.IP, protocol, port, slices.Contains(running, relay), labels)
					if err != nil {
						errs = append(errs, err)
						continue
					}
					ports[port+"/"+protocol] = addr
				}
				break // ServiceLB's first IPv4 address
			}
		}
		annotation := ""
		if len(ports) != 0 {
			data, _ := json.Marshal(ports)
			annotation = string(data)
		}
		if svc.Annotations[portAnnotation] != annotation {
			arg := portAnnotation + "=" + annotation
			if annotation == "" {
				arg = portAnnotation + "-"
			}
			_, err := d.kubectl(ctx, server, "-n", svc.Namespace, "annotate", "service", svc.Name, arg, "--overwrite")
			errs = append(errs, err)
		}
	}
	for _, relay := range running {
		if !wanted[relay] {
			errs = append(errs, d.docker.Stop(ctx, relay))
		}
	}
	return errors.Join(errors.Join(errs...), d.SyncIngresses(ctx, project, cluster))
}

func (d *Docker) publish(ctx context.Context, network, name, ip, protocol, port string, running bool, labels map[string]string) (string, error) {
	published := port + "/" + protocol
	if running {
		return d.docker.HostPort(ctx, name, published)
	}
	if err := d.pullImage(ctx, relayImage); err != nil {
		return "", err
	}
	listener := "TCP4-LISTEN:"
	upstream := "TCP4:"
	if protocol == "udp" {
		listener = "UDP4-RECVFROM:"
		upstream = "UDP4-SENDTO:"
	}
	return d.docker.Start(ctx, containers.Container{
		Image: relayImage, Name: name, Port: published, Network: network, Labels: labels,
		Args: []string{listener + port + ",reuseaddr,fork", upstream + net.JoinHostPort(ip, port)},
	})
}
