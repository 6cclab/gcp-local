package pubsub

import (
	"database/sql"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

func (s *Service) SetMetrics(record gcplocal.MetricRecorder) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metrics = record
}

// MonitoringSamples takes a snapshot of pending and in-flight messages.
func (s *Service) MonitoringSamples() []gcplocal.ServiceMetric {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var samples []gcplocal.ServiceMetric
	for name, subscription := range s.subs {
		project, id, ok := strings.Cut(strings.TrimPrefix(name, "projects/"), "/subscriptions/")
		if !ok || subscription.Detached {
			continue
		}
		db, err := s.db(project)
		if err != nil {
			continue
		}
		var count int64
		var oldest sql.NullInt64
		if err := db.QueryRow(`SELECT count(*), min(publish_time) FROM pubsub_deliveries
			WHERE subscription=? AND acked_at=0`, name).Scan(&count, &oldest); err != nil {
			continue
		}
		var age float64
		if oldest.Valid {
			age = max(0, now.Sub(time.UnixMicro(oldest.Int64)).Seconds())
		}
		base := gcplocal.ServiceMetric{Project: project, ResourceType: "pubsub_subscription", ResourceLabels: map[string]string{"subscription_id": id}}
		depth, elapsed := base, base
		depth.Type, depth.Value = "pubsub.googleapis.com/subscription/num_undelivered_messages", float64(count)
		elapsed.Type, elapsed.Value = "pubsub.googleapis.com/subscription/oldest_unacked_message_age", age
		samples = append(samples, depth, elapsed)
	}
	return samples
}
