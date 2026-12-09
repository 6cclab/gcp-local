package compute

import (
	"time"

	"github.com/6cclab/stackyard/pkg/gcp/billing/meter"
)

func (s *Service) BillingUsage(project string, start, end time.Time) ([]meter.Usage, error) {
	vms, err := s.vm.instances.listAll(project)
	if err != nil {
		return nil, err
	}
	var usage []meter.Usage
	for _, vm := range vms {
		vmStart, _ := time.Parse(timeFormat, vm.GetLastStartTimestamp())
		if vmStart.IsZero() {
			continue
		}
		vmEnd := end
		if vm.GetStatus() != vmRunning {
			stopped, _ := time.Parse(timeFormat, vm.GetLastStopTimestamp())
			suspended, _ := time.Parse(timeFormat, vm.GetLastSuspendedTimestamp())
			if suspended.After(stopped) {
				stopped = suspended
			}
			if stopped.Before(vmStart) {
				continue
			}
			if stopped.Before(vmEnd) {
				vmEnd = stopped
			}
		}
		if vmStart.Before(start) {
			vmStart = start
		}
		machine, ok := parseMachineType(resourceName(vm.GetMachineType()))
		hours := vmEnd.Sub(vmStart).Hours()
		if !ok || hours <= 0 {
			continue
		}
		usage = append(usage,
			meter.Usage{Service: meter.ComputeService, SKU: meter.ComputeCPU, Amount: hours * float64(machine.cpu), Start: vmStart, End: vmEnd, Labels: vm.GetLabels()},
			meter.Usage{Service: meter.ComputeService, SKU: meter.ComputeRAM, Amount: hours * float64(machine.memory) / 1024, Start: vmStart, End: vmEnd, Labels: vm.GetLabels()},
		)
	}
	return usage, nil
}
