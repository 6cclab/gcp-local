package netconnectivity

import (
	"testing"

	pb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"google.golang.org/protobuf/proto"
)

func TestPolicyRules(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*pb.ServiceConnectionPolicy)
		valid bool
	}{
		{"required fields", func(*pb.ServiceConnectionPolicy) {}, true},
		{"PSC", func(p *pb.ServiceConnectionPolicy) { p.Infrastructure = pb.Infrastructure_PSC }, true},
		{"no network", func(p *pb.ServiceConnectionPolicy) { p.Network = "" }, false},
		{"no service class", func(p *pb.ServiceConnectionPolicy) { p.ServiceClass = "" }, false},
		{"no PSC config", func(p *pb.ServiceConnectionPolicy) { p.PscConfig = nil }, false},
		{"no subnets", func(p *pb.ServiceConnectionPolicy) { p.PscConfig.Subnetworks = nil }, false},
		{"empty subnet", func(p *pb.ServiceConnectionPolicy) { p.PscConfig.Subnetworks = []string{""} }, false},
		{"invalid infrastructure", func(p *pb.ServiceConnectionPolicy) { p.Infrastructure = 99 }, false},
		{"negative limit", func(p *pb.ServiceConnectionPolicy) { p.PscConfig.Limit = proto.Int64(-1) }, false},
		{"zero limit", func(p *pb.ServiceConnectionPolicy) { p.PscConfig.Limit = proto.Int64(0) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &pb.ServiceConnectionPolicy{Network: "projects/test-project/global/networks/default", ServiceClass: "google-cloud-sql",
				PscConfig: &pb.ServiceConnectionPolicy_PscConfig{Subnetworks: []string{"projects/test-project/regions/us-central1/subnetworks/psc"}}}
			tc.edit(p)
			if err := validatePolicy(p); (err == nil) != tc.valid {
				t.Errorf("validatePolicy: %v", err)
			}
		})
	}
}

func TestNetworkKey(t *testing.T) {
	const name = "projects/test-project/global/networks/default"
	for _, input := range []string{"default", name, "https://www.googleapis.com/compute/v1/" + name, "//compute.googleapis.com/" + name} {
		if got := networkKey(input, "test-project"); got != name {
			t.Errorf("networkKey(%q) = %q, want %q", input, got, name)
		}
	}
}
