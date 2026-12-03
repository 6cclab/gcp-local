package run

import (
	"cloud.google.com/go/run/apiv2/runpb"

	"local-stack/pkg/localstack"
)

// Summary is a service as the dashboard shows it.
type Summary struct {
	Service *runpb.Service
	Running bool // a container is serving it
}

// Summaries returns a project's services, in name order.
func (s *Service) Summaries(project string) ([]Summary, error) {
	if err := localstack.ValidateProjectID(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	svcs, err := s.listLocked(db, "projects/"+project+"/")
	if err != nil {
		return nil, err
	}
	var out []Summary
	for _, svc := range svcs {
		out = append(out, Summary{Service: svc, Running: s.pool.Running(svc.Name)})
	}
	return out, nil
}
