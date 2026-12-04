package alloydb

import (
	"encoding/json"
	"net"
	"strconv"
	"strings"
)

// ClusterSummary is a cluster, for the console's overview.
type ClusterSummary struct {
	ID, Location, Version, State string
	Address                      string // the primary's server, once it has one
	Instances                    int
}

// Summaries lists a project's clusters, as recorded.
func (s *Service) Summaries(project string) ([]ClusterSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT c.name, c.spec, c.port, (SELECT COUNT(*) FROM alloydb_instances i WHERE i.name LIKE c.name || '/instances/%')
		FROM alloydb_clusters c ORDER BY c.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ClusterSummary
	for rows.Next() {
		var name, spec string
		var port, n int
		if err := rows.Scan(&name, &spec, &port, &n); err != nil {
			return nil, err
		}
		var c struct{ DatabaseVersion, State string }
		json.Unmarshal([]byte(spec), &c)
		p := strings.Split(name, "/") // projects/P/locations/L/clusters/C
		if len(p) != 6 {
			continue
		}
		sum := ClusterSummary{ID: p[5], Location: p[3], Version: c.DatabaseVersion, State: c.State, Instances: n}
		if port != 0 {
			sum.Address = net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		}
		out = append(out, sum)
	}
	return out, rows.Err()
}
