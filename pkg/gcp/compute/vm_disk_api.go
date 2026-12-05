package compute

import (
	"context"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

type disks struct {
	computepb.UnimplementedDisksServer
	s *Service
}

func (x disks) Insert(_ context.Context, r *computepb.InsertDiskRequest) (*computepb.Operation, error) {
	return x.s.insertDisk(r.GetProject(), zoneScope(r.GetZone()), r.GetDiskResource(), r.GetSourceImage())
}
func (x disks) Get(_ context.Context, r *computepb.GetDiskRequest) (*computepb.Disk, error) {
	return x.s.vm.disks.get(r.GetProject(), opScope(zoneScope(r.GetZone())), r.GetDisk())
}
func (x disks) List(_ context.Context, r *computepb.ListDisksRequest) (*computepb.DiskList, error) {
	items, err := x.s.vm.disks.list(r.GetProject(), opScope(zoneScope(r.GetZone())))
	return &computepb.DiskList{Kind: proto.String("compute#diskList"), Items: items}, err
}
func (x disks) Delete(_ context.Context, r *computepb.DeleteDiskRequest) (*computepb.Operation, error) {
	return x.s.deleteDisk(r.GetProject(), zoneScope(r.GetZone()), r.GetDisk())
}
func (x disks) Resize(_ context.Context, r *computepb.ResizeDiskRequest) (*computepb.Operation, error) {
	return x.s.resizeDisk(r.GetProject(), zoneScope(r.GetZone()), r.GetDisk(), r.GetDisksResizeRequestResource().GetSizeGb())
}
func (x disks) SetLabels(_ context.Context, r *computepb.SetLabelsDiskRequest) (*computepb.Operation, error) {
	body := r.GetZoneSetLabelsRequestResource()
	return x.s.labelDisk(r.GetProject(), zoneScope(r.GetZone()), r.GetResource(), body.GetLabelFingerprint(), body.GetLabels())
}
func (x disks) CreateSnapshot(_ context.Context, r *computepb.CreateSnapshotDiskRequest) (*computepb.Operation, error) {
	return x.s.createSnapshot(r.GetProject(), zoneScope(r.GetZone()), r.GetDisk(), r.GetSnapshotResource())
}

type regionDisks struct {
	computepb.UnimplementedRegionDisksServer
	s *Service
}

func (x regionDisks) Insert(_ context.Context, r *computepb.InsertRegionDiskRequest) (*computepb.Operation, error) {
	return x.s.insertDisk(r.GetProject(), scopeOf(r.GetRegion()), r.GetDiskResource(), r.GetSourceImage())
}
func (x regionDisks) Get(_ context.Context, r *computepb.GetRegionDiskRequest) (*computepb.Disk, error) {
	return x.s.vm.disks.get(r.GetProject(), opScope(scopeOf(r.GetRegion())), r.GetDisk())
}
func (x regionDisks) List(_ context.Context, r *computepb.ListRegionDisksRequest) (*computepb.DiskList, error) {
	items, err := x.s.vm.disks.list(r.GetProject(), opScope(scopeOf(r.GetRegion())))
	return &computepb.DiskList{Kind: proto.String("compute#diskList"), Items: items}, err
}
func (x regionDisks) Delete(_ context.Context, r *computepb.DeleteRegionDiskRequest) (*computepb.Operation, error) {
	return x.s.deleteDisk(r.GetProject(), scopeOf(r.GetRegion()), r.GetDisk())
}
func (x regionDisks) Resize(_ context.Context, r *computepb.ResizeRegionDiskRequest) (*computepb.Operation, error) {
	return x.s.resizeDisk(r.GetProject(), scopeOf(r.GetRegion()), r.GetDisk(), r.GetRegionDisksResizeRequestResource().GetSizeGb())
}
func (x regionDisks) SetLabels(_ context.Context, r *computepb.SetLabelsRegionDiskRequest) (*computepb.Operation, error) {
	body := r.GetRegionSetLabelsRequestResource()
	return x.s.labelDisk(r.GetProject(), scopeOf(r.GetRegion()), r.GetResource(), body.GetLabelFingerprint(), body.GetLabels())
}
func (x regionDisks) CreateSnapshot(_ context.Context, r *computepb.CreateSnapshotRegionDiskRequest) (*computepb.Operation, error) {
	return x.s.createSnapshot(r.GetProject(), scopeOf(r.GetRegion()), r.GetDisk(), r.GetSnapshotResource())
}

type snapshots struct {
	computepb.UnimplementedSnapshotsServer
	s *Service
}

func (x snapshots) Insert(_ context.Context, r *computepb.InsertSnapshotRequest) (*computepb.Operation, error) {
	return x.s.createSnapshot(r.GetProject(), "", "", r.GetSnapshotResource())
}
func (x snapshots) Get(_ context.Context, r *computepb.GetSnapshotRequest) (*computepb.Snapshot, error) {
	return x.s.vm.snapshots.get(r.GetProject(), "", r.GetSnapshot())
}
func (x snapshots) List(_ context.Context, r *computepb.ListSnapshotsRequest) (*computepb.SnapshotList, error) {
	items, err := x.s.vm.snapshots.list(r.GetProject(), "")
	return &computepb.SnapshotList{Kind: proto.String("compute#snapshotList"), Items: items}, err
}
func (x snapshots) Delete(_ context.Context, r *computepb.DeleteSnapshotRequest) (*computepb.Operation, error) {
	return x.s.deleteArtifact(r.GetProject(), r.GetSnapshot(), false)
}
func (x snapshots) SetLabels(_ context.Context, r *computepb.SetLabelsSnapshotRequest) (*computepb.Operation, error) {
	body := r.GetGlobalSetLabelsRequestResource()
	return x.s.vm.snapshots.change(r.GetProject(), "", r.GetResource(), "setLabels", func(snap *computepb.Snapshot) error {
		if err := checkVMFingerprint(snap.GetLabelFingerprint(), body.GetLabelFingerprint()); err != nil {
			return err
		}
		snap.Labels = body.GetLabels()
		snap.LabelFingerprint = proto.String(labelsFingerprint(snap.Labels))
		return nil
	})
}
