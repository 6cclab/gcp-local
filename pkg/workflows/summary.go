package workflows

import (
	"encoding/json"
	"strings"
)

// WorkflowSummary is a workflow, for the console's overview.
type WorkflowSummary struct {
	ID, Location, State, Revision string
	Executions                    int
}

// Summaries lists a project's workflows, with how many executions each has.
func (s *Service) Summaries(project string) ([]WorkflowSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT w.name, w.spec, (SELECT COUNT(*) FROM workflows_executions e WHERE e.name LIKE w.name || '/executions/%')
		FROM workflows_workflows w ORDER BY w.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WorkflowSummary
	for rows.Next() {
		var name, spec string
		var n int
		if err := rows.Scan(&name, &spec, &n); err != nil {
			return nil, err
		}
		var w struct{ State, RevisionId string }
		json.Unmarshal([]byte(spec), &w)
		p := strings.Split(name, "/") // projects/P/locations/L/workflows/W
		if len(p) != 6 {
			continue
		}
		out = append(out, WorkflowSummary{ID: p[5], Location: p[3], State: w.State, Revision: w.RevisionId, Executions: n})
	}
	return out, rows.Err()
}
