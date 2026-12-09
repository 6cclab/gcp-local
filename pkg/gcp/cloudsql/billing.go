package cloudsql

import (
	"time"

	"github.com/6cclab/stackyard/pkg/gcp/billing/meter"
)

func (s *Service) BillingUsage(project string, start, end time.Time) ([]meter.Usage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	instances, err := s.instances(db)
	if err != nil {
		return nil, err
	}
	var usage []meter.Usage
	for _, instance := range instances {
		if str(instance.spec, "state") != stateRunnable || str(instance.spec, "settings", "activationPolicy") == "NEVER" {
			continue
		}
		began, _ := time.Parse(time.RFC3339Nano, str(instance.spec, "createTime"))
		if began.Before(start) {
			began = start
		}
		labels := map[string]string{}
		if values, ok := path(instance.spec, "settings", "userLabels").(map[string]any); ok {
			for key, value := range values {
				if label, ok := value.(string); ok {
					labels[key] = label
				}
			}
		}
		if end.After(began) {
			usage = append(usage, meter.Usage{Service: meter.SQLService, SKU: meter.SQLInstance, Amount: end.Sub(began).Hours(), Start: began, End: end, Labels: labels})
		}
	}
	return usage, nil
}
