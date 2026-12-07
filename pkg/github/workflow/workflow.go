// Package workflow reads a repository's GitHub Actions workflow files and
// decides which of them an event starts. Everything the runner evaluates
// itself (steps, env, defaults, container, services) stays as YAML nodes for
// the job message.
package workflow

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// Dir is where a repository keeps its workflows.
const Dir = ".github/workflows"

// Workflow is one workflow file.
type Workflow struct {
	// Path is the file's path from the repository root
	// (.github/workflows/ci.yml).
	Path string
	Name string
	// On maps each event the workflow runs on to its filter, nil when it
	// has none.
	On   map[string]*Filter
	Env  *yaml.Node
	Jobs []*Job
	// Defaults is the workflow's defaults (run: shell, working-directory).
	Defaults *yaml.Node
}

// Filter is an event's branch, tag and path filter, and workflow_dispatch's
// inputs.
type Filter struct {
	Branches, BranchesIgnore []string
	Tags, TagsIgnore         []string
	Paths, PathsIgnore       []string
	Types                    []string
	Inputs                   map[string]Input
	// InputOrder is the inputs' names in file order.
	InputOrder []string
}

// Input is a workflow_dispatch input.
type Input struct {
	Description string   `json:"description,omitempty"`
	Required    bool     `json:"required,omitempty"`
	Default     string   `json:"default,omitempty"`
	Type        string   `json:"type,omitempty"` // string (the default), choice, boolean, number or environment
	Options     []string `json:"options,omitempty"`
}

// Job is one job of a workflow.
type Job struct {
	ID     string
	Name   string // the job's name:, or its ID
	RunsOn []string
	Needs  []string
	// If is the job's condition, without ${{ }}; empty means success().
	If             string
	Env            *yaml.Node
	Defaults       *yaml.Node
	Container      *yaml.Node
	Services       *yaml.Node
	Outputs        *yaml.Node
	Steps          []*yaml.Node
	TimeoutMinutes *yaml.Node
	// ContinueOnError and Strategy are kept for later phases; a job with a
	// matrix is refused for now (Load says so).
	ContinueOnError *yaml.Node
	Strategy        *yaml.Node
	// Uses is a reusable workflow call (workflow_call), not supported yet.
	Uses string
}

// LoadDir reads every workflow in root's .github/workflows.
func LoadDir(root string) ([]*Workflow, error) {
	dir := filepath.Join(root, Dir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%s has no %s directory", root, Dir)
	}
	if err != nil {
		return nil, err
	}
	var out []*Workflow
	for _, e := range entries {
		ext := filepath.Ext(e.Name())
		if e.IsDir() || (ext != ".yml" && ext != ".yaml") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		wf, err := Parse(Dir+"/"+e.Name(), data)
		if err != nil {
			return nil, err
		}
		out = append(out, wf)
	}
	return out, nil
}

// Parse reads one workflow file. path names it in errors.
func Parse(path string, data []byte) (*Workflow, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s: a workflow is a YAML mapping", path)
	}
	wf := &Workflow{Path: path, Name: path}
	var jobs *yaml.Node
	for key, value := range pairs(doc.Content[0]) {
		var err error
		switch key {
		case "name":
			wf.Name = value.Value
		case "on", "true": // YAML 1.1 reads a bare on: as true
			wf.On, err = parseOn(value)
		case "env":
			wf.Env = value
		case "defaults":
			wf.Defaults = value
		case "jobs":
			jobs = value
		}
		if err != nil {
			return nil, fmt.Errorf("%s: on: %w", path, err)
		}
	}
	if wf.On == nil {
		return nil, fmt.Errorf("%s: no on: events", path)
	}
	if jobs == nil || jobs.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s: no jobs", path)
	}
	for id, node := range pairs(jobs) {
		job, err := parseJob(id, node)
		if err != nil {
			return nil, fmt.Errorf("%s: jobs.%s: %w", path, id, err)
		}
		wf.Jobs = append(wf.Jobs, job)
	}
	for _, j := range wf.Jobs {
		for _, need := range j.Needs {
			if wf.Job(need) == nil {
				return nil, fmt.Errorf("%s: jobs.%s needs %s, which isn't a job here", path, j.ID, need)
			}
		}
	}
	return wf, nil
}

// Job returns the job with this ID, or nil.
func (wf *Workflow) Job(id string) *Job {
	for _, j := range wf.Jobs {
		if j.ID == id {
			return j
		}
	}
	return nil
}

func parseOn(n *yaml.Node) (map[string]*Filter, error) {
	on := map[string]*Filter{}
	switch n.Kind {
	case yaml.ScalarNode:
		on[n.Value] = nil
	case yaml.SequenceNode:
		for _, e := range n.Content {
			on[e.Value] = nil
		}
	case yaml.MappingNode:
		for event, value := range pairs(n) {
			f, err := parseFilter(value)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", event, err)
			}
			on[event] = f
		}
	default:
		return nil, errors.New("want an event, a list of events or a mapping")
	}
	return on, nil
}

func parseFilter(n *yaml.Node) (*Filter, error) {
	if n.Kind != yaml.MappingNode {
		return nil, nil // `push:` with nothing under it
	}
	f := &Filter{}
	for key, value := range pairs(n) {
		switch key {
		case "branches":
			f.Branches = scalars(value)
		case "branches-ignore":
			f.BranchesIgnore = scalars(value)
		case "tags":
			f.Tags = scalars(value)
		case "tags-ignore":
			f.TagsIgnore = scalars(value)
		case "paths":
			f.Paths = scalars(value)
		case "paths-ignore":
			f.PathsIgnore = scalars(value)
		case "types":
			f.Types = scalars(value)
		case "inputs":
			f.Inputs = map[string]Input{}
			for name, in := range pairs(value) {
				var i Input
				for k, v := range pairs(in) {
					switch k {
					case "description":
						i.Description = v.Value
					case "required":
						i.Required = v.Value == "true"
					case "default":
						i.Default = v.Value
					case "type":
						i.Type = v.Value
					case "options":
						i.Options = scalars(v)
					}
				}
				f.Inputs[name] = i
				f.InputOrder = append(f.InputOrder, name)
			}
		}
	}
	return f, nil
}

func parseJob(id string, n *yaml.Node) (*Job, error) {
	if n.Kind != yaml.MappingNode {
		return nil, errors.New("a job is a mapping")
	}
	j := &Job{ID: id, Name: id}
	for key, value := range pairs(n) {
		switch key {
		case "name":
			j.Name = value.Value
		case "runs-on":
			switch value.Kind {
			case yaml.MappingNode: // {group, labels}
				for k, v := range pairs(value) {
					if k == "labels" {
						j.RunsOn = scalars(v)
					}
				}
			default:
				j.RunsOn = scalars(value)
			}
		case "needs":
			j.Needs = scalars(value)
		case "if":
			j.If = stripExpression(value.Value)
		case "env":
			j.Env = value
		case "defaults":
			j.Defaults = value
		case "container":
			j.Container = value
		case "services":
			j.Services = value
		case "outputs":
			j.Outputs = value
		case "steps":
			if value.Kind != yaml.SequenceNode {
				return nil, errors.New("steps is a list")
			}
			j.Steps = value.Content
		case "timeout-minutes":
			j.TimeoutMinutes = value
		case "continue-on-error":
			j.ContinueOnError = value
		case "strategy":
			j.Strategy = value
		case "uses":
			j.Uses = value.Value
		}
	}
	if j.Uses == "" && len(j.Steps) == 0 {
		return nil, errors.New("no steps")
	}
	if j.Uses == "" && len(j.RunsOn) == 0 {
		return nil, errors.New("no runs-on")
	}
	return j, nil
}

// stripExpression takes the ${{ }} off a condition: if: accepts both forms.
func stripExpression(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "${{") && strings.HasSuffix(s, "}}") {
		return strings.TrimSpace(s[3 : len(s)-2])
	}
	return s
}

// pairs walks a mapping node's keys and values in file order.
func pairs(n *yaml.Node) func(func(string, *yaml.Node) bool) {
	return func(yield func(string, *yaml.Node) bool) {
		if n == nil || n.Kind != yaml.MappingNode {
			return
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			if !yield(n.Content[i].Value, n.Content[i+1]) {
				return
			}
		}
	}
}

// scalars reads a scalar or a list of scalars.
func scalars(n *yaml.Node) []string {
	switch n.Kind {
	case yaml.ScalarNode:
		return []string{n.Value}
	case yaml.SequenceNode:
		out := make([]string, 0, len(n.Content))
		for _, e := range n.Content {
			out = append(out, e.Value)
		}
		return out
	}
	return nil
}

// Event is what happened, for deciding which workflows run.
type Event struct {
	Name string // push, workflow_dispatch, …
	// Ref is the full ref: refs/heads/main or refs/tags/v1.
	Ref string
	// Paths are the changed files, for paths filters; nil means unknown,
	// and a paths filter then matches.
	Paths []string
}

// Triggered reports whether ev starts wf.
func (wf *Workflow) Triggered(ev Event) bool {
	f, ok := wf.On[ev.Name]
	if !ok {
		return false
	}
	if f == nil {
		return true
	}
	switch ev.Name {
	case "push", "pull_request", "pull_request_target":
	default:
		return true
	}
	branch, isBranch := strings.CutPrefix(ev.Ref, "refs/heads/")
	tag, isTag := strings.CutPrefix(ev.Ref, "refs/tags/")
	refFiltered := f.Branches != nil || f.BranchesIgnore != nil || f.Tags != nil || f.TagsIgnore != nil
	if refFiltered {
		switch {
		case isBranch:
			if f.Branches == nil && f.BranchesIgnore == nil {
				return false // only tags are listed
			}
			if !filterMatches(f.Branches, f.BranchesIgnore, branch) {
				return false
			}
		case isTag:
			if f.Tags == nil && f.TagsIgnore == nil {
				return false // only branches are listed
			}
			if !filterMatches(f.Tags, f.TagsIgnore, tag) {
				return false
			}
		}
	}
	if (f.Paths != nil || f.PathsIgnore != nil) && ev.Paths != nil {
		return slices.ContainsFunc(ev.Paths, func(p string) bool { return filterMatches(f.Paths, f.PathsIgnore, p) })
	}
	return true
}

// filterMatches applies an include list or an ignore list. Patterns that
// start with ! in an include list exclude what earlier patterns matched, as
// on GitHub.
func filterMatches(include, ignore []string, s string) bool {
	if include != nil {
		matched := false
		for _, p := range include {
			if neg, ok := strings.CutPrefix(p, "!"); ok {
				if Glob(neg, s) {
					matched = false
				}
			} else if Glob(p, s) {
				matched = true
			}
		}
		return matched
	}
	for _, p := range ignore {
		if Glob(p, s) {
			return false
		}
	}
	return true
}

// Glob matches GitHub's filter patterns: * matches anything but /, **
// matches anything, ? matches one character, + one or more of the one
// before it, and [] a character set.
func Glob(pattern, s string) bool {
	var re strings.Builder
	re.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		switch c {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				re.WriteString(".*")
				i++
			} else {
				re.WriteString("[^/]*")
			}
		case '?':
			re.WriteString(".")
		case '+':
			re.WriteString("+")
		case '[':
			end := strings.IndexByte(pattern[i:], ']')
			if end < 0 {
				re.WriteString(`\[`)
				continue
			}
			re.WriteString(pattern[i : i+end+1])
			i += end
		default:
			re.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	re.WriteString("$")
	ok, err := regexp.MatchString(re.String(), s)
	return err == nil && ok
}
