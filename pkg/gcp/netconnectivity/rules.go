package netconnectivity

import (
	"regexp"
	"strings"

	pb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

var resourceID = regexp.MustCompile(`^[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

func validatePolicy(p *pb.ServiceConnectionPolicy) error {
	if strings.TrimSpace(p.Network) == "" || strings.TrimSpace(p.ServiceClass) == "" {
		return status.Error(codes.InvalidArgument, "Specify a network and serviceClass for the service connection policy.")
	}
	if p.Infrastructure != pb.Infrastructure_INFRASTRUCTURE_UNSPECIFIED && p.Infrastructure != pb.Infrastructure_PSC {
		return status.Error(codes.InvalidArgument, "The infrastructure must be PSC.")
	}
	subnets := p.GetPscConfig().GetSubnetworks()
	if len(subnets) == 0 {
		return status.Error(codes.InvalidArgument, "Specify at least one subnetwork in pscConfig.subnetworks.")
	}
	for _, subnet := range subnets {
		if strings.TrimSpace(subnet) == "" {
			return status.Error(codes.InvalidArgument, "Each pscConfig.subnetworks entry must name a subnetwork.")
		}
	}
	if p.GetPscConfig().GetLimit() < 0 {
		return status.Error(codes.InvalidArgument, "pscConfig.limit must be nonnegative.")
	}
	return nil
}

func networkKey(network, project string) string {
	for _, prefix := range []string{"https://www.googleapis.com/compute/v1/", "https://compute.googleapis.com/compute/v1/", "//compute.googleapis.com/"} {
		network = strings.TrimPrefix(network, prefix)
	}
	if !strings.Contains(network, "/") {
		return "projects/" + project + "/global/networks/" + network
	}
	numberPrefix := "projects/" + gcplocal.ProjectNumber(project) + "/"
	if suffix, ok := strings.CutPrefix(network, numberPrefix); ok {
		return "projects/" + project + "/" + suffix
	}
	return network
}
