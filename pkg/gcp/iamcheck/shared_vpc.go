package iamcheck

import (
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

func (g *Guard) checkSharedVPCUse(p Principal, in proto.Message) error {
	var project string
	var nics []*computepb.NetworkInterface
	switch r := in.(type) {
	case *computepb.InsertInstanceRequest:
		project, nics = r.GetProject(), r.GetInstanceResource().GetNetworkInterfaces()
	case *computepb.AddNetworkInterfaceInstanceRequest:
		project, nics = r.GetProject(), []*computepb.NetworkInterface{r.GetNetworkInterfaceResource()}
	default:
		return nil
	}
	for _, nic := range nics {
		path := nic.GetSubnetwork()
		if _, relative, ok := strings.Cut(path, "/compute/"); ok {
			_, path, _ = strings.Cut(relative, "/")
		}
		parts := strings.Split(path, "/")
		if len(parts) == 6 && parts[0] == "projects" && parts[4] == "subnetworks" && parts[1] != project {
			if e := g.Check(p, "compute.subnetworks.use", path, []string{"subnetworks"}); e != nil {
				return e.GRPC()
			}
		}
	}
	return nil
}
