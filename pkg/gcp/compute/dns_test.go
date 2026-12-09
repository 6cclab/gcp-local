package compute

import (
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	mdns "github.com/miekg/dns"
	gdns "google.golang.org/api/dns/v1"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
	"github.com/6cclab/stackyard/pkg/gcp/dns"
)

func TestDNSFailoverUsesComputeHealth(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)
	e := newVMClientEnv(t, VMOptions{Runtime: &containerstest.Runtime{Handler: func(containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if !healthy.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		})
	}}})
	e.insert(t, testVM("dns-vm"))
	e.clock.step(t, e.svc, 2*vmStageDuration)
	instance := e.get(t, "dns-vm")
	nic := instance.GetNetworkInterfaces()[0]
	if got := e.svc.DNSClientNetwork(net.ParseIP(nic.GetNetworkIP())); got == "" || got != nic.GetNetwork() {
		t.Fatalf("VM source address maps to %q, want %q", got, nic.GetNetwork())
	}

	group := addLBGroup(t, e, "dns-group", "dns-vm")
	backend := addLBBackend(t, e.svc, "dns-backend", group, addLBCheck(t, e.svc), false)
	const name, vip = "dns-frontend", "10.1.2.3"
	testValue[*computepb.Operation](t)(e.svc.urlMaps.insert(project, "", &computepb.UrlMap{Name: proto.String(name), DefaultService: &backend}))
	testValue[*computepb.Operation](t)(e.svc.httpProxies.insert(project, "", &computepb.TargetHttpProxy{
		Name: proto.String(name), UrlMap: proto.String(selfLink(project, "global", "urlMaps", name)),
	}))
	testValue[*computepb.Operation](t)(e.svc.insertRule(project, "", &computepb.ForwardingRule{
		Name: proto.String(name), IPAddress: proto.String(vip), LoadBalancingScheme: proto.String("INTERNAL_MANAGED"),
		Target: proto.String(selfLink(project, "global", "targetHttpProxies", name)),
	}))

	zone := testValue[*dns.Service](t)(dns.Open(t.TempDir(), e.clock.now))
	t.Cleanup(func() { _ = zone.Close() })
	zone.Configure(dns.Options{
		Random: func() float64 { return .5 },
		LoadBalancerHealthy: func(target dns.LoadBalancerTarget) bool {
			return e.svc.DNSLoadBalancerHealthy(target.Project, target.Region, target.IPAddress, target.Port, target.IPProtocol, target.NetworkURL)
		},
	})
	server := httptest.NewServer(zone.Handler())
	t.Cleanup(server.Close)
	api := testValue[*gdns.Service](t)(gdns.NewService(t.Context(), option.WithEndpoint(server.URL+"/"), option.WithoutAuthentication()))
	testValue[*gdns.ManagedZone](t)(api.ManagedZones.Create(project, &gdns.ManagedZone{Name: "example", DnsName: "example.test."}).Do())
	record := &gdns.ResourceRecordSet{Name: "lb.example.test.", Type: "A", Ttl: 30,
		RoutingPolicy: &gdns.RRSetRoutingPolicy{PrimaryBackup: &gdns.RRSetRoutingPolicyPrimaryBackupPolicy{
			PrimaryTargets:   &gdns.RRSetRoutingPolicyHealthCheckTargets{InternalLoadBalancers: []*gdns.RRSetRoutingPolicyLoadBalancerTarget{{IpAddress: vip, Port: "80", IpProtocol: "tcp"}}},
			BackupGeoTargets: &gdns.RRSetRoutingPolicyGeoPolicy{Items: []*gdns.RRSetRoutingPolicyGeoPolicyGeoPolicyItem{{Location: "us-central1", Rrdatas: []string{"192.0.2.10"}}}},
		}},
	}
	testValue[*gdns.Change](t)(api.Changes.Create(project, "example", &gdns.Change{Additions: []*gdns.ResourceRecordSet{record}}).Do())

	pc := testValue[net.PacketConn](t)(net.ListenPacket("udp", "127.0.0.1:0"))
	stop := testValue[func() error](t)(zone.ServeUDP(pc))
	t.Cleanup(func() { _ = stop() })
	check := func(want string) {
		t.Helper()
		q := new(mdns.Msg).SetQuestion(record.Name, mdns.TypeA)
		resp, _, err := (&mdns.Client{Timeout: time.Second}).Exchange(q, pc.LocalAddr().String())
		if err != nil || len(resp.Answer) != 1 || resp.Answer[0].(*mdns.A).A.String() != want {
			t.Fatalf("DNS answer: %v, %v, want %s", resp, err, want)
		}
	}
	for range 2 {
		e.clock.step(t, e.svc, 2*time.Second)
	}
	check(vip)
	healthy.Store(false)
	for range 2 {
		e.clock.step(t, e.svc, 2*time.Second)
	}
	check("192.0.2.10")
}
