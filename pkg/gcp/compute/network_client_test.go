package compute

import (
	"errors"
	"net/netip"
	"testing"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/proto"
)

func TestAutoSubnetTable(t *testing.T) {
	if len(autoSubnetOctet) != len(regionZones) || autoSubnetOctet["us-central1"] != 128 || autoSubnetOctet["europe-west1"] != 132 || autoSubnetOctet["asia-northeast1"] != 146 {
		t.Fatal("Auto-mode range table differs from the published regions or sample ranges")
	}
	used := make(map[uint8]string)
	for region := range regionZones {
		octet := autoSubnetOctet[region]
		if octet < 128 || used[octet] != "" {
			t.Errorf("%s has invalid or duplicate auto-mode range, octet %d", region, octet)
		}
		used[octet] = region
	}
}

func TestSubnetOverlap(t *testing.T) {
	candidate := &computepb.Subnetwork{Name: proto.String("new"), IpCidrRange: proto.String("10.1.0.0/24"),
		SecondaryIpRanges: []*computepb.SubnetworkSecondaryRange{{IpCidrRange: proto.String("10.2.0.0/24")}}}
	for _, tc := range []struct {
		cidr     string
		conflict bool
	}{{"10.2.0.128/25", true}, {"10.1.0.0/16", true}, {"10.1.1.0/24", false}} {
		other := &computepb.Subnetwork{Name: proto.String("other"), IpCidrRange: proto.String("192.168.0.0/24"),
			SecondaryIpRanges: []*computepb.SubnetworkSecondaryRange{{IpCidrRange: proto.String(tc.cidr)}}}
		if err := checkSubnetOverlap(candidate, []*computepb.Subnetwork{other}); (err != nil) != tc.conflict {
			t.Errorf("%s: %v", tc.cidr, err)
		}
	}
	candidate.SecondaryIpRanges[0].IpCidrRange = proto.String("10.1.0.0/25")
	if err := checkSubnetOverlap(candidate, nil); err == nil {
		t.Fatal("A primary range overlapped its own secondary.")
	}
	private := netip.MustParsePrefix("100.64.0.0/10")
	public := netip.MustParsePrefix("11.1.0.0/24")
	importer, exporter := &computepb.NetworkPeering{}, &computepb.NetworkPeering{}
	if !importsSubnetRange(private, importer, exporter) || importsSubnetRange(public, importer, exporter) {
		t.Fatal("Wrong default peering import behavior.")
	}
	importer.ImportSubnetRoutesWithPublicIp = proto.Bool(true)
	if !importsSubnetRange(public, importer, exporter) {
		t.Fatal("The importer opted in to the public range.")
	}
}

func TestAutoNetworkClient(t *testing.T) {
	e := newVMClientEnv(t, VMOptions{})
	nets, err := computeapi.NewNetworksRESTClient(e.ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer nets.Close()
	subnets, err := computeapi.NewSubnetworksRESTClient(e.ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer subnets.Close()
	_, err = nets.Insert(e.ctx, &computepb.InsertNetworkRequest{Project: project, NetworkResource: &computepb.Network{Name: proto.String("auto"), AutoCreateSubnetworks: proto.Bool(true)}})
	if err != nil {
		t.Fatal(err)
	}
	n, err := nets.Get(e.ctx, &computepb.GetNetworkRequest{Project: project, Network: "auto"})
	if err != nil || len(n.GetSubnetworks()) != len(regionZones) {
		t.Fatalf("Get network = %v, %v", n, err)
	}
	list := subnets.List(e.ctx, &computepb.ListSubnetworksRequest{Project: project, Region: "us-central1"})
	first, err := list.Next()
	if err != nil || first.GetIpCidrRange() != "10.128.0.0/20" {
		t.Fatalf("auto subnet = %v, %v", first, err)
	}
	if _, err := list.Next(); !errors.Is(err, iterator.Done) {
		t.Fatalf("extra subnet: %v", err)
	}
	_, err = nets.SwitchToCustomMode(e.ctx, &computepb.SwitchToCustomModeNetworkRequest{Project: project, Network: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = subnets.Insert(e.ctx, &computepb.InsertSubnetworkRequest{Project: project, Region: "us-central1",
		SubnetworkResource: &computepb.Subnetwork{Name: proto.String("overlap"), Network: n.SelfLink, IpCidrRange: proto.String("10.128.1.0/24")}})
	var googleErr *googleapi.Error
	if !errors.As(err, &googleErr) || googleErr.Code != 400 {
		t.Fatalf("overlapping subnet = %v", err)
	}
	n, err = nets.Get(e.ctx, &computepb.GetNetworkRequest{Project: project, Network: "auto"})
	if err != nil || n.GetAutoCreateSubnetworks() || len(n.GetSubnetworks()) != len(regionZones) {
		t.Fatalf("converted network = %v, %v", n, err)
	}
}

func TestEffectiveFirewallOrder(t *testing.T) {
	p := func(name string) *computepb.FirewallPolicy {
		return &computepb.FirewallPolicy{Name: proto.String(name)}
	}
	for _, classicFirst := range []bool{false, true} {
		order := orderEffectiveFirewalls([]*computepb.FirewallPolicy{p("org"), p("folder")}, []*computepb.FirewallPolicy{p("global")}, []*computepb.FirewallPolicy{p("regional")}, classicFirst)
		for i, name := range []string{"org", "folder", "global", "regional"} {
			priority := int32(i)
			if classicFirst && i >= 2 {
				priority++
			}
			if order[i].policy.GetName() != name || order[i].priority != priority {
				t.Errorf("classicFirst=%t: %s at %d, want %s at %d", classicFirst, order[i].policy.GetName(), order[i].priority, name, priority)
			}
		}
	}
}

func TestInstanceEffectiveFirewallPolicyClient(t *testing.T) {
	e := newVMClientEnv(t, VMOptions{})
	if _, err := e.svc.insertNetwork(project, &computepb.Network{Name: proto.String("workloads")}); err != nil {
		t.Fatal(err)
	}
	network := selfLink(project, "global", "networks", "workloads")
	policies, err := computeapi.NewNetworkFirewallPoliciesRESTClient(e.ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer policies.Close()
	_, err = policies.Insert(e.ctx, &computepb.InsertNetworkFirewallPolicyRequest{Project: project, FirewallPolicyResource: &computepb.FirewallPolicy{Name: proto.String("workload-policy")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = policies.AddRule(e.ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: project, FirewallPolicy: "workload-policy",
		FirewallPolicyRuleResource: &computepb.FirewallPolicyRule{Priority: proto.Int32(100), Action: proto.String("allow"), Match: &computepb.FirewallPolicyRuleMatcher{SrcIpRanges: []string{"10.0.0.0/8"}}}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = policies.AddAssociation(e.ctx, &computepb.AddAssociationNetworkFirewallPolicyRequest{Project: project, FirewallPolicy: "workload-policy",
		FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{Name: proto.String("workloads"), AttachmentTarget: proto.String(network)}})
	if err != nil {
		t.Fatal(err)
	}
	vm := testVM("protected-vm")
	vm.NetworkInterfaces[0].Network = proto.String(network)
	e.insert(t, vm)
	effective, err := e.instances.GetEffectiveFirewalls(e.ctx, &computepb.GetEffectiveFirewallsInstanceRequest{Project: project, Zone: vmTestZone, Instance: "protected-vm", NetworkInterface: "nic0"})
	if err != nil || len(effective.GetFirewallPolicys()) != 1 || effective.GetFirewallPolicys()[0].GetRules()[0].GetPriority() != 100 {
		t.Fatalf("effective firewalls = %v, %v", effective, err)
	}
}

func TestHAVpnClient(t *testing.T) {
	e := newVMClientEnv(t, VMOptions{})
	gateways, err := computeapi.NewVpnGatewaysRESTClient(e.ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer gateways.Close()
	tunnels, err := computeapi.NewVpnTunnelsRESTClient(e.ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer tunnels.Close()
	const region = "europe-west1"
	for _, side := range []string{"east", "west"} {
		if _, err := e.svc.insertNetwork(project, &computepb.Network{Name: proto.String(side), AutoCreateSubnetworks: proto.Bool(false)}); err != nil {
			t.Fatal(err)
		}
		network := selfLink(project, "global", "networks", side)
		if _, err := e.svc.routers.insert(project, region, &computepb.Router{Name: proto.String(side), Network: proto.String(network)}); err != nil {
			t.Fatal(err)
		}
		_, err := gateways.Insert(e.ctx, &computepb.InsertVpnGatewayRequest{Project: project, Region: region,
			VpnGatewayResource: &computepb.VpnGateway{Name: proto.String(side), Network: proto.String(network)}})
		if err != nil {
			t.Fatal(err)
		}
		gw, err := gateways.Get(e.ctx, &computepb.GetVpnGatewayRequest{Project: project, Region: region, VpnGateway: side})
		if err != nil || len(gw.GetVpnInterfaces()) != 2 || gw.GetVpnInterfaces()[0].GetIpAddress() == gw.GetVpnInterfaces()[1].GetIpAddress() {
			t.Fatalf("gateway = %v, %v", gw, err)
		}
	}
	for _, pair := range [][2]string{{"east", "west"}, {"west", "east"}} {
		_, err := tunnels.Insert(e.ctx, &computepb.InsertVpnTunnelRequest{Project: project, Region: region, VpnTunnelResource: &computepb.VpnTunnel{
			Name: proto.String(pair[0]), SharedSecret: proto.String("example-test-secret"),
			VpnGateway:     proto.String(selfLink(project, scopeOf(region), "vpnGateways", pair[0])),
			PeerGcpGateway: proto.String(selfLink(project, scopeOf(region), "vpnGateways", pair[1])),
			Router:         proto.String(selfLink(project, scopeOf(region), "routers", pair[0])),
		}})
		if err != nil {
			t.Fatal(err)
		}
		tunnel, err := tunnels.Get(e.ctx, &computepb.GetVpnTunnelRequest{Project: project, Region: region, VpnTunnel: "east"})
		expected := "FIRST_HANDSHAKE"
		if pair[0] == "west" {
			expected = "ESTABLISHED"
		}
		if err != nil || tunnel.GetStatus() != expected || tunnel.GetSharedSecret() != "" {
			t.Fatalf("tunnel = %v, %v", tunnel, err)
		}
	}
}

func TestSharedVPCClient(t *testing.T) {
	e := newVMClientEnv(t, VMOptions{})
	host := "host-project"
	projects, err := computeapi.NewProjectsRESTClient(e.ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer projects.Close()
	if _, err := e.svc.insertNetwork(host, &computepb.Network{Name: proto.String("shared")}); err != nil {
		t.Fatal(err)
	}
	if _, err := projects.EnableXpnHost(e.ctx, &computepb.EnableXpnHostProjectRequest{Project: host}); err != nil {
		t.Fatal(err)
	}
	if _, err := projects.EnableXpnResource(e.ctx, &computepb.EnableXpnResourceProjectRequest{Project: host,
		ProjectsEnableXpnResourceRequestResource: &computepb.ProjectsEnableXpnResourceRequest{
			XpnResource: &computepb.XpnResourceId{Id: proto.String(project), Type: proto.String("PROJECT")},
		}}); err != nil {
		t.Fatal(err)
	}
	vm := testVM("shared-vm")
	subnet := selfLink(host, "regions/europe-west1", "subnetworks", "shared")
	vm.NetworkInterfaces[0].Subnetwork = proto.String(subnet)
	e.insert(t, vm)
	got := e.get(t, "shared-vm")
	if nic := got.NetworkInterfaces[0]; nic.GetSubnetwork() != subnet || nic.GetNetworkIP() != "10.132.0.2" {
		t.Fatalf("NIC = %v", nic)
	}
}
