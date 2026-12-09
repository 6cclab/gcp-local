package monitoring

import (
	"context"
	"encoding/json"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/local"
)

// UptimeResolver maps an emulator-owned resource to a local address.
type UptimeResolver func(context.Context, string, *monitoredres.MonitoredResource, int32) []string

func (s *Service) SetUptimeResolver(resolve UptimeResolver) {
	s.tickMu.Lock()
	defer s.tickMu.Unlock()
	s.uptimeResolver = resolve
}

func (s *Service) uptimeResources(project string, c *monitoringpb.UptimeCheckConfig) []*monitoredres.MonitoredResource {
	if resource := c.GetMonitoredResource(); resource != nil {
		return []*monitoredres.MonitoredResource{resource}
	}
	group := c.GetResourceGroup()
	if group.GetGroupId() == "" {
		return nil
	}
	name := group.GroupId
	if !strings.HasPrefix(name, "projects/") {
		name = "projects/" + project + "/groups/" + name
	}
	members, err := s.ListGroupMembers(s.ctx, &monitoringpb.ListGroupMembersRequest{Name: name})
	if err != nil {
		return nil
	}
	var resources []*monitoredres.MonitoredResource
	for _, member := range members.Members {
		switch group.GetResourceType() {
		case monitoringpb.GroupResourceType_INSTANCE:
			if member.Type != "gce_instance" {
				continue
			}
		case monitoringpb.GroupResourceType_AWS_ELB_LOAD_BALANCER:
			if member.Type != "aws_elb_load_balancer" {
				continue
			}
		}
		resources = append(resources, member)
	}
	return resources
}

func (s *Service) uptimeAddresses(project string, resource *monitoredres.MonitoredResource, port int32) []string {
	if resource.Type == "servicedirectory_service" {
		labels := resource.Labels
		if labels["project_id"] != "" {
			project = labels["project_id"]
		}
		name := "projects/" + project + "/locations/" + labels["location"] + "/namespaces/" + labels["namespace_name"] + "/services/" + labels["service_name"]
		raw, _ := os.ReadFile(filepath.Join(s.stateDir, "service-directory.json"))
		registry := map[string][]string{}
		_ = json.Unmarshal(raw, &registry)
		return registry[name]
	}
	if s.uptimeResolver != nil {
		if addresses := s.uptimeResolver(s.ctx, project, resource, port); len(addresses) > 0 {
			return addresses
		}
	}
	for _, label := range []string{"host", "address", "ip_address", "hostname", "node_id"} {
		if value := resource.Labels[label]; value != "" {
			return []string{value}
		}
	}
	return nil
}

func uptimeTarget(config *monitoringpb.UptimeCheckConfig, address string) (*monitoringpb.UptimeCheckConfig, string) {
	if local.IsLocalHost(address) {
		return config, address
	}
	target, err := url.Parse(address)
	if err != nil || target.Hostname() == "" {
		target, err = url.Parse("//" + address)
	}
	if err != nil || !local.IsLocalHost(target.Hostname()) || target.User != nil {
		return nil, ""
	}
	if target.Scheme != "" && target.Scheme != "http" && target.Scheme != "https" && target.Scheme != "tcp" {
		return nil, ""
	}
	c := proto.CloneOf(config)
	port, err := strconv.Atoi(target.Port())
	if target.Port() != "" && (err != nil || port < 1 || port > 65535) {
		return nil, ""
	}
	if http := c.GetHttpCheck(); http != nil {
		if target.Scheme == "http" || target.Scheme == "https" {
			http.UseSsl = target.Scheme == "https"
			if port == 0 {
				port = 80
				if http.UseSsl {
					port = 443
				}
			}
		}
		if port > 0 {
			http.Port = int32(port)
		}
		if base := strings.TrimSuffix(target.EscapedPath(), "/"); base != "" {
			http.Path = base + "/" + strings.TrimPrefix(http.Path, "/")
		}
	}
	if tcp := c.GetTcpCheck(); tcp != nil && port > 0 {
		tcp.Port = int32(port)
	}
	return c, target.Hostname()
}

// Localhost aliases use the loopback interface without resolving DNS.
func uptimeDialAddress(address string) string {
	host, port, err := net.SplitHostPort(address)
	if err == nil && strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return net.JoinHostPort("127.0.0.1", port)
	}
	return address
}
