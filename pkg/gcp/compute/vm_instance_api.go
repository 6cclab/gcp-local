package compute

import (
	"context"
	"database/sql"
	"slices"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type instances struct {
	computepb.UnimplementedInstancesServer
	s *Service
}

func (x instances) Insert(_ context.Context, r *computepb.InsertInstanceRequest) (*computepb.Operation, error) {
	return x.s.insertInstance(r.GetProject(), r.GetZone(), r.GetInstanceResource())
}
func (x instances) Get(_ context.Context, r *computepb.GetInstanceRequest) (*computepb.Instance, error) {
	return x.s.vm.instances.get(r.GetProject(), zoneScope(r.GetZone()), r.GetInstance())
}
func (x instances) List(_ context.Context, r *computepb.ListInstancesRequest) (*computepb.InstanceList, error) {
	items, err := x.s.vm.instances.list(r.GetProject(), zoneScope(r.GetZone()))
	return &computepb.InstanceList{Kind: proto.String("compute#instanceList"), Items: items}, err
}
func (x instances) AggregatedList(_ context.Context, r *computepb.AggregatedListInstancesRequest) (*computepb.InstanceAggregatedList, error) {
	if err := checkProject(r.GetProject()); err != nil {
		return nil, err
	}
	items, err := x.s.vm.instances.listAll(r.GetProject())
	out := &computepb.InstanceAggregatedList{Kind: proto.String("compute#instanceAggregatedList"), Items: map[string]*computepb.InstancesScopedList{}}
	for _, item := range items {
		scope := zoneScope(resourceName(item.GetZone()))
		if out.Items[scope] == nil {
			out.Items[scope] = &computepb.InstancesScopedList{}
		}
		out.Items[scope].Instances = append(out.Items[scope].Instances, item)
	}
	return out, err
}
func (x instances) Delete(_ context.Context, r *computepb.DeleteInstanceRequest) (*computepb.Operation, error) {
	return x.s.deleteInstance(r.GetProject(), r.GetZone(), r.GetInstance())
}
func (x instances) Start(_ context.Context, r *computepb.StartInstanceRequest) (*computepb.Operation, error) {
	return x.s.changeVMState(r.GetProject(), r.GetZone(), r.GetInstance(), "start")
}
func (x instances) Stop(_ context.Context, r *computepb.StopInstanceRequest) (*computepb.Operation, error) {
	return x.s.changeVMState(r.GetProject(), r.GetZone(), r.GetInstance(), "stop")
}
func (x instances) Reset(_ context.Context, r *computepb.ResetInstanceRequest) (*computepb.Operation, error) {
	return x.s.changeVMState(r.GetProject(), r.GetZone(), r.GetInstance(), "reset")
}
func (x instances) Suspend(_ context.Context, r *computepb.SuspendInstanceRequest) (*computepb.Operation, error) {
	return x.s.changeVMState(r.GetProject(), r.GetZone(), r.GetInstance(), "suspend")
}
func (x instances) Resume(_ context.Context, r *computepb.ResumeInstanceRequest) (*computepb.Operation, error) {
	return x.s.changeVMState(r.GetProject(), r.GetZone(), r.GetInstance(), "resume")
}
func (x instances) SetMetadata(_ context.Context, r *computepb.SetMetadataInstanceRequest) (*computepb.Operation, error) {
	body := r.GetMetadataResource()
	return x.s.changeInstance(r.GetProject(), r.GetZone(), r.GetInstance(), "setMetadata", func(vm *computepb.Instance) error {
		if err := checkVMFingerprint(vm.GetMetadata().GetFingerprint(), body.GetFingerprint()); err != nil {
			return err
		}
		vm.Metadata = proto.CloneOf(body)
		metadataDefaults(vm.Metadata)
		return nil
	})
}
func (x instances) SetLabels(_ context.Context, r *computepb.SetLabelsInstanceRequest) (*computepb.Operation, error) {
	body := r.GetInstancesSetLabelsRequestResource()
	return x.s.changeInstance(r.GetProject(), r.GetZone(), r.GetInstance(), "setLabels", func(vm *computepb.Instance) error {
		if err := checkVMFingerprint(vm.GetLabelFingerprint(), body.GetLabelFingerprint()); err != nil {
			return err
		}
		vm.Labels = body.GetLabels()
		vm.LabelFingerprint = proto.String(labelsFingerprint(vm.Labels))
		return nil
	})
}
func (x instances) SetTags(_ context.Context, r *computepb.SetTagsInstanceRequest) (*computepb.Operation, error) {
	body := r.GetTagsResource()
	return x.s.changeInstance(r.GetProject(), r.GetZone(), r.GetInstance(), "setTags", func(vm *computepb.Instance) error {
		if err := checkVMFingerprint(vm.GetTags().GetFingerprint(), body.GetFingerprint()); err != nil {
			return err
		}
		vm.Tags = proto.CloneOf(body)
		tagDefaults(vm.Tags)
		return nil
	})
}
func (x instances) SetMachineType(_ context.Context, r *computepb.SetMachineTypeInstanceRequest) (*computepb.Operation, error) {
	return x.s.changeInstance(r.GetProject(), r.GetZone(), r.GetInstance(), "setMachineType", func(vm *computepb.Instance) error {
		if vm.GetStatus() != vmTerminated {
			return status.Error(codes.FailedPrecondition, "Stop the instance before changing its machine type.")
		}
		return x.s.setVMMachineType(r.GetProject(), zoneScope(r.GetZone()), vm, r.GetInstancesSetMachineTypeRequestResource().GetMachineType())
	})
}
func (x instances) AttachDisk(_ context.Context, r *computepb.AttachDiskInstanceRequest) (*computepb.Operation, error) {
	if r.GetAttachedDiskResource() == nil {
		return nil, status.Error(codes.InvalidArgument, "The request needs an attached disk.")
	}
	return x.s.changeInstanceDisk(r.GetProject(), r.GetZone(), r.GetInstance(), "", r.GetAttachedDiskResource())
}
func (x instances) DetachDisk(_ context.Context, r *computepb.DetachDiskInstanceRequest) (*computepb.Operation, error) {
	return x.s.changeInstanceDisk(r.GetProject(), r.GetZone(), r.GetInstance(), r.GetDeviceName(), nil)
}
func (x instances) SetServiceAccount(_ context.Context, r *computepb.SetServiceAccountInstanceRequest) (*computepb.Operation, error) {
	body := r.GetInstancesSetServiceAccountRequestResource()
	return x.s.changeInstance(r.GetProject(), r.GetZone(), r.GetInstance(), "setServiceAccount", func(vm *computepb.Instance) error {
		if vm.GetStatus() != vmTerminated {
			return status.Error(codes.FailedPrecondition, "Stop the instance before changing its service account.")
		}
		email := body.GetEmail()
		if email == "default" {
			email = defaultVMAccount(r.GetProject())
		}
		vm.ServiceAccounts = nil
		if email != "" {
			vm.ServiceAccounts = []*computepb.ServiceAccount{{Email: proto.String(email), Scopes: body.GetScopes()}}
		}
		return nil
	})
}
func (x instances) SetDeletionProtection(_ context.Context, r *computepb.SetDeletionProtectionInstanceRequest) (*computepb.Operation, error) {
	return x.s.changeInstance(r.GetProject(), r.GetZone(), r.GetResource(), "setDeletionProtection", func(vm *computepb.Instance) error {
		vm.DeletionProtection = proto.Bool(r.GetDeletionProtection())
		return nil
	})
}
func (x instances) GetSerialPortOutput(_ context.Context, r *computepb.GetSerialPortOutputInstanceRequest) (*computepb.SerialPortOutput, error) {
	vm, err := x.s.vm.instances.get(r.GetProject(), zoneScope(r.GetZone()), r.GetInstance())
	if err != nil {
		return nil, err
	}
	if r.GetPort() < 0 || r.GetPort() > 4 || r.GetStart() < 0 {
		return nil, status.Error(codes.InvalidArgument, "Use serial port 1 through 4 and a nonnegative start offset.")
	}
	link := vm.GetSelfLink() + "/serialPort"
	out := &computepb.SerialPortOutput{Kind: proto.String("compute#serialPortOutput"), SelfLink: &link, Start: proto.Int64(0), Next: proto.Int64(0), Contents: proto.String("")}
	if r.GetPort() <= 1 {
		x.s.mu.Lock()
		serial := x.s.vm.serial[vm.GetSelfLink()]
		x.s.mu.Unlock()
		if serial != nil {
			data, start, next := serial.read(r.GetStart())
			out.Contents, out.Start, out.Next = &data, &start, &next
		}
	}
	return out, nil
}
func (x instances) GetGuestAttributes(_ context.Context, r *computepb.GetGuestAttributesInstanceRequest) (*computepb.GuestAttributes, error) {
	vm, err := x.s.vm.instances.get(r.GetProject(), zoneScope(r.GetZone()), r.GetInstance())
	if err != nil {
		return nil, err
	}
	out := &computepb.GuestAttributes{
		Kind: proto.String("compute#guestAttributes"), SelfLink: proto.String(vm.GetSelfLink() + "/getGuestAttributes"),
		QueryPath: proto.String(r.GetQueryPath()), VariableKey: proto.String(r.GetVariableKey()), QueryValue: &computepb.GuestAttributesValue{},
	}
	x.s.mu.Lock()
	container := x.s.vm.running[vm.GetSelfLink()]
	x.s.mu.Unlock()
	if container != nil {
		out.QueryValue.Items = container.guestAttributes(r.GetQueryPath(), r.GetVariableKey())
		if len(out.QueryValue.Items) == 1 && r.GetVariableKey() != "" {
			out.VariableValue = out.QueryValue.Items[0].Value
		}
	}
	return out, nil
}

func (s *Service) changeInstance(project, zone, name, action string, change func(*computepb.Instance) error) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	scope := zoneScope(zone)
	vm, err := loadResource(s.vm.instances, db, project, scope, name)
	if err != nil {
		return nil, err
	}
	if err := change(vm); err != nil {
		return nil, err
	}
	vm.Fingerprint = proto.String(fingerprint(vm))
	op, err := runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
		if err := s.vm.instances.save(tx, scope, vm); err != nil {
			return nil, err
		}
		return s.opLocked(tx, project, scope, action, vm.GetSelfLink(), vm.GetId())
	})
	if container := s.vm.running[vm.GetSelfLink()]; err == nil && container != nil {
		container.metadata.Store(vm)
	}
	return op, err
}

// Disk attachment auto-delete is a separate instance operation in the API.
func (x instances) SetDiskAutoDelete(_ context.Context, r *computepb.SetDiskAutoDeleteInstanceRequest) (*computepb.Operation, error) {
	return x.s.changeInstance(r.GetProject(), r.GetZone(), r.GetInstance(), "setDiskAutoDelete", func(vm *computepb.Instance) error {
		i := slices.IndexFunc(vm.Disks, func(d *computepb.AttachedDisk) bool { return d.GetDeviceName() == r.GetDeviceName() })
		if i < 0 {
			return status.Errorf(codes.NotFound, "The disk device '%s' was not found.", r.GetDeviceName())
		}
		vm.Disks[i].AutoDelete = proto.Bool(r.GetAutoDelete())
		return nil
	})
}
