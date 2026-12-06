package compute

import (
	"net/http"
	"os"
	"testing"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"

	"gcp-local/pkg/containers"
)

func TestVMInstanceGroupLoadBalancerDocker(t *testing.T) {
	if os.Getenv("GCP_LOCAL_DOCKER_TESTS") != "1" {
		t.Skip("set GCP_LOCAL_DOCKER_TESTS=1 to run Compute VMs in Docker")
	}
	docker := &containers.Docker{}
	if err := docker.Available(t.Context()); err != nil {
		t.Fatal(err)
	}
	logs := make(vmTestLogs, 20)
	e := newVMClientEnv(t, VMOptions{Runtime: docker, Logs: logs})
	for _, name := range []string{"web-one", "web-two"} {
		instance := testVM(name)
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
' ` + name + " &\n")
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
	for ready := 0; ready < 2; {
		select {
		case entry := <-logs:
			if entry.GetTextPayload() == "HTTP ready" {
				ready++
			} else {
				t.Log(entry.GetTextPayload())
			}
		case <-deadline.C:
			t.Fatal("VM workloads did not report ready")
		}
	}
	group := addLBGroup(t, e, "web-group", "web-one", "web-two")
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
