package tasks

import "github.com/6cclab/stackyard/pkg/gcp/gcplocal"

func (s *Service) MonitoringSamples() []gcplocal.ServiceMetric {
	s.mu.Lock()
	defer s.mu.Unlock()
	samples := make([]gcplocal.ServiceMetric, 0, len(s.queues))
	for _, queue := range s.queues {
		name := queue.name
		samples = append(samples, gcplocal.ServiceMetric{
			Project: name.Project, Type: "cloudtasks.googleapis.com/queue/depth", ResourceType: "cloud_tasks_queue",
			ResourceLabels: map[string]string{"location": name.Location, "queue_id": name.ID},
			Value:          float64(len(queue.tasks)),
		})
	}
	return samples
}
