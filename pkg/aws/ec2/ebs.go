package ec2

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/vm"
	"github.com/6cclab/stackyard/pkg/local"
)

var volumeChanges = resource{"volume-modification", "InvalidVolumeModification.NotFound"}

func newVolume(r request, zone string, device EbsBlockDevice, tags []Tag) (Volume, error) {
	if !slices.Contains(zones(r.region), zone) {
		return Volume{}, invalid("Invalid availability zone: %s", zone)
	}
	v := Volume{VolumeId: id("vol"), OwnerId: r.account, AvailabilityZone: zone, AvailabilityZoneId: zoneID(r.region, zone),
		State: "available", CreateTime: stamp(r.s.now()), Size: device.VolumeSize, SnapshotId: device.SnapshotId,
		VolumeType: fallback(device.VolumeType, "gp2"), Iops: device.Iops, Throughput: device.Throughput, Encrypted: ptr(val(device.Encrypted)), KmsKeyId: device.KmsKeyId, Tags: tags, MultiAttachEnabled: ptr(false)}
	v.VolumeArn = arn(r, "volume", v.VolumeId)
	if v.SnapshotId != "" {
		snap, err := get[Snapshot](r, snapshots, v.SnapshotId)
		if err != nil {
			return Volume{}, err
		}
		if v.Size == nil {
			v.Size = snap.VolumeSize
		}
		if val(v.Size) < val(snap.VolumeSize) {
			return Volume{}, invalid("Volume size cannot be smaller than its snapshot.")
		}
		if val(snap.Encrypted) {
			v.Encrypted = ptr(true)
			v.KmsKeyId = fallback(v.KmsKeyId, snap.KmsKeyId)
		}
	}
	if val(v.Size) < 1 || val(v.Size) > 65536 {
		return Volume{}, invalid("Invalid volume size: %d", val(v.Size))
	}
	volumeDefaults(&v)
	return v, nil
}

func volumeDefaults(v *Volume) {
	switch v.VolumeType {
	case "gp3":
		if v.Iops == nil {
			v.Iops = ptr(3000)
		}
		if v.Throughput == nil {
			v.Throughput = ptr(125)
		}
	case "gp2":
		v.Iops = ptr(min(16000, max(100, 3*val(v.Size))))
	}
}

func newSnapshot(r request, v Volume, description string, tags []Tag) Snapshot {
	now := stamp(r.s.now())
	return Snapshot{SnapshotId: id("snap"), VolumeId: v.VolumeId, VolumeSize: v.Size, OwnerId: r.account, AvailabilityZone: v.AvailabilityZone, State: "completed",
		StartTime: now, CompletionTime: now, Progress: "100%", Description: description, Encrypted: v.Encrypted, KmsKeyId: v.KmsKeyId, Tags: tags, StorageTier: "standard"}
}

func attachVolume(r request, v *instanceRecord, volume *Volume, device string, deleteOnTermination bool) (VolumeAttachment, error) {
	if device == "" {
		return VolumeAttachment{}, invalid("A block device name is required.")
	}
	for _, existing := range v.BlockDeviceMappings {
		if existing.DeviceName == device {
			return VolumeAttachment{}, invalid("Device %s is already in use.", device)
		}
	}
	if volume.AvailabilityZone != v.Placement.AvailabilityZone {
		return VolumeAttachment{}, fault("InvalidVolume.ZoneMismatch", "The volume and instance are in different availability zones.")
	}
	if volume.State != "available" {
		return VolumeAttachment{}, fault("VolumeInUse", "The volume '%s' is already attached.", volume.VolumeId)
	}
	a := VolumeAttachment{VolumeId: volume.VolumeId, InstanceId: v.InstanceId, Device: device, State: "attached", AttachTime: stamp(r.s.now()), DeleteOnTermination: ptr(deleteOnTermination)}
	volume.State = "in-use"
	volume.Attachments = []VolumeAttachment{a}
	v.BlockDeviceMappings = append(v.BlockDeviceMappings, InstanceBlockDeviceMapping{DeviceName: device, Ebs: &EbsInstanceBlockDevice{
		VolumeId: a.VolumeId, Status: a.State, AttachTime: a.AttachTime, DeleteOnTermination: a.DeleteOnTermination}})
	return a, put(r, volumes, volume.VolumeId, *volume)
}

func instanceVolumes(r request, v *instanceRecord, im imageRecord, requested []BlockDeviceMapping, tags []Tag) error {
	devices := slices.Clone(im.BlockDeviceMappings)
	if len(devices) == 0 {
		devices = []BlockDeviceMapping{{DeviceName: v.RootDeviceName, Ebs: &EbsBlockDevice{VolumeSize: ptr(8), VolumeType: "gp3", DeleteOnTermination: ptr(true)}}}
	}
	for _, m := range requested {
		i := slices.IndexFunc(devices, func(d BlockDeviceMapping) bool { return d.DeviceName == m.DeviceName })
		if i < 0 {
			devices = append(devices, m)
			continue
		}
		if m.NoDevice != "" {
			devices[i] = m
			continue
		}
		if m.Ebs != nil && devices[i].Ebs != nil {
			device := *devices[i].Ebs
			if m.Ebs.VolumeSize != nil {
				device.VolumeSize = m.Ebs.VolumeSize
			}
			device.VolumeType = fallback(m.Ebs.VolumeType, device.VolumeType)
			device.SnapshotId = fallback(m.Ebs.SnapshotId, device.SnapshotId)
			device.KmsKeyId = fallback(m.Ebs.KmsKeyId, device.KmsKeyId)
			if m.Ebs.Iops != nil {
				device.Iops = m.Ebs.Iops
			}
			if m.Ebs.Throughput != nil {
				device.Throughput = m.Ebs.Throughput
			}
			if m.Ebs.Encrypted != nil {
				device.Encrypted = m.Ebs.Encrypted
			}
			if m.Ebs.DeleteOnTermination != nil {
				device.DeleteOnTermination = m.Ebs.DeleteOnTermination
			}
			m.Ebs = &device
		}
		devices[i] = m
	}
	for _, m := range devices {
		if m.Ebs == nil || m.NoDevice != "" {
			continue
		}
		volume, err := newVolume(r, v.Placement.AvailabilityZone, *m.Ebs, tags)
		if err != nil {
			return err
		}
		if m.DeviceName == v.RootDeviceName {
			v.BootVolume = volume.VolumeId
		}
		if _, err := attachVolume(r, v, &volume, m.DeviceName, val(m.Ebs.DeleteOnTermination)); err != nil {
			return err
		}
	}
	if v.BootVolume == "" {
		return invalid("An EBS root block device is required.")
	}
	return nil
}

func (s *Service) volumeName(id string) string {
	return "aws-local-ec2-ebs-" + local.StateKey(s.stateDir) + "-" + id
}

func (s *Service) removeVolume(id string) error {
	if s.options.Runtime == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if docker, ok := s.options.Runtime.(*containers.Docker); ok {
		if err := docker.Available(ctx); err != nil {
			return nil
		}
	}
	return vm.RemoveVolume(ctx, s.options.Runtime, s.volumeName(id))
}

func releaseInstanceVolumes(r request, v instanceRecord) error {
	for _, m := range v.BlockDeviceMappings {
		if m.Ebs == nil {
			continue
		}
		volume, err := get[Volume](r, volumes, m.Ebs.VolumeId)
		if err != nil {
			return err
		}
		if val(m.Ebs.DeleteOnTermination) {
			if err := r.s.removeVolume(volume.VolumeId); err != nil {
				return err
			}
			if err := erase(r, volumes, volume.VolumeId); err != nil {
				return err
			}
		} else {
			volume.State = "available"
			volume.Attachments = nil
			if err := put(r, volumes, volume.VolumeId, volume); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) registerEBS() {
	register(s, "CreateVolume", func(r request, in *CreateVolumeRequest) (*Volume, error) {
		d, err := project[EbsBlockDevice](in)
		if err != nil {
			return nil, err
		}
		d.VolumeSize = in.Size
		zone := in.AvailabilityZone
		if zone == "" {
			for _, z := range zones(r.region) {
				if zoneID(r.region, z) == in.AvailabilityZoneId {
					zone = z
					break
				}
			}
		}
		v, err := newVolume(r, zone, d, tagged(in.TagSpecifications, "volume"))
		if err != nil {
			return nil, err
		}
		v.MultiAttachEnabled = ptr(val(in.MultiAttachEnabled))
		return &v, put(r, volumes, v.VolumeId, v)
	})
	register(s, "DescribeVolumes", func(r request, in *DescribeVolumesRequest) (*DescribeVolumesResult, error) {
		items, err := selectRecords(r, volumes, in.VolumeIds, func(v Volume) bool {
			f := fields{"volume-id": {v.VolumeId}, "volume-type": {v.VolumeType}, "status": {v.State}, "availability-zone": {v.AvailabilityZone}, "snapshot-id": {v.SnapshotId}, "size": {fmt.Sprint(val(v.Size))}, "encrypted": {fmt.Sprint(val(v.Encrypted))}}
			for _, a := range v.Attachments {
				f["attachment.instance-id"] = append(f["attachment.instance-id"], a.InstanceId)
				f["attachment.device"] = append(f["attachment.device"], a.Device)
			}
			return matches(in.Filters, v.Tags, f)
		})
		return &DescribeVolumesResult{Volumes: items}, err
	})
	register(s, "DeleteVolume", func(r request, in *DeleteVolumeRequest) (*success, error) {
		v, err := get[Volume](r, volumes, in.VolumeId)
		if err != nil {
			return nil, err
		}
		if v.State != "available" {
			return nil, fault("VolumeInUse", "Volume %s is currently attached.", v.VolumeId)
		}
		if err := s.removeVolume(v.VolumeId); err != nil {
			return nil, err
		}
		return done(erase(r, volumes, v.VolumeId))
	})
	register(s, "AttachVolume", func(r request, in *AttachVolumeRequest) (*VolumeAttachment, error) {
		v, err := get[instanceRecord](r, instances, in.InstanceId)
		if err != nil {
			return nil, err
		}
		if v.State.Name != "running" && v.State.Name != "stopped" {
			return nil, fault("IncorrectInstanceState", "The instance is not running or stopped.")
		}
		vol, err := get[Volume](r, volumes, in.VolumeId)
		if err != nil {
			return nil, err
		}
		a, err := attachVolume(r, &v, &vol, in.Device, false)
		if err != nil {
			return nil, err
		}
		return &a, put(r, instances, v.InstanceId, v)
	})
	register(s, "DetachVolume", func(r request, in *DetachVolumeRequest) (*VolumeAttachment, error) {
		vol, err := get[Volume](r, volumes, in.VolumeId)
		if err != nil {
			return nil, err
		}
		if len(vol.Attachments) == 0 {
			return nil, fault("IncorrectState", "Volume %s is not attached.", vol.VolumeId)
		}
		a := vol.Attachments[0]
		if in.InstanceId != "" && in.InstanceId != a.InstanceId || in.Device != "" && in.Device != a.Device {
			return nil, fault("InvalidAttachment.NotFound", "The volume attachment does not exist.")
		}
		v, err := get[instanceRecord](r, instances, a.InstanceId)
		if err != nil {
			return nil, err
		}
		if v.BootVolume == vol.VolumeId && v.State.Name != "stopped" {
			return nil, fault("IncorrectState", "The instance must be stopped to detach the root volume.")
		}
		v.BlockDeviceMappings = slices.DeleteFunc(v.BlockDeviceMappings, func(m InstanceBlockDeviceMapping) bool { return m.Ebs != nil && m.Ebs.VolumeId == vol.VolumeId })
		if err := put(r, instances, v.InstanceId, v); err != nil {
			return nil, err
		}
		a.State = "detached"
		vol.State = "available"
		vol.Attachments = nil
		return &a, put(r, volumes, vol.VolumeId, vol)
	})
	register(s, "ModifyVolume", func(r request, in *ModifyVolumeRequest) (*ModifyVolumeResult, error) {
		v, err := get[Volume](r, volumes, in.VolumeId)
		if err != nil {
			return nil, err
		}
		change := VolumeModification{VolumeId: v.VolumeId, OriginalSize: v.Size, OriginalVolumeType: v.VolumeType, OriginalIops: v.Iops, OriginalThroughput: v.Throughput,
			StartTime: stamp(r.s.now()), EndTime: stamp(r.s.now()), ModificationState: "completed", Progress: ptr(int64(100))}
		if in.Size != nil {
			if val(in.Size) < val(v.Size) {
				return nil, invalid("Volume size cannot be decreased.")
			}
			v.Size = in.Size
		}
		v.VolumeType = fallback(in.VolumeType, v.VolumeType)
		if in.Iops != nil {
			v.Iops = in.Iops
		}
		if in.Throughput != nil {
			v.Throughput = in.Throughput
		}
		volumeDefaults(&v)
		change.TargetSize, change.TargetVolumeType, change.TargetIops, change.TargetThroughput = v.Size, v.VolumeType, v.Iops, v.Throughput
		if err := put(r, volumes, v.VolumeId, v); err != nil {
			return nil, err
		}
		return &ModifyVolumeResult{VolumeModification: &change}, put(r, volumeChanges, v.VolumeId, change)
	})
	register(s, "DescribeVolumesModifications", func(r request, in *DescribeVolumesModificationsRequest) (*DescribeVolumesModificationsResult, error) {
		items, err := selectRecords(r, volumeChanges, in.VolumeIds, func(v VolumeModification) bool {
			return matches(in.Filters, nil, fields{"volume-id": {v.VolumeId}, "modification-state": {v.ModificationState}})
		})
		return &DescribeVolumesModificationsResult{VolumesModifications: items}, err
	})
	register(s, "CreateSnapshot", func(r request, in *CreateSnapshotRequest) (*Snapshot, error) {
		v, err := get[Volume](r, volumes, in.VolumeId)
		if err != nil {
			return nil, err
		}
		snap := newSnapshot(r, v, in.Description, tagged(in.TagSpecifications, "snapshot"))
		return &snap, put(r, snapshots, snap.SnapshotId, snap)
	})
	register(s, "DescribeSnapshots", func(r request, in *DescribeSnapshotsRequest) (*DescribeSnapshotsResult, error) {
		items, err := selectRecords(r, snapshots, in.SnapshotIds, func(x Snapshot) bool {
			return (len(in.OwnerIds) == 0 || slices.Contains(in.OwnerIds, r.account) || slices.Contains(in.OwnerIds, "self")) && matches(in.Filters, x.Tags, fields{
				"snapshot-id": {x.SnapshotId}, "volume-id": {x.VolumeId}, "owner-id": {x.OwnerId}, "status": {x.State}, "description": {x.Description}})
		})
		return &DescribeSnapshotsResult{Snapshots: items}, err
	})
	register(s, "DeleteSnapshot", func(r request, in *DeleteSnapshotRequest) (*success, error) {
		if _, err := get[Snapshot](r, snapshots, in.SnapshotId); err != nil {
			return nil, err
		}
		return done(erase(r, snapshots, in.SnapshotId))
	})
}
