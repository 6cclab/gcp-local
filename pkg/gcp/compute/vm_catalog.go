package compute

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type machineSpec struct {
	cpu, memory int32
	shared      bool
}

type machineFamily struct {
	name   string
	memory int32
	cpus   []int32
}

// Specs follow https://docs.cloud.google.com/compute/docs/general-purpose-machines.
var machineFamilies = []machineFamily{
	{"e2-standard", 4096, []int32{2, 4, 8, 16, 32}},
	{"e2-highmem", 8192, []int32{2, 4, 8, 16}},
	{"e2-highcpu", 1024, []int32{2, 4, 8, 16, 32}},
	{"n2-standard", 4096, []int32{2, 4, 8, 16, 32, 48, 64, 80, 96, 128}},
	{"n2-highmem", 8192, []int32{2, 4, 8, 16, 32, 48, 64, 80, 96, 128}},
	{"n2-highcpu", 1024, []int32{2, 4, 8, 16, 32, 48, 64, 80, 96}},
	{"n2d-standard", 4096, []int32{2, 4, 8, 16, 32, 48, 64, 80, 96, 128, 224}},
	{"n2d-highmem", 8192, []int32{2, 4, 8, 16, 32, 48, 64, 80, 96}},
	{"n2d-highcpu", 1024, []int32{2, 4, 8, 16, 32, 48, 64, 80, 96, 128, 224}},
	{"c3-standard", 4096, []int32{4, 8, 22, 44, 88, 176}},
	{"c3-highmem", 8192, []int32{4, 8, 22, 44, 88, 176}},
	{"c3-highcpu", 2048, []int32{4, 8, 22, 44, 88, 176}},
	{"t2d-standard", 4096, []int32{1, 2, 4, 8, 16, 32, 48, 60}},
}

var machineCatalog = func() map[string]machineSpec {
	out := map[string]machineSpec{
		"f1-micro": {1, 614, true}, "g1-small": {1, 1740, true},
		"e2-micro": {2, 1024, true}, "e2-small": {2, 2048, true}, "e2-medium": {2, 4096, true},
		"c3-standard-192-metal": {192, 768 * 1024, false},
		"c3-highcpu-192-metal":  {192, 512 * 1024, false},
		"c3-highmem-192-metal":  {192, 1536 * 1024, false},
	}
	for _, f := range machineFamilies {
		for _, cpu := range f.cpus {
			name := fmt.Sprintf("%s-%d", f.name, cpu)
			out[name] = machineSpec{cpu, cpu * f.memory, false}
			if f.name == "c3-standard" {
				out[name+"-lssd"] = out[name]
			}
		}
	}
	out["n2-highmem-128"] = machineSpec{128, 864 * 1024, false}
	return out
}()

func parseMachineType(name string) (machineSpec, bool) {
	if spec, ok := machineCatalog[name]; ok {
		return spec, true
	}
	parts := strings.Split(name, "-")
	if len(parts) != 3 || parts[0] != "custom" {
		return machineSpec{}, false
	}
	cpu, e1 := strconv.Atoi(parts[1])
	mem, e2 := strconv.Atoi(parts[2])
	if e1 != nil || e2 != nil || cpu < 1 || cpu > 96 || (cpu != 1 && cpu%2 != 0) || mem%256 != 0 || mem < min(cpu, 2)*1024 || mem > cpu*6656 || mem*10 < cpu*9*1024 {
		return machineSpec{}, false
	}
	return machineSpec{int32(cpu), int32(mem), false}, true
}

type machineTypes struct {
	computepb.UnimplementedMachineTypesServer
}

func machineType(project, zone, name string) (*computepb.MachineType, error) {
	spec, ok := parseMachineType(name)
	if !ok {
		return nil, notFound(project, zoneScope(zone), "machineTypes", name)
	}
	return &computepb.MachineType{
		Name: proto.String(name), Kind: proto.String("compute#machineType"), Zone: proto.String(zone),
		Id: proto.Uint64(uint64(fnvSum(name))), GuestCpus: proto.Int32(spec.cpu),
		MemoryMb: proto.Int32(spec.memory), IsSharedCpu: proto.Bool(spec.shared),
		SelfLink: proto.String(selfLink(project, zoneScope(zone), "machineTypes", name)),
	}, nil
}

func (machineTypes) Get(_ context.Context, r *computepb.GetMachineTypeRequest) (*computepb.MachineType, error) {
	return machineType(r.GetProject(), r.GetZone(), r.GetMachineType())
}

func listMachineTypes(project, zone string) []*computepb.MachineType {
	names := make([]string, 0, len(machineCatalog))
	for name := range machineCatalog {
		names = append(names, name)
	}
	slices.Sort(names)
	items := make([]*computepb.MachineType, 0, len(names))
	for _, name := range names {
		m, _ := machineType(project, zone, name)
		items = append(items, m)
	}
	return items
}

func (machineTypes) List(_ context.Context, r *computepb.ListMachineTypesRequest) (*computepb.MachineTypeList, error) {
	return &computepb.MachineTypeList{Kind: proto.String("compute#machineTypeList"), Items: listMachineTypes(r.GetProject(), r.GetZone())}, nil
}

func (machineTypes) AggregatedList(_ context.Context, r *computepb.AggregatedListMachineTypesRequest) (*computepb.MachineTypeAggregatedList, error) {
	out := &computepb.MachineTypeAggregatedList{Kind: proto.String("compute#machineTypeAggregatedList"), Items: map[string]*computepb.MachineTypesScopedList{}}
	for region, zones := range regionZones {
		for _, suffix := range zones {
			zone := region + "-" + suffix
			out.Items[zoneScope(zone)] = &computepb.MachineTypesScopedList{MachineTypes: listMachineTypes(r.GetProject(), zone)}
		}
	}
	return out, nil
}

type publicImage struct {
	project, family, name, container string
	size                             int64
}

var publicImages = []publicImage{
	{"debian-cloud", "debian-11", "debian-11-bullseye-v20250513", "debian:11", 10},
	{"debian-cloud", "debian-12", "debian-12-bookworm-v20250513", "debian:12", 10},
	{"ubuntu-os-cloud", "ubuntu-2204-lts", "ubuntu-2204-jammy-v20250502", "ubuntu:22.04", 10},
	{"ubuntu-os-cloud", "ubuntu-2404-lts", "ubuntu-2404-noble-amd64-v20250502", "ubuntu:24.04", 10},
	{"rocky-linux-cloud", "rocky-linux-9", "rocky-linux-9-optimized-gcp-v20250509", "rockylinux:9", 20},
	{"cos-cloud", "cos-stable", "cos-stable-121-18867-90-52", "debian:12", 10},
}

func (p publicImage) resource() *computepb.Image {
	return &computepb.Image{
		Name: proto.String(p.name), Family: proto.String(p.family), Kind: proto.String("compute#image"),
		Id: proto.Uint64(uint64(fnvSum(p.name))), SelfLink: proto.String(selfLink(p.project, "global", "images", p.name)),
		CreationTimestamp: proto.String("2025-05-13T00:00:00.000-00:00"), Status: proto.String("READY"),
		DiskSizeGb: proto.Int64(p.size), Architecture: proto.String("X86_64"),
	}
}

func findPublicImage(project, name string) (publicImage, bool) {
	for _, p := range publicImages {
		if p.project == project && (p.name == name || p.family == name) {
			return p, true
		}
	}
	return publicImage{}, false
}

func imageFamily(images []*computepb.Image, family string) *computepb.Image {
	var latest *computepb.Image
	for _, img := range images {
		if img.GetFamily() != family || (img.GetDeprecated().GetState() != "" && img.GetDeprecated().GetState() != "ACTIVE") {
			continue
		}
		if latest == nil || img.GetCreationTimestamp() > latest.GetCreationTimestamp() ||
			(img.GetCreationTimestamp() == latest.GetCreationTimestamp() && img.GetName() > latest.GetName()) {
			latest = img
		}
	}
	return latest
}

func (s *Service) imageLocked(project, name string, family bool) (*computepb.Image, error) {
	if p, ok := findPublicImage(project, name); ok && (!family || p.family == name) {
		return p.resource(), nil
	}
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	if family {
		items, err := s.vm.images.listLocked(db, "global")
		if err != nil {
			return nil, err
		}
		if img := imageFamily(items, name); img != nil {
			return img, nil
		}
	} else {
		img, found, err := s.vm.images.load(db, "global", name)
		if err != nil || found {
			return img, err
		}
	}
	return nil, notFound(project, "global", "images", name)
}

func (s *Service) resolveImageLocked(project, source string) (*computepb.Image, error) {
	if publicProject, imageName, ok := strings.Cut(source, "/"); ok && !strings.Contains(imageName, "/") {
		if image, ok := findPublicImage(publicProject, imageName); ok {
			return image.resource(), nil
		}
	}
	source = canonical(project, source)
	if prefix, family, ok := strings.Cut(source, "/images/family/"); ok {
		if r, ok := parseRef(prefix + "/images/" + family); ok && r.Scope == "global" {
			return s.imageLocked(r.Project, family, true)
		}
	}
	if r, ok := parseRef(source); ok && r.Scope == "global" && r.Collection == "images" {
		return s.imageLocked(r.Project, r.Name, false)
	}
	if !strings.Contains(source, "/") {
		return s.imageLocked(project, source, false)
	}
	return nil, status.Errorf(codes.InvalidArgument, "Invalid source image %q.", source)
}

func (s *Service) prepareImage(project string, img *computepb.Image) (string, error) {
	img.SourceImageId, img.SourceDiskId, img.SourceSnapshotId = nil, nil, nil
	var image string
	var err error
	var sources int
	for _, source := range []string{img.GetSourceDisk(), img.GetSourceImage(), img.GetSourceSnapshot()} {
		if source != "" {
			sources++
		}
	}
	if sources != 1 {
		return "", status.Error(codes.InvalidArgument, "Specify exactly one source disk, image, or snapshot.")
	}
	if img.GetSourceImage() != "" {
		src, err := s.resolveImageLocked(project, img.GetSourceImage())
		if err != nil {
			return "", err
		}
		img.SourceImage, img.SourceImageId = src.SelfLink, proto.String(strconv.FormatUint(src.GetId(), 10))
		img.DiskSizeGb, img.Architecture = src.DiskSizeGb, src.Architecture
		image, err = s.imageContainerLocked(src)
	} else if img.GetSourceSnapshot() != "" {
		snap, err := s.snapshotLocked(project, img.GetSourceSnapshot())
		if err != nil {
			return "", err
		}
		img.SourceSnapshot, img.SourceSnapshotId = snap.SelfLink, proto.String(strconv.FormatUint(snap.GetId(), 10))
		img.DiskSizeGb, img.Architecture = snap.DiskSizeGb, snap.Architecture
		ref, _ := parseRef(snap.GetSelfLink())
		image, err = s.artifactImageLocked(ref.Project, snap.GetId())
	} else {
		ref, disk, err := s.diskReferenceLocked(project, "", img.GetSourceDisk())
		if err != nil {
			return "", err
		}
		img.SourceDisk = proto.String(ref)
		img.SourceDiskId = proto.String(strconv.FormatUint(disk.GetId(), 10))
		img.DiskSizeGb, img.Architecture = disk.SizeGb, disk.Architecture
		diskRef, _ := parseRef(ref)
		image, err = s.artifactImageLocked(diskRef.Project, disk.GetId())
	}
	def(&img.Status, "READY")
	img.LabelFingerprint = proto.String(labelsFingerprint(img.Labels))
	return image, err
}

func loadResource[T proto.Message](c collection[T], db resourceReader, project, scope, name string) (T, error) {
	res, found, err := c.load(db, scope, name)
	if err == nil && !found {
		err = notFound(project, scope, c.name, name)
	}
	return res, err
}

type images struct {
	computepb.UnimplementedImagesServer
	s *Service
}

func (x images) Get(_ context.Context, r *computepb.GetImageRequest) (*computepb.Image, error) {
	x.s.mu.Lock()
	defer x.s.mu.Unlock()
	return x.s.imageLocked(r.GetProject(), r.GetImage(), false)
}
func (x images) GetFromFamily(_ context.Context, r *computepb.GetFromFamilyImageRequest) (*computepb.Image, error) {
	x.s.mu.Lock()
	defer x.s.mu.Unlock()
	return x.s.imageLocked(r.GetProject(), r.GetFamily(), true)
}
func (x images) List(_ context.Context, r *computepb.ListImagesRequest) (*computepb.ImageList, error) {
	items, err := x.s.vm.images.list(r.GetProject(), "")
	for _, p := range publicImages {
		if p.project == r.GetProject() {
			items = append(items, p.resource())
		}
	}
	items = filterImages(items, r.GetFilter())
	return &computepb.ImageList{Kind: proto.String("compute#imageList"), Items: items}, err
}
func (x images) Insert(_ context.Context, r *computepb.InsertImageRequest) (*computepb.Operation, error) {
	project, body := r.GetProject(), r.GetImageResource()
	if err := checkProject(project); err != nil {
		return nil, err
	}
	if body == nil {
		return nil, status.Error(codes.InvalidArgument, "The request needs an image.")
	}
	img := proto.CloneOf(body)
	x.s.mu.Lock()
	defer x.s.mu.Unlock()
	db, err := x.s.db(project)
	if err != nil {
		return nil, err
	}
	image, err := x.s.prepareImage(project, img)
	if err != nil {
		return nil, err
	}
	return runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
		if err := x.s.vm.images.initResource(tx, project, "global", img); err != nil {
			return nil, err
		}
		if img.GetSourceDisk() != "" {
			_, disk, err := x.s.diskReferenceLocked(project, "", img.GetSourceDisk())
			if err != nil {
				return nil, err
			}
			if err := x.s.captureDisk(disk, img.GetId()); err != nil {
				return nil, err
			}
		} else if err := x.s.copyArchive(sourceID(img.GetSourceSnapshotId(), img.GetSourceImageId()), img.GetId()); err != nil {
			return nil, err
		}
		if err := x.s.vm.images.save(tx, "global", img); err != nil {
			return nil, err
		}
		if err := saveArtifactImage(tx, img.GetId(), image); err != nil {
			return nil, err
		}
		return x.s.opLocked(tx, project, "", "insert", img.GetSelfLink(), img.GetId())
	})
}
func (x images) Delete(_ context.Context, r *computepb.DeleteImageRequest) (*computepb.Operation, error) {
	return x.s.deleteArtifact(r.GetProject(), r.GetImage(), true)
}
func (x images) Deprecate(_ context.Context, r *computepb.DeprecateImageRequest) (*computepb.Operation, error) {
	return x.s.vm.images.change(r.GetProject(), "", r.GetImage(), "deprecate", func(img *computepb.Image) error {
		img.Deprecated = r.GetDeprecationStatusResource()
		return nil
	})
}
func (x images) SetLabels(_ context.Context, r *computepb.SetLabelsImageRequest) (*computepb.Operation, error) {
	body := r.GetGlobalSetLabelsRequestResource()
	return x.s.vm.images.change(r.GetProject(), "", r.GetResource(), "setLabels", func(img *computepb.Image) error {
		if err := checkVMFingerprint(img.GetLabelFingerprint(), body.GetLabelFingerprint()); err != nil {
			return err
		}
		img.Labels = body.GetLabels()
		img.LabelFingerprint = proto.String(labelsFingerprint(img.Labels))
		return nil
	})
}

// The provider uses list filters for public image lookup by name or family.
func filterImages(items []*computepb.Image, filter string) []*computepb.Image {
	filter = strings.TrimSpace(strings.Trim(filter, "()"))
	fields := strings.Fields(filter)
	if len(fields) != 3 || (fields[1] != "=" && fields[1] != "eq") {
		return items
	}
	value := strings.Trim(fields[2], "'\"")
	return slices.DeleteFunc(items, func(img *computepb.Image) bool {
		switch fields[0] {
		case "name":
			return img.GetName() != value
		case "family":
			return img.GetFamily() != value
		default:
			return false
		}
	})
}
