package actions

import (
	"fmt"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/github/workflow"
)

// Repository is a repository github-local has run workflows from.
type Repository struct {
	// Name is owner/name.
	Name string `json:"name"`
	// Dir is its working tree on this machine.
	Dir  string `json:"dir"`
	Runs int    `json:"runs"`
}

// Repositories lists the repositories that have runs, the one run most
// recently first.
func (s *Service) Repositories() []Repository {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Repository{} // [] in JSON, not null, while there are no runs
	for i := len(s.runs) - 1; i >= 0; i-- {
		r := s.runs[i]
		at := slices.IndexFunc(out, func(x Repository) bool { return x.Dir == r.Request.Dir })
		if at < 0 {
			out = append(out, Repository{Name: r.Repository, Dir: r.Request.Dir})
			at = len(out) - 1
		}
		out[at].Runs++
	}
	return out
}

// Workflows is what the console's Run dialog needs about a repository: its
// name and current branch, and each workflow's events and inputs.
type Workflows struct {
	Repository string            `json:"repository"`
	Dir        string            `json:"dir"`
	Branch     string            `json:"branch"`
	Workflows  []WorkflowSummary `json:"workflows"`
}

// WorkflowSummary is one workflow file, as the Run dialog offers it.
type WorkflowSummary struct {
	Path   string   `json:"path"`
	Name   string   `json:"name"`
	Events []string `json:"events"`
	// Inputs are workflow_dispatch's, in file order.
	Inputs []WorkflowInput `json:"inputs,omitempty"`
	// Unsupported says why github-local can't run it yet, if it can't.
	Unsupported string `json:"unsupported,omitempty"`
}

// WorkflowInput is one workflow_dispatch input.
type WorkflowInput struct {
	Name string `json:"name"`
	workflow.Input
}

// ListWorkflows reads a repository's workflows.
func ListWorkflows(dir string) (*Workflows, error) {
	req := RunRequest{Dir: dir}
	if err := fillFromGit(&req); err != nil {
		return nil, err
	}
	wfs, err := workflow.LoadDir(dir)
	if err != nil {
		return nil, err
	}
	out := &Workflows{Repository: req.Repository, Dir: dir, Branch: strings.TrimPrefix(req.Ref, "refs/heads/"), Workflows: []WorkflowSummary{}}
	for _, wf := range wfs {
		w := WorkflowSummary{Path: wf.Path, Name: wf.Name}
		for event := range wf.On {
			w.Events = append(w.Events, event)
		}
		slices.Sort(w.Events)
		if f := wf.On["workflow_dispatch"]; f != nil {
			for _, name := range f.InputOrder {
				w.Inputs = append(w.Inputs, WorkflowInput{Name: name, Input: f.Inputs[name]})
			}
		}
		for _, j := range wf.Jobs {
			if err := Supported(j); err != nil {
				w.Unsupported = fmt.Sprintf("%s (jobs.%s)", err, j.ID)
				break
			}
		}
		out.Workflows = append(out.Workflows, w)
	}
	return out, nil
}
