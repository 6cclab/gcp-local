package compute

import (
	"database/sql"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func (s *Service) startVMOperationLocked(tx *sql.Tx, project, scope, action string, vm *computepb.Instance) (*computepb.Operation, error) {
	op, err := s.opLocked(tx, project, scope, action, vm.GetSelfLink(), vm.GetId())
	if err != nil {
		return nil, err
	}
	op.Status = computepb.Operation_RUNNING.Enum()
	op.Progress = proto.Int32(0)
	op.EndTime = nil
	if err := saveVMOperation(tx, scope, op); err != nil {
		return nil, err
	}
	_, err = tx.Exec(`UPDATE compute_vm_lifecycle SET operation = ? WHERE scope = ? AND name = ?`, op.GetName(), scope, vm.GetName())
	return op, err
}

func saveVMOperation(db resourceWriter, scope string, op *computepb.Operation) error {
	spec, err := protojson.Marshal(op)
	if err != nil {
		return err
	}
	_, err = db.Exec(`UPDATE compute_operations SET spec = ? WHERE scope = ? AND name = ?`, string(spec), scope, op.GetName())
	return err
}

func (s *Service) finishVMOperationLocked(tx *sql.Tx, project, scope, name, instance, errorCode, message string) error {
	if name == "" {
		return nil
	}
	op, err := readOperation(tx, project, scope, name)
	if err != nil {
		return err
	}
	op.Status = computepb.Operation_DONE.Enum()
	op.Progress = proto.Int32(100)
	op.EndTime = proto.String(s.opts.Now().Format(timeFormat))
	if errorCode != "" {
		op.Error = &computepb.Error{Errors: []*computepb.Errors{{Code: &errorCode, Message: &message}}}
	}
	if err := saveVMOperation(tx, scope, op); err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE compute_vm_lifecycle SET operation = '' WHERE scope = ? AND name = ?`, scope, instance)
	return err
}
