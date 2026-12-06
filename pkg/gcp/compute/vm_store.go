package compute

import (
	"database/sql"
	"math/rand/v2"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const vmSchema = `
CREATE TABLE compute_vm_lifecycle (
	name TEXT NOT NULL,
	scope TEXT NOT NULL,
	since INTEGER NOT NULL,
	manager TEXT NOT NULL DEFAULT '',
	template TEXT NOT NULL DEFAULT '',
	operation TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (name, scope)
);
CREATE INDEX compute_vm_manager_members ON compute_vm_lifecycle(manager, scope, name);
CREATE TABLE compute_vm_images (
	id TEXT PRIMARY KEY,
	container_image TEXT NOT NULL
);
CREATE TABLE compute_vm_group_members (
	group_link TEXT NOT NULL,
	instance_link TEXT NOT NULL,
	PRIMARY KEY (group_link, instance_link)
);
`

type vmState struct {
	instances   collection[*computepb.Instance]
	disks       collection[*computepb.Disk]
	images      collection[*computepb.Image]
	snapshots   collection[*computepb.Snapshot]
	templates   collection[*computepb.InstanceTemplate]
	managers    collection[*computepb.InstanceGroupManager]
	groups      collection[*computepb.InstanceGroup]
	autoscalers collection[*computepb.Autoscaler]
	running     map[string]*vmContainer
	serial      map[string]*vmSerial
	projects    map[string]bool
	random      func(int) int
	closed      bool
	scaling     map[string]scalingState
}

func (s *Service) initVMs() {
	s.vm.instances = vmCollection(s, "instances", "instance", func() *computepb.Instance { return &computepb.Instance{} })
	s.vm.disks = vmCollection(s, "disks", "disk", func() *computepb.Disk { return &computepb.Disk{} })
	s.vm.images = vmCollection(s, "images", "image", func() *computepb.Image { return &computepb.Image{} })
	s.vm.snapshots = vmCollection(s, "snapshots", "snapshot", func() *computepb.Snapshot { return &computepb.Snapshot{} })
	s.vm.templates = vmCollection(s, "instanceTemplates", "instanceTemplate", func() *computepb.InstanceTemplate { return &computepb.InstanceTemplate{} })
	s.vm.templates.prepare = s.prepareTemplate
	s.vm.managers = vmCollection(s, "instanceGroupManagers", "instanceGroupManager", func() *computepb.InstanceGroupManager { return &computepb.InstanceGroupManager{} })
	s.vm.groups = vmCollection(s, "instanceGroups", "instanceGroup", func() *computepb.InstanceGroup { return &computepb.InstanceGroup{} })
	s.vm.autoscalers = vmCollection(s, "autoscalers", "autoscaler", func() *computepb.Autoscaler { return &computepb.Autoscaler{} })
	s.vm.running = make(map[string]*vmContainer)
	s.vm.serial = make(map[string]*vmSerial)
	s.vm.projects = make(map[string]bool)
	s.vm.scaling = make(map[string]scalingState)
	s.vm.random = s.opts.VM.Random
	if s.vm.random == nil {
		s.vm.random = rand.IntN
	}
}

func vmCollection[T proto.Message](s *Service, name, singular string, newT func() T) collection[T] {
	return collection[T]{s: s, name: name, kind: "compute#" + singular, singular: singular, newT: newT}
}

func zoneScope(zone string) string { return "zones/" + zone }

func zoneRegion(zone string) string {
	if i := strings.LastIndexByte(zone, '-'); i >= 0 {
		return zone[:i]
	}
	return zone
}

func resourceName(link string) string {
	return link[strings.LastIndexByte(link, '/')+1:]
}

type resourceReader interface {
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
}

func (c collection[T]) initResource(db resourceReader, project, scope string, res T) error {
	if !res.ProtoReflect().IsValid() {
		return status.Errorf(codes.InvalidArgument, "The request needs a %s.", c.singular)
	}
	name := strField(res, "name")
	if !namePattern.MatchString(name) {
		return status.Errorf(codes.InvalidArgument, "Invalid value for field 'resource.name': %q. Use 1 to 63 lowercase letters, digits and hyphens, starting with a letter and not ending with a hyphen.", name)
	}
	var exists bool
	if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM compute_resources WHERE collection = ? AND scope = ? AND name = ?)`, c.name, scope, name).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return status.Errorf(codes.AlreadyExists, "The resource 'projects/%s/%s/%s/%s' already exists", project, scope, c.name, name)
	}
	setStr(res, "kind", c.kind)
	setStr(res, "self_link", selfLink(project, scope, c.name, name))
	setStr(res, "creation_timestamp", c.s.opts.Now().Format(timeFormat))
	setUint(res, "id", c.s.newID())
	setResourceScope(project, scope, res)
	canonicalize(project, res)
	return nil
}

func (c collection[T]) remove(db resourceWriter, scope, name string) error {
	_, err := db.Exec(`DELETE FROM compute_resources WHERE collection = ? AND scope = ? AND name = ?`, c.name, scope, name)
	return err
}

func opScope(scope string) string {
	if scope == "global" {
		return ""
	}
	return strings.TrimPrefix(scope, "regions/")
}

// runVMTransaction commits the resource changes and their operation together.
func runVMTransaction(db *sql.DB, change func(*sql.Tx) (*computepb.Operation, error)) (*computepb.Operation, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	op, err := change(tx)
	if err != nil {
		return nil, err
	}
	return op, tx.Commit()
}
