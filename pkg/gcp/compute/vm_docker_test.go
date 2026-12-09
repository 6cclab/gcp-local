package compute

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/containers"
)

type vmTestLogs chan *loggingpb.LogEntry

func (l vmTestLogs) Write(entries ...*loggingpb.LogEntry) {
	for _, entry := range entries {
		select {
		case l <- entry:
		default:
		}
	}
}

func TestVMStartupDocker(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to run Compute VMs in Docker")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	docker := &containers.Docker{}
	if err := docker.Available(ctx); err != nil {
		t.Fatal(err)
	}
	logs := make(vmTestLogs, 20)
	e := newVMClientEnv(t, VMOptions{Runtime: docker, Logs: logs})
	vm := testVM("docker-vm")
	vm.Metadata.Items[0].Value = proto.String(`#!/bin/bash
set -eu
echo started > /mnt/disks/boot/startup
host=${GCE_METADATA_HOST%:*}
port=${GCE_METADATA_HOST##*:}
exec 3<>"/dev/tcp/$host/$port"
printf 'GET /computeMetadata/v1/instance/service-accounts/default/token HTTP/1.1\r\nHost: %s\r\nMetadata-Flavor: Google\r\nConnection: close\r\n\r\n' "$GCE_METADATA_HOST" >&3
response=$(cat <&3)
case "$response" in
  *gcp-local-token-*) echo 'startup received metadata token' ;;
  *) echo "metadata returned no token"; exit 1 ;;
esac
`)
	e.insert(t, vm)
	t.Cleanup(func() {
		_, err := e.instances.Delete(e.ctx, &computepb.DeleteInstanceRequest{Project: project, Zone: vmTestZone, Instance: vm.GetName()})
		if err != nil {
			t.Error(err)
		}
	})
	e.clock.step(t, e.svc, 2*vmStageDuration)
	started := e.get(t, vm.GetName())
	if started.GetStatus() != vmRunning {
		t.Fatalf("VM status = %s, %s", started.GetStatus(), started.GetStatusMessage())
	}
	const marker = "startup received metadata token"
	for {
		select {
		case entry := <-logs:
			if entry.GetTextPayload() == marker {
				if entry.GetResource().GetType() != "gce_instance" {
					t.Fatalf("log resource = %v", entry.GetResource())
				}
				goto logged
			}
			t.Log(entry.GetTextPayload())
		case <-ctx.Done():
			t.Fatal("startup script did not report receiving a metadata token")
		}
	}

logged:
	out, err := exec.CommandContext(ctx, "docker", "exec", e.svc.vmDockerName(started.GetId()), "cat", "/mnt/disks/boot/startup").CombinedOutput()
	if err != nil || string(out) != "started\n" {
		t.Fatalf("startup file: %s, %v", out, err)
	}
	serial, err := e.instances.GetSerialPortOutput(ctx, &computepb.GetSerialPortOutputInstanceRequest{
		Project: project, Zone: vmTestZone, Instance: vm.GetName(), Port: proto.Int32(1),
	})
	if err != nil || !strings.Contains(serial.GetContents(), marker) {
		t.Fatalf("serial = %v, %v", serial, err)
	}
}
