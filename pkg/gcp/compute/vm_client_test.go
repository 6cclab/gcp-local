package compute

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/iam"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
)

const vmTestZone = "europe-west1-b"

type vmTestClock struct{ nanos atomic.Int64 }

func (c *vmTestClock) now() time.Time { return time.Unix(0, c.nanos.Load()) }

func (c *vmTestClock) step(t *testing.T, s *Service, d time.Duration) {
	t.Helper()
	c.nanos.Add(d.Nanoseconds())
	if err := s.Tick(); err != nil {
		t.Fatal(err)
	}
}

type fakeVMRuntime struct {
	starts     []containers.Container
	scripts    []string
	urlScripts []string
	stops      []string
}

func (f *fakeVMRuntime) Start(_ context.Context, c containers.Container) (string, error) {
	f.starts = append(f.starts, c)
	for path, target := range c.Mounts {
		if target == vmStartupMount {
			script, _ := os.ReadFile(filepath.Join(path, "10-startup-script"))
			f.scripts = append(f.scripts, string(script))
			script, _ = os.ReadFile(filepath.Join(path, "20-startup-script-url"))
			f.urlScripts = append(f.urlScripts, string(script))
		}
	}
	io.WriteString(c.Stdout, "startup output\n")
	return "", nil
}
func (f *fakeVMRuntime) Stop(_ context.Context, name string) error {
	f.stops = append(f.stops, name)
	return nil
}

type vmClientEnv struct {
	svc       *Service
	clock     *vmTestClock
	ctx       context.Context
	opts      []option.ClientOption
	instances *computeapi.InstancesClient
}

func newVMClientEnv(t *testing.T, vm VMOptions) vmClientEnv {
	t.Helper()
	clock := &vmTestClock{}
	clock.nanos.Store(time.Date(2025, 5, 20, 12, 0, 0, 0, time.UTC).UnixNano())
	root := t.TempDir()
	accounts, err := iam.Open(root, clock.now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { accounts.Close() })
	vm.Account = accounts.Account
	if vm.Tokens == nil {
		vm.Tokens = iamcheck.NewTokens(clock.now, nil)
	}
	svc, err := Open(root, Options{Now: clock.now, VM: vm})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	h, err := svc.Handler()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	ctx := context.Background()
	opts := []option.ClientOption{option.WithEndpoint(server.URL), option.WithoutAuthentication()}
	instances, err := computeapi.NewInstancesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { instances.Close() })
	return vmClientEnv{svc, clock, ctx, opts, instances}
}

func testVM(name string) *computepb.Instance {
	return &computepb.Instance{
		Name: proto.String(name), MachineType: proto.String("e2-micro"),
		Disks: []*computepb.AttachedDisk{{
			Boot:             proto.Bool(true),
			InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")},
		}},
		NetworkInterfaces: []*computepb.NetworkInterface{{AccessConfigs: []*computepb.AccessConfig{{}}}},
		Metadata:          &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("startup-script"), Value: proto.String("#!/bin/sh\necho starting")}}},
		ServiceAccounts:   []*computepb.ServiceAccount{{Email: proto.String("default"), Scopes: []string{"https://www.googleapis.com/auth/cloud-platform"}}},
	}
}

func (e vmClientEnv) insert(t *testing.T, body *computepb.Instance) *computeapi.Operation {
	t.Helper()
	op, err := e.instances.Insert(e.ctx, &computepb.InsertInstanceRequest{Project: project, Zone: vmTestZone, InstanceResource: body})
	if err != nil || op.Done() {
		t.Fatalf("insert VM operation = %v, %v", op, err)
	}
	return op
}

func (e vmClientEnv) get(t *testing.T, name string) *computepb.Instance {
	t.Helper()
	vm, err := e.instances.Get(e.ctx, &computepb.GetInstanceRequest{Project: project, Zone: vmTestZone, Instance: name})
	if err != nil {
		t.Fatal(err)
	}
	return vm
}

func TestVMInstancesAndDisksREST(t *testing.T) {
	runtime := &fakeVMRuntime{}
	e := newVMClientEnv(t, VMOptions{Runtime: runtime, ReadObject: func(bucket, object string, generation int64) (io.ReadCloser, int64, error) {
		if bucket != "vm-scripts" || object != "example/start.sh" || generation != 0 {
			return nil, 0, fmt.Errorf("unexpected Storage object %s/%s/%d", bucket, object, generation)
		}
		return io.NopCloser(strings.NewReader("echo from storage")), 17, nil
	}})
	ctx := e.ctx
	disks, err := computeapi.NewDisksRESTClient(ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer disks.Close()
	snapshots, err := computeapi.NewSnapshotsRESTClient(ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshots.Close()

	body := testVM("vm-test")
	body.Metadata.Items = append(body.Metadata.Items,
		&computepb.Items{Key: proto.String("startup-script-url"), Value: proto.String("gs://vm-scripts/example/start.sh")},
		&computepb.Items{Key: proto.String("enable-guest-attributes"), Value: proto.String("TRUE")},
	)
	created := e.insert(t, body)
	checkState := func(want string) {
		t.Helper()
		if got := e.get(t, "vm-test").GetStatus(); got != want {
			t.Fatalf("status = %q, want %q", got, want)
		}
	}
	checkState(vmProvisioning)
	e.clock.step(t, e.svc, vmStageDuration)
	checkState(vmStaging)
	e.clock.step(t, e.svc, vmStageDuration)
	checkState(vmRunning)
	waitOp(t, created, nil)
	vm := e.get(t, "vm-test")
	nic := vm.GetNetworkInterfaces()[0]
	if nic.GetNetworkIP() == "" || nic.GetAccessConfigs()[0].GetNatIP() != "127.0.0.1" {
		t.Fatalf("network interface = %v", nic)
	}
	if len(runtime.starts) != 1 {
		t.Fatalf("started %d containers", len(runtime.starts))
	}
	container := runtime.starts[0]
	if container.Image != "debian:12" || container.User != "0:0" || !container.Unpublished ||
		len(runtime.scripts) != 1 || runtime.scripts[0] != "#!/bin/sh\necho starting" || runtime.urlScripts[0] != "echo from storage" || len(container.Mounts) != 2 {
		t.Fatalf("container = %+v", container)
	}
	host, port, err := net.SplitHostPort(container.Env["GCE_METADATA_HOST"])
	if err != nil || host != "host.docker.internal" {
		t.Fatalf("metadata host = %q, %v", host, err)
	}
	metadata := func(path, flavor string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+port+metadataRoot+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Metadata-Flavor", flavor)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, string(body)
	}
	if code, _ := metadata("instance/id", ""); code != http.StatusForbidden {
		t.Fatalf("metadata without flavor = %d", code)
	}
	if code, text := metadata("instance/id", "Google"); code != http.StatusOK || text != fmt.Sprint(vm.GetId()) {
		t.Fatalf("instance metadata = %d %q", code, text)
	}
	if code, text := metadata("instance/service-accounts/default/token", "Google"); code != http.StatusOK || !strings.Contains(text, "gcp-local-token-") {
		t.Fatalf("metadata token = %d %s", code, text)
	}
	guestURL := "http://127.0.0.1:" + port + metadataRoot + "instance/guest-attributes/startup/status"
	req, err := http.NewRequest(http.MethodPut, guestURL, strings.NewReader("ready"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Metadata-Flavor", "Google")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("write guest attribute: HTTP %d", res.StatusCode)
	}
	guest, err := e.instances.GetGuestAttributes(ctx, &computepb.GetGuestAttributesInstanceRequest{
		Project: project, Zone: vmTestZone, Instance: "vm-test", QueryPath: proto.String("startup/"),
	})
	if err != nil || len(guest.GetQueryValue().GetItems()) != 1 || guest.GetQueryValue().GetItems()[0].GetValue() != "ready" {
		t.Fatalf("guest attributes = %v, %v", guest, err)
	}
	serial, err := e.instances.GetSerialPortOutput(ctx, &computepb.GetSerialPortOutputInstanceRequest{Project: project, Zone: vmTestZone, Instance: "vm-test"})
	if err != nil || serial.GetContents() != "startup output\n" || serial.GetNext() != 15 {
		t.Fatalf("serial = %v, %v", serial, err)
	}

	boot, err := disks.Get(ctx, &computepb.GetDiskRequest{Project: project, Zone: vmTestZone, Disk: "vm-test"})
	if err != nil || boot.GetSizeGb() != 10 || len(boot.Users) != 1 {
		t.Fatalf("boot disk = %v, %v", boot, err)
	}
	if _, err := disks.Delete(ctx, &computepb.DeleteDiskRequest{Project: project, Zone: vmTestZone, Disk: "vm-test"}); httpCode(err) != http.StatusBadRequest && httpCode(err) != http.StatusPreconditionFailed {
		t.Fatalf("delete attached disk = %v", err)
	}
	wait(t)(disks.CreateSnapshot(ctx, &computepb.CreateSnapshotDiskRequest{Project: project, Zone: vmTestZone, Disk: "vm-test", SnapshotResource: &computepb.Snapshot{Name: proto.String("vm-copy")}}))
	snap, err := snapshots.Get(ctx, &computepb.GetSnapshotRequest{Project: project, Snapshot: "vm-copy"})
	if err != nil || snap.GetSourceDisk() != boot.GetSelfLink() || snap.GetDiskSizeGb() != 10 {
		t.Fatalf("snapshot = %v, %v", snap, err)
	}

	wait(t)(e.instances.SetMetadata(ctx, &computepb.SetMetadataInstanceRequest{
		Project: project, Zone: vmTestZone, Instance: "vm-test",
		MetadataResource: &computepb.Metadata{Fingerprint: vm.Metadata.Fingerprint, Items: []*computepb.Items{{Key: proto.String("startup-script"), Value: proto.String("echo second start")}}},
	}))
	_, err = e.instances.SetMetadata(ctx, &computepb.SetMetadataInstanceRequest{Project: project, Zone: vmTestZone, Instance: "vm-test", MetadataResource: vm.Metadata})
	if httpCode(err) != http.StatusPreconditionFailed {
		t.Fatalf("stale metadata fingerprint: %v", err)
	}
	stopped, err := e.instances.Stop(ctx, &computepb.StopInstanceRequest{Project: project, Zone: vmTestZone, Instance: "vm-test"})
	if err != nil || stopped.Done() {
		t.Fatalf("stop VM operation = %v, %v", stopped, err)
	}
	checkState(vmStopping)
	e.clock.step(t, e.svc, vmStageDuration)
	checkState(vmTerminated)
	waitOp(t, stopped, nil)
	started, err := e.instances.Start(ctx, &computepb.StartInstanceRequest{Project: project, Zone: vmTestZone, Instance: "vm-test"})
	if err != nil || started.Done() {
		t.Fatalf("start VM operation = %v, %v", started, err)
	}
	e.clock.step(t, e.svc, 2*vmStageDuration)
	checkState(vmRunning)
	waitOp(t, started, nil)
	if len(runtime.stops) != 1 || runtime.stops[0] != container.Name || len(runtime.starts) != 2 ||
		len(runtime.scripts) != 2 || runtime.scripts[1] != "echo second start" {
		t.Fatalf("restart: %d starts, stops %v", len(runtime.starts), runtime.stops)
	}
	protection := &computepb.SetDeletionProtectionInstanceRequest{
		Project: project, Zone: vmTestZone, Resource: "vm-test", DeletionProtection: proto.Bool(true),
	}
	wait(t)(e.instances.SetDeletionProtection(ctx, protection))
	if _, err := e.instances.Delete(ctx, &computepb.DeleteInstanceRequest{Project: project, Zone: vmTestZone, Instance: "vm-test"}); httpCode(err) != http.StatusBadRequest {
		t.Fatalf("delete protected instance = %v", err)
	}
	protection.DeletionProtection = proto.Bool(false)
	wait(t)(e.instances.SetDeletionProtection(ctx, protection))
	wait(t)(e.instances.Delete(ctx, &computepb.DeleteInstanceRequest{Project: project, Zone: vmTestZone, Instance: "vm-test"}))
	_, err = disks.List(ctx, &computepb.ListDisksRequest{Project: project, Zone: vmTestZone}).Next()
	if !errors.Is(err, iterator.Done) {
		t.Fatalf("boot disk survived deletion: %v", err)
	}
}

func TestVMTemplatesAndGroupsREST(t *testing.T) {
	sequence := 0
	e := newVMClientEnv(t, VMOptions{Random: func(n int) int {
		value := sequence / 4 % n
		sequence++
		return value
	}})
	ctx := e.ctx
	templates, err := computeapi.NewInstanceTemplatesRESTClient(ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer templates.Close()
	regionalTemplates, err := computeapi.NewRegionInstanceTemplatesRESTClient(ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer regionalTemplates.Close()
	managers, err := computeapi.NewInstanceGroupManagersRESTClient(ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer managers.Close()
	regionManagers, err := computeapi.NewRegionInstanceGroupManagersRESTClient(ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer regionManagers.Close()
	groups, err := computeapi.NewInstanceGroupsRESTClient(ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer groups.Close()

	base := testVM("worker")
	template := &computepb.InstanceTemplate{Name: proto.String("worker-template"), Properties: &computepb.InstanceProperties{
		MachineType: base.MachineType, Disks: base.Disks, NetworkInterfaces: base.NetworkInterfaces, Metadata: base.Metadata, ServiceAccounts: base.ServiceAccounts,
	}}
	wait(t)(templates.Insert(ctx, &computepb.InsertInstanceTemplateRequest{Project: project, InstanceTemplateResource: template}))
	stored, err := templates.Get(ctx, &computepb.GetInstanceTemplateRequest{Project: project, InstanceTemplate: template.GetName()})
	if err != nil || stored.GetProperties().GetMachineType() != base.GetMachineType() || stored.GetId() == 0 {
		t.Fatalf("template = %v, %v", stored, err)
	}
	region := zoneRegion(vmTestZone)
	wait(t)(regionalTemplates.Insert(ctx, &computepb.InsertRegionInstanceTemplateRequest{
		Project: project, Region: region, InstanceTemplateResource: template,
	}))
	regional, err := regionalTemplates.List(ctx, &computepb.ListRegionInstanceTemplatesRequest{Project: project, Region: region}).Next()
	if err != nil || !strings.Contains(regional.GetSelfLink(), "/regions/"+region+"/") {
		t.Fatalf("regional template = %v, %v", regional, err)
	}
	wait(t)(managers.Insert(ctx, &computepb.InsertInstanceGroupManagerRequest{
		Project: project, Zone: vmTestZone, InstanceGroupManagerResource: &computepb.InstanceGroupManager{
			Name: proto.String("workers"), BaseInstanceName: proto.String("worker"), TargetSize: proto.Int32(2),
			Versions: []*computepb.InstanceGroupManagerVersion{{InstanceTemplate: stored.SelfLink}},
		},
	}))
	manager, err := managers.Get(ctx, &computepb.GetInstanceGroupManagerRequest{Project: project, Zone: vmTestZone, InstanceGroupManager: "workers"})
	if err != nil || manager.GetStatus().GetIsStable() || manager.GetCurrentActions().GetCreating() != 2 {
		t.Fatalf("new manager = %v, %v", manager, err)
	}
	e.clock.step(t, e.svc, 2*vmStageDuration)
	memberPage := managers.ListManagedInstances(ctx, &computepb.ListManagedInstancesInstanceGroupManagersRequest{
		Project: project, Zone: vmTestZone, InstanceGroupManager: "workers",
	})
	for _, name := range []string{"worker-aaaa", "worker-bbbb"} {
		member, err := memberPage.Next()
		if err != nil || member.GetName() != name || member.GetInstanceStatus() != vmRunning ||
			member.GetVersion().GetInstanceTemplate() != stored.GetSelfLink() {
			t.Fatalf("managed instance = %v, %v", member, err)
		}
	}
	_, err = memberPage.Next()
	if !errors.Is(err, iterator.Done) {
		t.Fatalf("extra managed instance: %v", err)
	}
	if a, b := e.get(t, "worker-aaaa"), e.get(t, "worker-bbbb"); a.NetworkInterfaces[0].GetNetworkIP() == b.NetworkInterfaces[0].GetNetworkIP() {
		t.Fatal("managed instances have the same IP address")
	}
	group, err := groups.Get(ctx, &computepb.GetInstanceGroupRequest{Project: project, Zone: vmTestZone, InstanceGroup: "workers"})
	if err != nil || group.GetSize() != 2 || group.GetSelfLink() != manager.GetInstanceGroup() {
		t.Fatalf("managed group = %v, %v", group, err)
	}
	wait(t)(groups.SetNamedPorts(ctx, &computepb.SetNamedPortsInstanceGroupRequest{
		Project: project, Zone: vmTestZone, InstanceGroup: "workers",
		InstanceGroupsSetNamedPortsRequestResource: &computepb.InstanceGroupsSetNamedPortsRequest{
			Fingerprint: group.Fingerprint, NamedPorts: []*computepb.NamedPort{{Name: proto.String("http"), Port: proto.Int32(80)}},
		},
	}))
	wait(t)(managers.Resize(ctx, &computepb.ResizeInstanceGroupManagerRequest{Project: project, Zone: vmTestZone, InstanceGroupManager: "workers", Size: 1}))
	manager, err = managers.Get(ctx, &computepb.GetInstanceGroupManagerRequest{Project: project, Zone: vmTestZone, InstanceGroupManager: "workers"})
	if err != nil || !manager.GetStatus().GetIsStable() || manager.GetTargetSize() != 1 || len(manager.NamedPorts) != 1 {
		t.Fatalf("resized manager = %v, %v", manager, err)
	}

	wait(t)(regionManagers.Insert(ctx, &computepb.InsertRegionInstanceGroupManagerRequest{
		Project: project, Region: region, InstanceGroupManagerResource: &computepb.InstanceGroupManager{
			Name: proto.String("regional-workers"), BaseInstanceName: proto.String("regional-worker"), TargetSize: proto.Int32(2),
			InstanceTemplate: regional.SelfLink,
		},
	}))
	e.clock.step(t, e.svc, 2*vmStageDuration)
	regionalMembers := regionManagers.ListManagedInstances(ctx, &computepb.ListManagedInstancesRegionInstanceGroupManagersRequest{
		Project: project, Region: region, InstanceGroupManager: "regional-workers",
	})
	zones := map[string]bool{}
	for range 2 {
		member, err := regionalMembers.Next()
		if err != nil {
			t.Fatal(err)
		}
		ref, _ := parseRef(member.GetInstance())
		zones[ref.Scope] = true
	}
	if len(zones) != 2 {
		t.Fatalf("regional group zones = %v", zones)
	}
	wait(t)(regionManagers.Delete(ctx, &computepb.DeleteRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: "regional-workers"}))

	wait(t)(groups.Insert(ctx, &computepb.InsertInstanceGroupRequest{
		Project: project, Zone: vmTestZone, InstanceGroupResource: &computepb.InstanceGroup{Name: proto.String("unmanaged")},
	}))
	member := &computepb.InstanceReference{Instance: e.get(t, "worker-aaaa").SelfLink}
	wait(t)(groups.AddInstances(ctx, &computepb.AddInstancesInstanceGroupRequest{
		Project: project, Zone: vmTestZone, InstanceGroup: "unmanaged",
		InstanceGroupsAddInstancesRequestResource: &computepb.InstanceGroupsAddInstancesRequest{Instances: []*computepb.InstanceReference{member}},
	}))
	listed, err := groups.ListInstances(ctx, &computepb.ListInstancesInstanceGroupsRequest{
		Project: project, Zone: vmTestZone, InstanceGroup: "unmanaged",
		InstanceGroupsListInstancesRequestResource: &computepb.InstanceGroupsListInstancesRequest{InstanceState: proto.String("RUNNING")},
	}).Next()
	if err != nil || listed.GetInstance() != member.GetInstance() {
		t.Fatalf("unmanaged member = %v, %v", listed, err)
	}
	wait(t)(groups.RemoveInstances(ctx, &computepb.RemoveInstancesInstanceGroupRequest{
		Project: project, Zone: vmTestZone, InstanceGroup: "unmanaged",
		InstanceGroupsRemoveInstancesRequestResource: &computepb.InstanceGroupsRemoveInstancesRequest{Instances: []*computepb.InstanceReference{member}},
	}))
	wait(t)(managers.Delete(ctx, &computepb.DeleteInstanceGroupManagerRequest{Project: project, Zone: vmTestZone, InstanceGroupManager: "workers"}))
	_, err = e.instances.List(ctx, &computepb.ListInstancesRequest{Project: project, Zone: vmTestZone}).Next()
	if !errors.Is(err, iterator.Done) {
		t.Fatalf("managed instance survived deletion: %v", err)
	}
}

func TestVMImageAndRegionalDiskREST(t *testing.T) {
	e := newVMClientEnv(t, VMOptions{})
	ctx := e.ctx
	images, err := computeapi.NewImagesRESTClient(ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer images.Close()
	disks, err := computeapi.NewRegionDisksRESTClient(ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer disks.Close()
	snapshots, err := computeapi.NewSnapshotsRESTClient(ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshots.Close()
	public, err := images.GetFromFamily(ctx, &computepb.GetFromFamilyImageRequest{Project: "ubuntu-os-cloud", Family: "ubuntu-2404-lts"})
	if err != nil || public.GetFamily() != "ubuntu-2404-lts" {
		t.Fatalf("public image = %v, %v", public, err)
	}
	wait(t)(images.Insert(ctx, &computepb.InsertImageRequest{
		Project:       project,
		ImageResource: &computepb.Image{Name: proto.String("custom-image"), Family: proto.String("stable"), SourceImage: public.SelfLink},
	}))
	custom, err := images.GetFromFamily(ctx, &computepb.GetFromFamilyImageRequest{Project: project, Family: "stable"})
	if err != nil || custom.GetSourceImage() != public.GetSelfLink() || custom.GetDiskSizeGb() != public.GetDiskSizeGb() {
		t.Fatalf("custom image = %v, %v", custom, err)
	}
	wait(t)(images.SetLabels(ctx, &computepb.SetLabelsImageRequest{
		Project: project, Resource: custom.GetName(),
		GlobalSetLabelsRequestResource: &computepb.GlobalSetLabelsRequest{
			LabelFingerprint: custom.LabelFingerprint, Labels: map[string]string{"release": "stable"},
		},
	}))
	region := zoneRegion(vmTestZone)
	insert := &computepb.InsertRegionDiskRequest{Project: project, Region: region, DiskResource: &computepb.Disk{
		Name: proto.String("regional-data"), SourceImage: custom.SelfLink, SizeGb: proto.Int64(public.GetDiskSizeGb() - 1),
	}}
	if _, err := disks.Insert(ctx, insert); httpCode(err) != http.StatusBadRequest {
		t.Fatalf("small image-backed disk: %v", err)
	}
	insert.DiskResource.SizeGb = nil
	wait(t)(disks.Insert(ctx, insert))
	disk, err := disks.List(ctx, &computepb.ListRegionDisksRequest{Project: project, Region: region}).Next()
	if err != nil || disk.GetSourceImage() != custom.GetSelfLink() || disk.GetZone() != "" || !strings.HasSuffix(disk.GetRegion(), "/regions/"+region) {
		t.Fatalf("regional disk = %v, %v", disk, err)
	}
	resize := &computepb.ResizeRegionDiskRequest{Project: project, Region: region, Disk: disk.GetName(),
		RegionDisksResizeRequestResource: &computepb.RegionDisksResizeRequest{SizeGb: proto.Int64(disk.GetSizeGb() - 1)},
	}
	if _, err := disks.Resize(ctx, resize); httpCode(err) != http.StatusBadRequest {
		t.Fatalf("disk shrink: %v", err)
	}
	resize.RegionDisksResizeRequestResource.SizeGb = proto.Int64(30)
	wait(t)(disks.Resize(ctx, resize))
	wait(t)(disks.CreateSnapshot(ctx, &computepb.CreateSnapshotRegionDiskRequest{
		Project: project, Region: region, Disk: disk.GetName(), SnapshotResource: &computepb.Snapshot{Name: proto.String("regional-backup")},
	}))
	snapshot, err := snapshots.Get(ctx, &computepb.GetSnapshotRequest{Project: project, Snapshot: "regional-backup"})
	if err != nil || snapshot.GetDiskSizeGb() != 30 {
		t.Fatalf("regional disk snapshot = %v, %v", snapshot, err)
	}
	wait(t)(disks.Delete(ctx, &computepb.DeleteRegionDiskRequest{Project: project, Region: region, Disk: disk.GetName()}))
	insert.DiskResource.SourceImage = nil
	insert.DiskResource.SourceSnapshot = snapshot.SelfLink
	wait(t)(disks.Insert(ctx, insert))
	disk, err = disks.Get(ctx, &computepb.GetRegionDiskRequest{Project: project, Region: region, Disk: insert.DiskResource.GetName()})
	if err != nil || disk.GetSizeGb() != 30 || disk.GetSourceSnapshot() != snapshot.GetSelfLink() {
		t.Fatalf("restored disk = %v, %v", disk, err)
	}
	wait(t)(images.Deprecate(ctx, &computepb.DeprecateImageRequest{
		Project: project, Image: custom.GetName(), DeprecationStatusResource: &computepb.DeprecationStatus{State: proto.String("DEPRECATED")},
	}))
	if _, err := images.GetFromFamily(ctx, &computepb.GetFromFamilyImageRequest{Project: project, Family: "stable"}); httpCode(err) != http.StatusNotFound {
		t.Fatalf("deprecated image resolved by family: %v", err)
	}
}
