package vpcaccess

import (
	"slices"
	"strings"
	"testing"

	pb "cloud.google.com/go/vpcaccess/apiv1/vpcaccesspb"
)

func TestConnectorID(t *testing.T) {
	for _, tc := range []struct {
		id string
		ok bool
	}{
		{"ab", true}, {"a-1", true}, {strings.Repeat("a", 25), true},
		{"a", false}, {"1bc", false}, {"ab-", false}, {"a_b", false}, {"Ab", false}, {strings.Repeat("a", 26), false},
	} {
		if got := connectorID.MatchString(tc.id); got != tc.ok {
			t.Errorf("connector ID %q accepted = %t", tc.id, got)
		}
	}
}

func TestConnectorDefaults(t *testing.T) {
	for _, tc := range []struct {
		name          string
		input         *pb.Connector
		min, max      int32
		subnetProject string
	}{
		{"default", &pb.Connector{Network: "default", IpCidrRange: "10.0.0.0/28"}, 2, 10, ""},
		{"instances", &pb.Connector{Network: "default", IpCidrRange: "10.0.0.0/28", MinInstances: 3, MaxInstances: 5}, 3, 5, ""},
		{"throughput", &pb.Connector{Network: "default", IpCidrRange: "10.0.0.0/28", MinThroughput: 300, MaxThroughput: 500}, 3, 5, ""},
		{"subnet default", &pb.Connector{Subnet: &pb.Connector_Subnet{Name: "subnet"}}, 2, 10, "test-project"},
		{"shared subnet", &pb.Connector{Subnet: &pb.Connector_Subnet{Name: "subnet", ProjectId: "host-project"}, MachineType: "e2-standard-4"}, 2, 10, "host-project"},
		{"both", &pb.Connector{Subnet: &pb.Connector_Subnet{Name: "subnet"}, Network: "default", IpCidrRange: "10.0.0.0/28"}, 0, 0, ""},
		{"empty subnet", &pb.Connector{Subnet: &pb.Connector_Subnet{}}, 0, 0, ""},
		{"missing network", &pb.Connector{IpCidrRange: "10.0.0.0/28"}, 0, 0, ""},
		{"non IPv4", &pb.Connector{Network: "default", IpCidrRange: "abcd::/28"}, 0, 0, ""},
		{"invalid range", &pb.Connector{Network: "default", IpCidrRange: "10.0.0.0/24"}, 0, 0, ""},
		{"non network address", &pb.Connector{Network: "default", IpCidrRange: "10.0.0.1/28"}, 0, 0, ""},
		{"invalid machine", &pb.Connector{Network: "default", IpCidrRange: "10.0.0.0/28", MachineType: "n1-standard-1"}, 0, 0, ""},
		{"invalid instances", &pb.Connector{Network: "default", IpCidrRange: "10.0.0.0/28", MaxInstances: 11}, 0, 0, ""},
		{"invalid throughput", &pb.Connector{Network: "default", IpCidrRange: "10.0.0.0/28", MinThroughput: 250}, 0, 0, ""},
		{"incompatible throughput", &pb.Connector{Network: "default", IpCidrRange: "10.0.0.0/28", MinThroughput: 300, MinInstances: 2}, 0, 0, ""},
		{"inverted scaling", &pb.Connector{Network: "default", IpCidrRange: "10.0.0.0/28", MinInstances: 4, MaxInstances: 3}, 0, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantValid := tc.min != 0
			machine := tc.input.MachineType
			if machine == "" {
				machine = "e2-micro"
			}
			err := connectorDefaults(tc.input, "test-project")
			if (err == nil) != wantValid {
				t.Fatalf("connectorDefaults: %v", err)
			}
			if c := tc.input; wantValid && (c.MinInstances != tc.min || c.MinThroughput != tc.min*100 ||
				c.MaxInstances != tc.max || c.MaxThroughput != tc.max*100 || c.GetSubnet().GetProjectId() != tc.subnetProject ||
				c.MachineType != machine || c.State != pb.Connector_READY || !slices.Equal(c.ConnectedProjects, []string{"test-project"})) {
				t.Errorf("connector defaults: %v", c)
			}
		})
	}
}
