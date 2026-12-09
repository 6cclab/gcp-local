package compute

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"github.com/6cclab/stackyard/pkg/containers"
)

func (s *Service) archivePath(id uint64) string {
	return filepath.Join(s.stateDir, "compute-disk-archives", fmt.Sprintf("%x.tar", id))
}

func (s *Service) copyArchive(source, target uint64) error {
	if source == 0 {
		return nil
	}
	path := s.archivePath(source)
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return os.Link(path, s.archivePath(target))
}

func (s *Service) seedDisk(disk *computepb.Disk) error {
	return s.copyArchive(sourceID(disk.GetSourceImageId(), disk.GetSourceSnapshotId()), disk.GetId())
}

func (s *Service) captureDisk(disk *computepb.Disk, id uint64) error {
	d, ok := s.opts.VM.Runtime.(*containers.Docker)
	if !ok {
		return s.copyArchive(disk.GetId(), id)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	volume := s.vmVolumeName(disk)
	exists, err := d.VolumeExists(ctx, volume)
	if err != nil {
		return err
	}
	if !exists {
		return s.copyArchive(disk.GetId(), id)
	}
	path := s.archivePath(id)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return d.ArchiveVolume(ctx, volume, path, false)
}

func (s *Service) ensureDiskVolume(ctx context.Context, d *containers.Docker, disk *computepb.Disk, labels map[string]string) error {
	volume := s.vmVolumeName(disk)
	exists, err := d.VolumeExists(ctx, volume)
	if err != nil || exists {
		return err
	}
	if err := d.CreateVolume(ctx, volume, labels); err != nil {
		return err
	}
	path := s.archivePath(disk.GetId())
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		if err == nil {
			err = d.ArchiveVolume(ctx, volume, path, true)
		}
		if err != nil {
			_ = d.RemoveVolume(ctx, volume)
			return err
		}
	}
	return nil
}

func sourceID(ids ...string) uint64 {
	for _, raw := range ids {
		if id, _ := strconv.ParseUint(raw, 10, 64); id != 0 {
			return id
		}
	}
	return 0
}
