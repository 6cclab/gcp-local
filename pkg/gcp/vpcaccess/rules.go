package vpcaccess

import (
	"net/netip"
	"regexp"
	"strings"

	pb "cloud.google.com/go/vpcaccess/apiv1/vpcaccesspb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

var connectorID = regexp.MustCompile(`^[a-z][-a-z0-9]{0,23}[a-z0-9]$`)
var regionID = regexp.MustCompile(`^[a-z][a-z0-9-]*[a-z0-9]$`)

func connectorDefaults(c *pb.Connector, project string) error {
	if c.Subnet != nil {
		if c.Subnet.Name == "" || c.Network != "" || c.IpCidrRange != "" {
			return status.Error(codes.InvalidArgument, "Specify subnet.name, or specify network and ipCidrRange.")
		}
		if c.Subnet.ProjectId == "" {
			c.Subnet.ProjectId = project
		}
	} else {
		prefix, err := netip.ParsePrefix(c.IpCidrRange)
		if c.Network == "" || err != nil || !prefix.Addr().Is4() || prefix.Bits() != 28 || prefix != prefix.Masked() {
			return status.Error(codes.InvalidArgument, "Specify a network and an IPv4 /28 network range.")
		}
	}
	if c.MachineType == "" {
		c.MachineType = "e2-micro"
	}
	switch c.MachineType {
	case "f1-micro", "e2-micro", "e2-standard-4":
	default:
		return status.Error(codes.InvalidArgument, "Use f1-micro, e2-micro, or e2-standard-4 for machineType.")
	}
	var err error
	c.MinInstances, c.MinThroughput, err = scaling(c.MinInstances, c.MinThroughput, 2)
	if err != nil {
		return err
	}
	c.MaxInstances, c.MaxThroughput, err = scaling(c.MaxInstances, c.MaxThroughput, 10)
	if err != nil {
		return err
	}
	if c.MinInstances >= c.MaxInstances {
		return status.Error(codes.InvalidArgument, "Minimum scaling capacity must be less than maximum scaling capacity.")
	}
	c.State = pb.Connector_READY
	c.ConnectedProjects = []string{project}
	return nil
}

// The legacy throughput inputs are expressed in e2-micro equivalents,
// including when the connector runs a different machine type.
func scaling(instances, throughput, defaultInstances int32) (int32, int32, error) {
	const mbpsPerInstance = 100
	if throughput != 0 {
		if throughput < 200 || throughput > 1000 || throughput%mbpsPerInstance != 0 {
			return 0, 0, status.Error(codes.InvalidArgument, "Throughput must be a multiple of 100 Mbps from 200 to 1000.")
		}
		derived := throughput / mbpsPerInstance
		if instances != 0 && instances != derived {
			return 0, 0, status.Error(codes.InvalidArgument, "Instance count and throughput must describe the same scaling capacity.")
		}
		instances = derived
	}
	if instances == 0 {
		instances = defaultInstances
	}
	if instances < 2 || instances > 10 {
		return 0, 0, status.Error(codes.InvalidArgument, "Instance count must be between 2 and 10.")
	}
	return instances, instances * mbpsPerInstance, nil
}

func networkKey(network, project string) string {
	if i := strings.Index(network, "projects/"); i >= 0 {
		name := network[i:]
		numberPrefix := "projects/" + gcplocal.ProjectNumber(project) + "/"
		if suffix, ok := strings.CutPrefix(name, numberPrefix); ok {
			return "projects/" + project + "/" + suffix
		}
		return name
	}
	if network != "" {
		return "projects/" + project + "/global/networks/" + network
	}
	return ""
}
