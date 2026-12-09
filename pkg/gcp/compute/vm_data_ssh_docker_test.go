package compute

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"
	kubeWait "k8s.io/apimachinery/pkg/util/wait"

	"github.com/6cclab/stackyard/pkg/containers"
)

func dockerVMEnv(t *testing.T, ctx context.Context) (vmClientEnv, *containers.Docker) {
	t.Helper()
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to run Compute VMs in Docker")
	}
	docker := &containers.Docker{}
	if err := docker.Available(ctx); err != nil {
		t.Fatal(err)
	}
	e := newVMClientEnv(t, VMOptions{Runtime: docker})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		labels := e.svc.vmLabels(project)
		if err := docker.StopAll(ctx, labels); err != nil {
			t.Error(err)
		}
		if err := docker.RemoveVolumes(ctx, labels); err != nil {
			t.Error(err)
		}
	})
	return e, docker
}

func TestVMSnapshotRestoreDocker(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	e, docker := dockerVMEnv(t, ctx)
	disksClient, err := computeapi.NewDisksRESTClient(ctx, e.opts...)
	disks := computeResult(t, disksClient, err)
	defer disks.Close()
	snapshotsClient, err := computeapi.NewSnapshotsRESTClient(ctx, e.opts...)
	snapshots := computeResult(t, snapshotsClient, err)
	defer snapshots.Close()
	imagesClient, err := computeapi.NewImagesRESTClient(ctx, e.opts...)
	images := computeResult(t, imagesClient, err)
	defer images.Close()
	source := testVM("snapshot-source")
	createdDisk, err := disks.Insert(ctx, &computepb.InsertDiskRequest{Project: project, Zone: vmTestZone, DiskResource: &computepb.Disk{
		Name: proto.String("source-data"), SizeGb: proto.Int64(10),
	}})
	computeResult(t, createdDisk, err)
	source.Disks = append(source.Disks, &computepb.AttachedDisk{Source: proto.String("source-data"), DeviceName: proto.String("data")})
	e.insert(t, source)
	e.clock.step(t, e.svc, 2*vmStageDuration)
	vm := e.get(t, source.GetName())
	if vm.GetStatus() != vmRunning {
		t.Fatalf("source VM: %s %s", vm.GetStatus(), vm.GetStatusMessage())
	}
	if _, err := docker.Exec(ctx, e.svc.vmDockerName(vm.GetId()), "sh", "-c", "echo snapshot-content >/mnt/disks/boot/file; echo data-content >/mnt/disks/data/file"); err != nil {
		t.Fatal(err)
	}
	created, err := snapshots.Insert(ctx, &computepb.InsertSnapshotRequest{Project: project, SnapshotResource: &computepb.Snapshot{
		Name: proto.String("with-data"), SourceDisk: vm.Disks[0].Source,
	}})
	computeResult(t, created, err)
	img, err := images.Insert(ctx, &computepb.InsertImageRequest{Project: project, ImageResource: &computepb.Image{
		Name: proto.String("image-from-snapshot"), SourceSnapshot: proto.String("global/snapshots/with-data"),
	}})
	computeResult(t, img, err)
	img, err = images.Insert(ctx, &computepb.InsertImageRequest{Project: project, ImageResource: &computepb.Image{
		Name: proto.String("image-from-disk"), SourceDisk: vm.Disks[1].Source,
	}})
	computeResult(t, img, err)

	for _, spec := range []*computepb.Disk{
		{Name: proto.String("disk-from-snapshot"), SourceSnapshot: proto.String("global/snapshots/with-data")},
		{Name: proto.String("disk-from-image"), SourceImage: proto.String("global/images/image-from-snapshot")},
		{Name: proto.String("restored-data"), SourceImage: proto.String("global/images/image-from-disk")},
	} {
		op, err := disks.Insert(ctx, &computepb.InsertDiskRequest{Project: project, Zone: vmTestZone, DiskResource: spec})
		computeResult(t, op, err)
	}
	for _, name := range []string{"disk-from-snapshot", "disk-from-image"} {
		vm := testVM("vm-" + name)
		vm.Disks[0].InitializeParams = nil
		vm.Disks[0].Source = &name
		if name == "disk-from-image" {
			vm.Disks = append(vm.Disks, &computepb.AttachedDisk{Source: proto.String("restored-data"), DeviceName: proto.String("data")})
		}
		e.insert(t, vm)
		e.clock.step(t, e.svc, 2*vmStageDuration)
		restored := e.get(t, vm.GetName())
		if restored.GetStatus() != vmRunning {
			t.Fatalf("restored VM: %s %s", restored.GetStatus(), restored.GetStatusMessage())
		}
		out, err := docker.Exec(ctx, e.svc.vmDockerName(restored.GetId()), "cat", "/mnt/disks/boot/file")
		if err != nil || string(out) != "snapshot-content\n" {
			t.Fatalf("%s content = %q, %v", name, out, err)
		}
		if name == "disk-from-image" {
			out, err := docker.Exec(ctx, e.svc.vmDockerName(restored.GetId()), "cat", "/mnt/disks/data/file")
			if err != nil || string(out) != "data-content\n" {
				t.Fatalf("restored data disk = %q, %v", out, err)
			}
		}
	}
}

func TestVMMetadataSSHDocker(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	e, _ := dockerVMEnv(t, ctx)
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	vm := testVM("ssh-vm")
	vm.Metadata.Items = append(vm.Metadata.Items,
		&computepb.Items{Key: proto.String(vmSSHMetadata), Value: proto.String("true")})
	e.insert(t, vm)
	e.clock.step(t, e.svc, 2*vmStageDuration)
	started := e.get(t, vm.GetName())
	metadata := started.Metadata
	metadata.Items = append(metadata.Items, &computepb.Items{Key: proto.String("ssh-keys"),
		Value: proto.String("gcpuser:" + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))) + " gcpuser")})
	op, err := e.instances.SetMetadata(ctx, &computepb.SetMetadataInstanceRequest{Project: project, Zone: vmTestZone, Instance: vm.GetName(), MetadataResource: metadata})
	computeResult(t, op, err)
	address, err := e.svc.SSHAddress(ctx, project, vmTestZone, vm.GetName())
	if err != nil {
		t.Fatal(err)
	}
	config := &ssh.ClientConfig{User: "gcpuser", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 2 * time.Second}
	var last error
	err = kubeWait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		conn, err := (&net.Dialer{Timeout: config.Timeout}).DialContext(ctx, "tcp", address)
		if err != nil {
			last = err
			return false, nil
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(config.Timeout))
		clientConn, channels, requests, err := ssh.NewClientConn(conn, address, config)
		if err != nil {
			last = err
			return false, nil
		}
		client := ssh.NewClient(clientConn, channels, requests)
		defer client.Close()
		session, err := client.NewSession()
		if err != nil {
			return false, err
		}
		defer session.Close()
		out, err := session.Output("id -un")
		if err == nil && strings.TrimSpace(string(out)) != config.User {
			t.Fatalf("SSH user = %q", out)
		}
		return err == nil, err
	})
	if err != nil {
		serial, _ := e.instances.GetSerialPortOutput(e.ctx, &computepb.GetSerialPortOutputInstanceRequest{
			Project: project, Zone: vmTestZone, Instance: vm.GetName(), Port: proto.Int32(1),
		})
		t.Fatalf("SSH %s: %v (last error: %v)\n%s", address, err, last, serial.GetContents())
	}
}
