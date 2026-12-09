package compute

import (
	computeapi "cloud.google.com/go/compute/apiv1"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/containers"
)

func dockerLBGroup(t *testing.T) (vmClientEnv, string) {
	t.Helper()
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to run Compute VMs in Docker")
	}
	docker := &containers.Docker{}
	if err := docker.Available(t.Context()); err != nil {
		t.Fatal(err)
	}
	logs := make(vmTestLogs, 20)
	e := newVMClientEnv(t, VMOptions{Runtime: docker, Logs: logs})
	for _, name := range []string{"web-one", "web-two"} {
		instance := testVM(name)
		instance.Metadata.Items = append(instance.Metadata.Items, &computepb.Items{Key: proto.String("gcp-local-publish-ports"), Value: proto.String("80/udp")})
		instance.Metadata.Items[0].Value = proto.String(`#!/bin/sh
perl -MIO::Socket::INET -e '
  $| = 1;
  $server = IO::Socket::INET->new(LocalPort => 80, Listen => 10, ReuseAddr => 1) or die $!;
  print "HTTP ready\n";
  while ($client = $server->accept()) {
    while (<$client>) { last if /^\r?\n$/; }
    print $client "HTTP/1.1 200 OK\r\nContent-Length: 7\r\nConnection: close\r\n\r\n", $ARGV[0];
    close($client);
  }
' ` + name + ` &
perl -MIO::Socket::INET -e '
  $| = 1;
  $socket = IO::Socket::INET->new(LocalPort => 80, Proto => "udp") or die $!;
  print "UDP ready
";
  while ($peer = $socket->recv($message, 512)) { $socket->send($message, 0, $peer); }
' &
`)
		e.insert(t, instance)
		t.Cleanup(func() {
			_, err := e.instances.Delete(e.ctx, &computepb.DeleteInstanceRequest{Project: project, Zone: vmTestZone, Instance: name})
			if err != nil {
				t.Error(err)
			}
		})
	}
	e.clock.step(t, e.svc, 2*vmStageDuration)
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	for ready := 0; ready < 4; {
		select {
		case entry := <-logs:
			if entry.GetTextPayload() == "HTTP ready" || entry.GetTextPayload() == "UDP ready" {
				ready++
			} else {
				t.Log(entry.GetTextPayload())
			}
		case <-deadline.C:
			t.Fatal("VM workloads did not report ready")
		}
	}
	group := addLBGroup(t, e, "web-group", "web-one", "web-two")
	return e, group
}

func TestVMInstanceGroupLoadBalancerDocker(t *testing.T) {
	e, group := dockerLBGroup(t)

	backend := addLBBackend(t, e.svc, "web-backend", group, addLBCheck(t, e.svc), false)
	for range 2 {
		e.clock.step(t, e.svc, 2*time.Second)
	}
	lb := addLB(t, e.svc, &computepb.UrlMap{Name: proto.String("docker-web"), DefaultService: &backend})
	got := map[string]int{}
	for range 4 {
		resp, body := get(t, lb+"/", "", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("backend returned %d: %s", resp.StatusCode, body)
		}
		got[body]++
	}
	if got["web-one"] != 2 || got["web-two"] != 2 {
		t.Fatalf("backend responses = %v", got)
	}
}

func TestPassthroughNetworkLoadBalancerDocker(t *testing.T) {
	e, group := dockerLBGroup(t)
	const region = "europe-west1"
	const name = "passthrough"
	checks := testValue[*computeapi.RegionHealthChecksClient](t)(computeapi.NewRegionHealthChecksRESTClient(e.ctx, e.opts...))
	defer checks.Close()
	wait(t)(checks.Insert(e.ctx, &computepb.InsertRegionHealthCheckRequest{Project: project, Region: region,
		HealthCheckResource: &computepb.HealthCheck{Name: proto.String(name), HealthyThreshold: proto.Int32(1), TcpHealthCheck: &computepb.TCPHealthCheck{Port: proto.Int32(80)}},
	}))
	backends := testValue[*computeapi.RegionBackendServicesClient](t)(computeapi.NewRegionBackendServicesRESTClient(e.ctx, e.opts...))
	defer backends.Close()
	wait(t)(backends.Insert(e.ctx, &computepb.InsertRegionBackendServiceRequest{Project: project, Region: region, BackendServiceResource: &computepb.BackendService{
		Name: proto.String(name), Protocol: proto.String("TCP"), LoadBalancingScheme: proto.String("EXTERNAL"), SessionAffinity: proto.String("CLIENT_IP"),
		HealthChecks: []string{"regions/" + region + "/healthChecks/" + name},
		Backends:     []*computepb.Backend{{Group: &group, BalancingMode: proto.String("CONNECTION")}},
	}}))
	rules := testValue[*computeapi.ForwardingRulesClient](t)(computeapi.NewForwardingRulesRESTClient(e.ctx, e.opts...))
	defer rules.Close()
	wait(t)(rules.Insert(e.ctx, &computepb.InsertForwardingRuleRequest{Project: project, Region: region, ForwardingRuleResource: &computepb.ForwardingRule{
		Name: proto.String(name), BackendService: proto.String("regions/" + region + "/backendServices/" + name), Ports: []string{"80"},
	}}))
	e.clock.step(t, e.svc, time.Second)
	endpoint := strings.Replace((&env{t: t, svc: e.svc}).lbURL(name), "tcp://", "http://", 1)
	resp, first := get(t, endpoint+"/", "", nil)
	if resp.StatusCode != http.StatusOK || (first != "web-one" && first != "web-two") {
		t.Fatalf("passthrough response = %d %q", resp.StatusCode, first)
	}
	if _, body := get(t, endpoint+"/", "", nil); body != first {
		t.Fatalf("client affinity changed from %q to %q", first, body)
	}

	wait(t)(rules.Insert(e.ctx, &computepb.InsertForwardingRuleRequest{Project: project, Region: region, ForwardingRuleResource: &computepb.ForwardingRule{
		Name: proto.String("passthrough-udp"), IPProtocol: proto.String("UDP"), BackendService: proto.String("regions/" + region + "/backendServices/" + name), Ports: []string{"80"},
	}}))
	e.clock.step(t, e.svc, time.Second)
	udpEndpoint := strings.TrimPrefix((&env{t: t, svc: e.svc}).lbURL("passthrough-udp"), "udp://")
	conn := testValue[net.Conn](t)(net.DialTimeout("udp", udpEndpoint, 5*time.Second))
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte("datagram")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 32)
	n, err := conn.Read(buf)
	if err != nil || string(buf[:n]) != "datagram" {
		t.Fatalf("UDP response = %q, %v", buf[:n], err)
	}
}
