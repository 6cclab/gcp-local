package functions

import (
	"os"
	"path/filepath"
	"strings"

	"cloud.google.com/go/functions/apiv2/functionspb"

	"local-stack/pkg/localstack"
)

// Summary is a function as the dashboard shows it.
type Summary struct {
	Function *functionspb.Function
	Running  bool   // a container is serving it
	BuildLog string // the last build's log file, "" if it never built
}

// Summaries returns a project's functions, in name order.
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
	recs, err := s.listLocked(db, "projects/"+project+"/")
	if err != nil {
		return nil, err
	}
	var out []Summary
	for _, r := range recs {
		n, err := parseFunctionName(r.fn.Name)
		if err != nil {
			continue
		}
		sum := Summary{Function: r.fn}
		if inst, ok := s.instances[r.fn.Name]; ok && inst.mu.TryLock() {
			sum.Running = inst.addr != ""
			inst.mu.Unlock()
		}
		if path := s.buildLogPath(n); fileExists(path) {
			sum.BuildLog = path
		}
		out = append(out, sum)
	}
	return out, nil
}

// buildLogPath is where a function's last build log is saved.
func (s *Service) buildLogPath(n functionName) string {
	return filepath.Join(s.functionDir(n), "build.log")
}

func (s *Service) functionDir(n functionName) string {
	return filepath.Join(localstack.ProjectDir(s.stateDir, n.Project), "functions", n.Location+"-"+n.ID)
}

// BuildLog returns the path of a function's last build log, given its name
// (projects/P/locations/L/functions/F), or "" if it has none.
func (s *Service) BuildLog(name string) string {
	n, err := parseFunctionName(name)
	if err != nil || strings.Contains(name, "..") {
		return ""
	}
	if path := s.buildLogPath(n); fileExists(path) {
		return path
	}
	return ""
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
