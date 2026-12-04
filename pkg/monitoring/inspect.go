package monitoring

import (
	"time"
)

// MetricSummary is a written metric, for the dashboard.
type MetricSummary struct {
	Type   string
	Series int
	Latest time.Time
}

// ConfigCounts counts a project's monitoring configuration.
type ConfigCounts struct {
	Policies, Channels, Uptime, Dashboards int
	// OpenIncidents counts alerts that are open now.
	OpenIncidents int
}

// Summaries lists the metrics written to a project, with their series
// counts and latest points, and counts its configuration.
func (s *Service) Summaries(project string) ([]MetricSummary, ConfigCounts) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var counts ConfigCounts
	db, err := s.db(project)
	if err != nil {
		return nil, counts
	}
	rows, err := db.Query(`SELECT type, COUNT(*), MAX(last_end) FROM monitoring_series GROUP BY type ORDER BY type`)
	if err != nil {
		return nil, counts
	}
	var out []MetricSummary
	for rows.Next() {
		var m MetricSummary
		var latest int64
		rows.Scan(&m.Type, &m.Series, &latest)
		m.Latest = time.Unix(0, latest)
		out = append(out, m)
	}
	rows.Close()
	for kind, n := range map[string]*int{kindPolicy: &counts.Policies, kindChannel: &counts.Channels, kindUptime: &counts.Uptime, kindDashboard: &counts.Dashboards} {
		db.QueryRow(`SELECT COUNT(*) FROM monitoring_config WHERE kind = ?`, kind).Scan(n)
	}
	db.QueryRow(`SELECT COUNT(*) FROM monitoring_incidents WHERE closed = 0`).Scan(&counts.OpenIncidents)
	return out, counts
}
