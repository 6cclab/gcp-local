package compute

import (
	"database/sql"
	"os"
	"slices"
	"strconv"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func (s *Service) diskReferenceLocked(project, instanceScope, source string) (string, *computepb.Disk, error) {
	link := canonical(project, source)
	if !strings.Contains(source, "/") && instanceScope != "" {
		link = selfLink(project, instanceScope, "disks", source)
	}
	r, ok := parseRef(link)
	if !ok || r.Collection != "disks" {
		return "", nil, status.Errorf(codes.InvalidArgument, "Invalid source disk %q.", source)
	}
	if instanceScope != "" && (r.Project != project ||
		(r.Scope != instanceScope && r.Scope != scopeOf(zoneRegion(resourceName(instanceScope))))) {
		return "", nil, status.Error(codes.InvalidArgument, "The disk must be in the instance's zone or region.")
	}
	db, err := s.db(r.Project)
	if err != nil {
		return "", nil, err
	}
	disk, err := loadResource(s.vm.disks, db, r.Project, r.Scope, r.Name)
	return link, disk, err
}

func (s *Service) artifactImageLocked(project string, id uint64) (string, error) {
	db, err := s.db(project)
	if err != nil {
		return "", err
	}
	var image string
	err = db.QueryRow(`SELECT container_image FROM compute_vm_images WHERE id = ?`, strconv.FormatUint(id, 10)).Scan(&image)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return image, err
}

func saveArtifactImage(db resourceWriter, id uint64, image string) error {
	if image == "" {
		return nil
	}
	_, err := db.Exec(`INSERT INTO compute_vm_images (id, container_image) VALUES (?, ?)`, strconv.FormatUint(id, 10), image)
	return err
}

func removeArtifactImage(db resourceWriter, id uint64) error {
	_, err := db.Exec(`DELETE FROM compute_vm_images WHERE id = ?`, strconv.FormatUint(id, 10))
	return err
}

func (s *Service) imageContainerLocked(img *computepb.Image) (string, error) {
	r, _ := parseRef(img.GetSelfLink())
	if p, ok := findPublicImage(r.Project, r.Name); ok {
		return p.container, nil
	}
	return s.artifactImageLocked(r.Project, img.GetId())
}

func (s *Service) prepareDiskLocked(project, scope string, disk *computepb.Disk) (string, error) {
	disk.SourceImageId, disk.SourceSnapshotId = nil, nil
	if disk.GetSourceImage() != "" && disk.GetSourceSnapshot() != "" {
		return "", status.Error(codes.InvalidArgument, "Specify only one of sourceImage and sourceSnapshot.")
	}
	var minimum int64 = 1
	var image string
	if disk.GetSourceImage() != "" {
		src, err := s.resolveImageLocked(project, disk.GetSourceImage())
		if err != nil {
			return "", err
		}
		minimum = src.GetDiskSizeGb()
		disk.SourceImage = src.SelfLink
		disk.SourceImageId = proto.String(strconv.FormatUint(src.GetId(), 10))
		disk.Architecture = src.Architecture
		disk.Licenses = src.Licenses
		image, err = s.imageContainerLocked(src)
		if err != nil {
			return "", err
		}
	}
	if disk.GetSourceSnapshot() != "" {
		snap, err := s.snapshotLocked(project, disk.GetSourceSnapshot())
		if err != nil {
			return "", err
		}
		r, _ := parseRef(snap.GetSelfLink())
		minimum = snap.GetDiskSizeGb()
		disk.SourceSnapshot = snap.SelfLink
		disk.SourceSnapshotId = proto.String(strconv.FormatUint(snap.GetId(), 10))
		disk.Architecture = snap.Architecture
		image, err = s.artifactImageLocked(r.Project, snap.GetId())
		if err != nil {
			return "", err
		}
	}
	if disk.SizeGb == nil || disk.GetSizeGb() == 0 {
		disk.SizeGb = proto.Int64(max(10, minimum))
	}
	if disk.GetSizeGb() < minimum {
		return "", status.Errorf(codes.InvalidArgument, "Disk size must be at least %d GB.", minimum)
	}
	def(&disk.Type, "pd-standard")
	if !strings.Contains(disk.GetType(), "/") {
		disk.Type = proto.String(selfLink(project, scope, "diskTypes", disk.GetType()))
	} else {
		disk.Type = proto.String(canonical(project, disk.GetType()))
	}
	disk.Status = proto.String("READY")
	def(&disk.Architecture, "X86_64")
	disk.LabelFingerprint = proto.String(labelsFingerprint(disk.Labels))
	disk.Users = nil
	for i, zone := range disk.ReplicaZones {
		if !strings.Contains(zone, "/") {
			disk.ReplicaZones[i] = linkPrefix + "projects/" + project + "/" + zoneScope(zone)
		} else {
			disk.ReplicaZones[i] = canonical(project, zone)
		}
	}
	return image, nil
}

func (s *Service) insertDisk(project, scope string, body *computepb.Disk, sourceImage string) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	if body == nil {
		return nil, status.Error(codes.InvalidArgument, "The request needs a disk.")
	}
	disk := proto.CloneOf(body)
	if sourceImage != "" {
		def(&disk.SourceImage, sourceImage)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	image, err := s.prepareDiskLocked(project, scope, disk)
	if err != nil {
		return nil, err
	}
	return runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
		if err := s.vm.disks.initResource(tx, project, scope, disk); err != nil {
			return nil, err
		}
		if err := s.seedDisk(disk); err != nil {
			return nil, err
		}
		if err := s.vm.disks.save(tx, scope, disk); err != nil {
			return nil, err
		}
		if err := saveArtifactImage(tx, disk.GetId(), image); err != nil {
			return nil, err
		}
		return s.opLocked(tx, project, opScope(scope), "insert", disk.GetSelfLink(), disk.GetId())
	})
}

func (s *Service) deleteDisk(project, scope, name string) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	disk, err := loadResource(s.vm.disks, db, project, scope, name)
	if err != nil {
		return nil, err
	}
	if len(disk.Users) > 0 {
		return nil, status.Errorf(codes.FailedPrecondition, "The disk resource '%s' is already being used by '%s'", relative(disk.GetSelfLink()), relative(disk.Users[0]))
	}
	op, err := runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
		if err := s.vm.disks.remove(tx, scope, name); err != nil {
			return nil, err
		}
		if err := removeArtifactImage(tx, disk.GetId()); err != nil {
			return nil, err
		}
		return s.opLocked(tx, project, opScope(scope), "delete", disk.GetSelfLink(), disk.GetId())
	})
	if err == nil {
		s.removeVMVolume(disk)
	}
	return op, err
}

func (s *Service) resizeDisk(project, scope, name string, size int64) (*computepb.Operation, error) {
	return s.vm.disks.change(project, opScope(scope), name, "resize", func(d *computepb.Disk) error {
		if size < d.GetSizeGb() {
			return status.Error(codes.InvalidArgument, "Disk size cannot be reduced.")
		}
		d.SizeGb = proto.Int64(size)
		return nil
	})
}

func (s *Service) labelDisk(project, scope, name, fingerprint string, labels map[string]string) (*computepb.Operation, error) {
	return s.vm.disks.change(project, opScope(scope), name, "setLabels", func(d *computepb.Disk) error {
		if err := checkVMFingerprint(d.GetLabelFingerprint(), fingerprint); err != nil {
			return err
		}
		d.Labels = labels
		d.LabelFingerprint = proto.String(labelsFingerprint(labels))
		return nil
	})
}

func (s *Service) createSnapshot(project, scope, name string, body *computepb.Snapshot) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	if body == nil {
		return nil, status.Error(codes.InvalidArgument, "The request needs a snapshot.")
	}
	snap := proto.CloneOf(body)
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	if name != "" {
		snap.SourceDisk = proto.String(selfLink(project, scope, "disks", name))
	}
	link, disk, err := s.diskReferenceLocked(project, "", snap.GetSourceDisk())
	if err != nil {
		return nil, err
	}
	source, _ := parseRef(link)
	image, err := s.artifactImageLocked(source.Project, disk.GetId())
	if err != nil {
		return nil, err
	}
	snap.SourceDisk = proto.String(link)
	snap.SourceDiskId = proto.String(strconv.FormatUint(disk.GetId(), 10))
	snap.DiskSizeGb, snap.Architecture = disk.SizeGb, disk.Architecture
	snap.Status = proto.String("READY")
	snap.LabelFingerprint = proto.String(labelsFingerprint(snap.Labels))
	return runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
		if err := s.vm.snapshots.initResource(tx, project, "global", snap); err != nil {
			return nil, err
		}
		if err := s.captureDisk(disk, snap.GetId()); err != nil {
			return nil, err
		}
		if info, err := os.Stat(s.archivePath(snap.GetId())); err == nil {
			snap.StorageBytes = proto.Int64(info.Size())
		}
		if err := s.vm.snapshots.save(tx, "global", snap); err != nil {
			return nil, err
		}
		if err := saveArtifactImage(tx, snap.GetId(), image); err != nil {
			return nil, err
		}
		if name != "" {
			return s.opLocked(tx, project, opScope(scope), "createSnapshot", disk.GetSelfLink(), disk.GetId())
		}
		return s.opLocked(tx, project, "", "insert", snap.GetSelfLink(), snap.GetId())
	})
}

func (s *Service) deleteArtifact(project, name string, isImage bool) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	op, err := runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
		if isImage {
			return deleteVMArtifact(s.vm.images, tx, project, name)
		}
		return deleteVMArtifact(s.vm.snapshots, tx, project, name)
	})
	if err == nil {
		_ = os.Remove(s.archivePath(op.GetTargetId()))
	}
	return op, err
}

func deleteVMArtifact[T proto.Message](c collection[T], tx *sql.Tx, project, name string) (*computepb.Operation, error) {
	res, err := loadResource(c, tx, project, "global", name)
	if err != nil {
		return nil, err
	}
	if err := c.remove(tx, "global", name); err != nil {
		return nil, err
	}
	id := uintField(res, "id")
	if err := removeArtifactImage(tx, id); err != nil {
		return nil, err
	}
	return c.s.opLocked(tx, project, "", "delete", strField(res, "self_link"), id)
}

func updateDiskUser(disk *computepb.Disk, instance, now string, attach bool) {
	disk.Users = slices.DeleteFunc(disk.Users, func(user string) bool { return user == instance })
	if attach {
		disk.Users = append(disk.Users, instance)
		disk.LastAttachTimestamp = proto.String(now)
	} else {
		disk.LastDetachTimestamp = proto.String(now)
	}
}

func (s *Service) snapshotLocked(project, source string) (*computepb.Snapshot, error) {
	link := canonical(project, source)
	if !strings.Contains(link, "/") {
		link = selfLink(project, "global", "snapshots", link)
	}
	r, ok := parseRef(link)
	if !ok || r.Collection != "snapshots" {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid source snapshot %q.", link)
	}
	db, err := s.db(r.Project)
	if err != nil {
		return nil, err
	}
	snap, err := loadResource(s.vm.snapshots, db, r.Project, r.Scope, r.Name)
	if err != nil {
		return nil, err
	}
	return snap, nil
}
