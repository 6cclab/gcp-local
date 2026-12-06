package compute

import (
	"context"
	"strconv"
)

// MonitoringInstanceAddress maps a monitored instance ID and guest port to
// the emulator's published host port.
func (s *Service) MonitoringInstanceAddress(ctx context.Context, project, zone, id string, port int32) string {
	instances, err := s.vm.instances.list(project, zoneScope(zone))
	if err != nil {
		return ""
	}
	for _, instance := range instances {
		if instance.GetName() == id || strconv.FormatUint(instance.GetId(), 10) == id {
			return s.vmAddress(ctx, instance.GetSelfLink(), port)
		}
	}
	return ""
}
