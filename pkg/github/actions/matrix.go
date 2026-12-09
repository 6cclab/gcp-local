package actions

import (
	"fmt"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/github/expr"
	"github.com/6cclab/stackyard/pkg/github/workflow"
)

// matrixGroup is what a matrix's legs share: how they run.
type matrixGroup struct {
	failFast    bool
	maxParallel int // 0: all at once
}

// jobContexts are the contexts a job's if:, strategy, name and runs-on can
// use before it runs: github, needs, inputs and vars. s.mu is held.
func (s *Service) jobContexts(r *Run, needs map[string]Need) map[string]any {
	inputs := map[string]any{}
	for k, v := range r.info.Inputs {
		inputs[k] = v
	}
	return map[string]any{
		"github": githubContext(r.info, s.baseURL),
		"needs":  needsContext(needs),
		"inputs": inputs,
		"vars":   map[string]any{},
	}
}

// expand replaces a matrix job whose needs have finished with a job per
// combination of its matrix, where it was in the run. A strategy without a
// matrix leaves the one job, with its fail-fast. s.mu is held.
func (s *Service) expand(r *Run, j *Job, contexts map[string]any) error {
	st, err := workflow.EvalStrategy(j.spec.Strategy, expr.Env{Contexts: contexts})
	if err != nil {
		return fmt.Errorf("jobs.%s.strategy: %w", j.Key, err)
	}
	j.expanded = true
	if st.Legs == nil {
		return nil
	}
	group := &matrixGroup{failFast: st.FailFast, maxParallel: st.MaxParallel}
	maxParallel := st.MaxParallel
	if maxParallel == 0 {
		maxParallel = len(st.Legs)
	}
	legs := make([]*Job, 0, len(st.Legs))
	seen := map[string]int{}
	for i, values := range st.Legs {
		leg := &Job{
			Key: j.Key, Status: StatusQueued, Needs: j.Needs, Matrix: values,
			run: r, spec: j.spec, guid: newGUID(), timeline: newGUID(), group: group, expanded: true,
			strategy: map[string]any{"fail-fast": st.FailFast, "job-index": i, "job-total": len(st.Legs), "max-parallel": maxParallel},
		}
		leg.ID = j.Key + " (" + workflow.LegValues(values) + ")"
		if seen[leg.ID]++; seen[leg.ID] > 1 {
			leg.ID += fmt.Sprintf(" #%d", seen[leg.ID])
		}
		env := leg.env(contexts)
		leg.Name = legName(j.spec.Name, env, values)
		if j.spec.ContinueOnError != nil {
			v, err := workflow.Value(j.spec.ContinueOnError, env)
			if err != nil {
				return fmt.Errorf("jobs.%s.continue-on-error: %w", j.Key, err)
			}
			leg.continueOnError = expr.Truthy(v)
		}
		for range j.spec.Steps {
			leg.stepIDs = append(leg.stepIDs, newGUID())
		}
		legs = append(legs, leg)
	}
	i := slices.Index(r.Jobs, j)
	r.Jobs = slices.Replace(r.Jobs, i, i+1, legs...)
	delete(s.jobs, j.guid)
	for _, leg := range legs {
		s.jobs[leg.guid] = leg
	}
	s.event(r, Event{Type: "job", Job: j.ID, Status: StatusQueued, Text: fmt.Sprintf("The matrix makes %d jobs.", len(legs))})
	return nil
}

// env is the contexts a job's own settings (name, runs-on,
// continue-on-error) can use: the job's contexts, its matrix and strategy.
func (j *Job) env(contexts map[string]any) expr.Env {
	c := make(map[string]any, len(contexts)+2)
	for k, v := range contexts {
		c[k] = v
	}
	c["strategy"] = j.strategyContext()
	if j.Matrix != nil {
		c["matrix"] = j.Matrix
	} else {
		c["matrix"] = nil
	}
	return expr.Env{Contexts: c}
}

// strategyContext is the job's strategy context: one job, unless it's a
// matrix leg.
func (j *Job) strategyContext() map[string]any {
	if j.strategy != nil {
		return j.strategy
	}
	return map[string]any{"fail-fast": true, "job-index": 0, "job-total": 1, "max-parallel": 1}
}

// legName is a matrix leg's name: its job's name: evaluated, with the leg's
// values after it in parentheses unless the name already uses the matrix.
func legName(name string, env expr.Env, values *expr.Object) string {
	shown := interpolateName(name, env)
	if usesMatrix(name) {
		return shown
	}
	return shown + " (" + workflow.LegValues(values) + ")"
}

func usesMatrix(s string) bool {
	e, ok := workflow.Expression(s)
	return ok && strings.Contains(strings.ToLower(e), "matrix")
}

// interpolateName evaluates a name's ${{ }}, or leaves it as written when
// it can't be evaluated.
func interpolateName(name string, env expr.Env) string {
	v, err := workflow.Interpolate(name, env)
	if err != nil {
		return name
	}
	return expr.String(v)
}

// labels evaluates the job's runs-on labels: ${{ matrix.os }} and the like.
func (j *Job) labels(env expr.Env) ([]string, error) {
	var out []string
	for _, l := range j.spec.RunsOn {
		v, err := workflow.Interpolate(l, env)
		if err != nil {
			return nil, fmt.Errorf("jobs.%s.runs-on: %w", j.Key, err)
		}
		if list, ok := v.([]any); ok {
			for _, item := range list {
				out = append(out, expr.String(item))
			}
			continue
		}
		out = append(out, expr.String(v))
	}
	return out, nil
}

// combine is the needs context of a job that ran as a matrix: failure if
// any leg failed (a leg with continue-on-error doesn't count), cancelled if
// any was cancelled, skipped if all were skipped, success otherwise. Its
// outputs are the legs', the last to finish winning, as on GitHub.
func combine(legs []*Job) Need {
	legs = slices.Clone(legs)
	slices.SortStableFunc(legs, func(a, b *Job) int {
		switch {
		case a.CompletedAt == nil || b.CompletedAt == nil:
			return 0
		case a.CompletedAt.Before(*b.CompletedAt):
			return -1
		case b.CompletedAt.Before(*a.CompletedAt):
			return 1
		}
		return 0
	})
	n := Need{Result: ConclusionSkipped}
	failed, cancelled, ran := false, false, false
	for _, leg := range legs {
		switch leg.conclusion() {
		case ConclusionFailure:
			failed = true
		case ConclusionCancelled:
			cancelled = true
		case ConclusionSkipped:
			continue
		}
		ran = true
		for k, v := range leg.Outputs {
			if v == "" {
				continue
			}
			if n.Outputs == nil {
				n.Outputs = map[string]string{}
			}
			n.Outputs[k] = v
		}
	}
	switch {
	case failed:
		n.Result = ConclusionFailure
	case cancelled:
		n.Result = ConclusionCancelled
	case ran:
		n.Result = ConclusionSuccess
	}
	return n
}

// conclusion is what a finished job counts as for the run and the jobs
// that need it: a failure with continue-on-error counts as a success.
func (j *Job) conclusion() string {
	if j.Conclusion == ConclusionFailure && j.continueOnError {
		return ConclusionSuccess
	}
	return j.Conclusion
}

// failFast cancels the rest of a matrix when one of its legs fails and the
// matrix fails fast. s.mu is held.
func (s *Service) failFast(j *Job) {
	if j.group == nil || !j.group.failFast || j.Conclusion != ConclusionFailure || j.continueOnError {
		return
	}
	for _, other := range j.run.Jobs {
		if other.group == j.group && other != j {
			s.cancelJob(other, fmt.Sprintf("Cancelled: %s failed, and the matrix has fail-fast on.", j.Name))
		}
	}
}

// running counts a matrix's legs that have a runner. s.mu is held.
func running(r *Run, g *matrixGroup) int {
	n := 0
	for _, j := range r.Jobs {
		if j.group == g && j.runnerToken != "" && j.Status != StatusCompleted {
			n++
		}
	}
	return n
}
