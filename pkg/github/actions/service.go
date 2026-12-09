// Package actions is github-local's Actions service: it holds workflow runs,
// starts GitHub's runner in a container for each job, and answers the
// runner's calls (broker, run service, Results) as GitHub's service does.
package actions

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/github/expr"
	"github.com/6cclab/stackyard/pkg/github/workflow"
)

// Run and job states and conclusions, as GitHub's API names them.
const (
	StatusQueued     = "queued"
	StatusInProgress = "in_progress"
	StatusCompleted  = "completed"

	ConclusionSuccess   = "success"
	ConclusionFailure   = "failure"
	ConclusionCancelled = "cancelled"
	ConclusionSkipped   = "skipped"
)

// Runtime runs a runner container until it exits. containers.Docker is the
// real one.
type Runtime interface {
	Run(ctx context.Context, c containers.Container, log io.Writer) (int, error)
}

// Service is the Actions service.
type Service struct {
	runtime Runtime
	// baseURL is where runner containers reach github-local.
	baseURL string
	image   func(labels []string) string
	labels  map[string]string
	now     func() time.Time
	// pollWait is how long a broker poll waits for a job before it answers
	// empty. The runner times out a poll after 100 s.
	pollWait time.Duration

	ctx    context.Context // ends the runner containers
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// cancelGrace is how long a cancelled job's runner gets to finish its
	// cleanup before its container is stopped.
	cancelGrace time.Duration
	// runsDir keeps finished runs, so they're there after a restart; ""
	// keeps them in memory only.
	runsDir string
	keep    int

	mu      sync.Mutex
	changed chan struct{} // closed and replaced on every change
	runs    []*Run        // by ID, oldest first; IDs can have gaps once old runs are pruned
	lastRun int64
	jobs    map[string]*Job
	// byRunnerToken and byJobToken find the job a runner's or a job's
	// bearer token belongs to.
	byRunnerToken map[string]*Job
	byJobToken    map[string]*Job
	byGitHubToken map[string]*Job
	nextRunner    int64

	actions *actionCache
}

// Options configure a Service.
type Options struct {
	Runtime Runtime
	// BaseURL is where runner containers reach github-local, without a
	// slash at the end.
	BaseURL string
	// Image picks the image for a job's runs-on labels.
	Image func(labels []string) string
	// Labels go on every runner container, so github-local can find them.
	Labels map[string]string
	Now    func() time.Time
	// PollWait is how long a broker poll waits; 30 s if zero.
	PollWait time.Duration
	// Actions finds and downloads the actions jobs use; GitHubActions if
	// nil. ActionCacheDir keeps what it downloads.
	Actions        ActionSource
	ActionCacheDir string
	// RunsDir keeps finished runs across restarts; "" keeps them in
	// memory only.
	RunsDir string
	// CancelGrace is how long a cancelled job's runner gets to run its
	// cleanup (post steps, if: always()) before its container is stopped;
	// 5 min 30 s if zero, past the 5 minutes the runner is told it has.
	CancelGrace time.Duration
	// KeepRuns is how many finished runs to keep, the newest; 100 if zero.
	KeepRuns int
}

// New starts an Actions service with no runs.
func New(o Options) *Service {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.PollWait == 0 {
		o.PollWait = 30 * time.Second
	}
	if o.Actions == nil {
		o.Actions = GitHubActions{}
	}
	if o.KeepRuns == 0 {
		o.KeepRuns = 100
	}
	if o.CancelGrace == 0 {
		o.CancelGrace = cancelTimeout + 30*time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		runtime: o.Runtime, baseURL: strings.TrimSuffix(o.BaseURL, "/"), image: o.Image, labels: o.Labels,
		now: o.Now, pollWait: o.PollWait, ctx: ctx, cancel: cancel, cancelGrace: o.CancelGrace, runsDir: o.RunsDir, keep: o.KeepRuns,
		changed: make(chan struct{}), jobs: map[string]*Job{},
		byRunnerToken: map[string]*Job{}, byJobToken: map[string]*Job{}, byGitHubToken: map[string]*Job{},
		actions: &actionCache{source: o.Actions, dir: o.ActionCacheDir},
	}
	s.load()
	return s
}

// Close stops every runner container and waits for them to go.
func (s *Service) Close() {
	s.cancel()
	s.wg.Wait()
}

// Run is one workflow run.
type Run struct {
	ID         int64     `json:"id"`
	Name       string    `json:"name"`
	Path       string    `json:"path"`
	Event      string    `json:"event"`
	Ref        string    `json:"ref"`
	SHA        string    `json:"head_sha"`
	Repository string    `json:"repository"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	Jobs       []*Job    `json:"jobs"`
	// Request is what started the run, with what was filled in from the
	// repository: sending it again re-runs the workflow at the same commit.
	Request RunRequest `json:"request"`
	// Cancelling is set once the run is cancelled, until its jobs have
	// stopped.
	Cancelling bool `json:"cancelling,omitempty"`

	info   RunInfo
	planID string
	events []Event
	// gitDir is the repository's git directory, which checkout fetches from.
	gitDir string
}

// Job is one job of a run.
type Job struct {
	// ID is unique in the run: the job's key in the workflow, or for a
	// matrix's job its key and values (test (ubuntu-latest, 20)).
	ID string `json:"id"`
	// Key is the job's key in the workflow, which a matrix's jobs share.
	Key         string            `json:"key,omitempty"`
	Name        string            `json:"name"`
	Status      string            `json:"status"`
	Conclusion  string            `json:"conclusion,omitempty"`
	StartedAt   *time.Time        `json:"started_at,omitempty"`
	CompletedAt *time.Time        `json:"completed_at,omitempty"`
	Steps       []*Step           `json:"steps"`
	Outputs     map[string]string `json:"outputs,omitempty"`
	Runner      string            `json:"runner_name,omitempty"`
	// Needs are the jobs this one waits for.
	Needs []string `json:"needs,omitempty"`
	// Matrix is a matrix job's values (its matrix context).
	Matrix *expr.Object `json:"matrix,omitempty"`

	run         *Run
	spec        *workflow.Job
	guid        string
	timeline    string
	requestID   int64
	stepIDs     []string
	runnerToken string
	jobToken    string
	githubToken string
	assigned    bool               // handed to its runner's broker poll
	stop        context.CancelFunc // stops its runner's container
	// cancelRequested is set when the job is to stop (its run was
	// cancelled, or a matrix leg failed); cancelSent once its runner has
	// been told.
	cancelRequested bool
	cancelSent      bool
	// expanded is set once a job with a strategy has been made into its
	// matrix's jobs, or a matrix job is one of them.
	expanded        bool
	group           *matrixGroup // the matrix the job is part of, if any
	strategy        map[string]any
	continueOnError bool
	jobLog          []byte
	runnerOut       *tail
}

// Step is one step of a job, as the runner reports it.
type Step struct {
	// ID is the runner's ID for the step, which its log lines carry.
	ID         string `json:"id"`
	Number     int    `json:"number"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion,omitempty"`

	log []byte
}

// Event is something that happened in a run, for followers: a log line, a
// job or step changing state, or the run finishing.
type Event struct {
	Type       string `json:"type"` // line, step, job or run
	Job        string `json:"job,omitempty"`
	Step       string `json:"step,omitempty"`
	StepID     string `json:"step_id,omitempty"`
	Text       string `json:"text,omitempty"`
	Status     string `json:"status,omitempty"`
	Conclusion string `json:"conclusion,omitempty"`
}

// RunRequest starts the workflows an event triggers in a repository.
type RunRequest struct {
	// Dir is the repository's working tree on this machine.
	Dir string `json:"dir"`
	// Event is push (the default) or workflow_dispatch.
	Event string `json:"event"`
	// Workflow, when set, runs only the workflow with this file name
	// (ci.yml) or name.
	Workflow string `json:"workflow,omitempty"`
	// Ref, SHA and Repository default to the working tree's branch, commit
	// and origin remote.
	Ref        string            `json:"ref,omitempty"`
	SHA        string            `json:"sha,omitempty"`
	Repository string            `json:"repository,omitempty"`
	Actor      string            `json:"actor,omitempty"`
	Inputs     map[string]string `json:"inputs,omitempty"`
}

// Start creates a run for each workflow the request's event triggers, and
// starts their first jobs.
func (s *Service) Start(req RunRequest) ([]*Run, error) {
	switch req.Event {
	case "":
		req.Event = "push"
	case "push", "workflow_dispatch":
	default:
		return nil, fmt.Errorf("github-local runs push and workflow_dispatch workflows, not %s yet", req.Event)
	}
	if req.Actor == "" {
		req.Actor = "local"
	}
	if err := fillFromGit(&req); err != nil {
		return nil, err
	}
	gitDir, err := git(req.Dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return nil, fmt.Errorf("%s isn't a git repository: %w", req.Dir, err)
	}
	wfs, err := workflow.LoadDir(req.Dir)
	if err != nil {
		return nil, err
	}
	var chosen []*workflow.Workflow
	for _, wf := range wfs {
		if req.Workflow != "" && !matchesWorkflow(wf, req.Workflow) {
			continue
		}
		if wf.Triggered(workflow.Event{Name: req.Event, Ref: req.Ref}) {
			chosen = append(chosen, wf)
		}
	}
	if len(chosen) == 0 {
		what := "workflow in " + workflow.Dir
		if req.Workflow != "" {
			what = "workflow named " + req.Workflow
		}
		return nil, fmt.Errorf("no %s runs on %s for %s", what, req.Event, req.Ref)
	}
	if req.Event == "workflow_dispatch" {
		for _, wf := range chosen {
			if err := checkInputs(wf, req.Inputs); err != nil {
				return nil, err
			}
		}
	}
	for _, wf := range chosen {
		for _, j := range wf.Jobs {
			if err := Supported(j); err != nil {
				return nil, fmt.Errorf("%s: jobs.%s: %w", wf.Path, j.ID, err)
			}
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*Run
	for _, wf := range chosen {
		s.lastRun++
		id := s.lastRun
		r := &Run{
			ID: id, Name: wf.Name, Path: wf.Path, Event: req.Event, Ref: req.Ref, SHA: req.SHA,
			Repository: req.Repository, Status: StatusQueued, CreatedAt: s.now().UTC(), planID: newGUID(),
			gitDir: gitDir, Request: req,
		}
		r.Request.Workflow = wf.Path
		r.info = RunInfo{
			Repository: req.Repository, Event: req.Event, Ref: req.Ref, SHA: req.SHA, Actor: req.Actor,
			RunID: id, RunNumber: id, RunAttempt: 1, Workflow: wf, Inputs: withDefaults(wf, req),
		}
		r.info.Payload = payload(r.info)
		for _, spec := range wf.Jobs {
			j := &Job{ID: spec.ID, Key: spec.ID, Name: spec.Name, Status: StatusQueued, Needs: spec.Needs, run: r, spec: spec, guid: newGUID(), timeline: newGUID()}
			for range spec.Steps {
				j.stepIDs = append(j.stepIDs, newGUID())
			}
			r.Jobs = append(r.Jobs, j)
			s.jobs[j.guid] = j
		}
		s.runs = append(s.runs, r)
		out = append(out, r)
		s.schedule(r)
	}
	s.notify()
	return out, nil
}

func matchesWorkflow(wf *workflow.Workflow, name string) bool {
	return wf.Name == name || wf.Path == name || strings.TrimPrefix(wf.Path, workflow.Dir+"/") == name
}

func checkInputs(wf *workflow.Workflow, given map[string]string) error {
	f := wf.On["workflow_dispatch"]
	for name := range given {
		if f == nil || f.Inputs == nil {
			return fmt.Errorf("%s takes no inputs, and got %s", wf.Path, name)
		}
		if _, ok := f.Inputs[name]; !ok {
			return fmt.Errorf("%s has no input %s", wf.Path, name)
		}
	}
	if f == nil {
		return nil
	}
	for name, in := range f.Inputs {
		if _, ok := given[name]; !ok && in.Required && in.Default == "" {
			return fmt.Errorf("%s needs the input %s", wf.Path, name)
		}
		if v, ok := given[name]; ok && in.Type == "choice" && !slices.Contains(in.Options, v) {
			return fmt.Errorf("%s: input %s is %q, and has to be one of %s", wf.Path, name, v, strings.Join(in.Options, ", "))
		}
	}
	return nil
}

func withDefaults(wf *workflow.Workflow, req RunRequest) map[string]string {
	out := map[string]string{}
	if f := wf.On[req.Event]; f != nil {
		for name, in := range f.Inputs {
			out[name] = in.Default
		}
	}
	for k, v := range req.Inputs {
		out[k] = v
	}
	return out
}

// payload is the event's webhook payload, as much of it as a local run
// knows.
func payload(info RunInfo) map[string]any {
	owner, name, _ := strings.Cut(info.Repository, "/")
	repo := map[string]any{"full_name": info.Repository, "name": name, "owner": map[string]any{"login": owner, "name": owner}}
	sender := map[string]any{"login": info.Actor}
	switch info.Event {
	case "workflow_dispatch":
		inputs := map[string]any{}
		for k, v := range info.Inputs {
			inputs[k] = v
		}
		return map[string]any{"ref": info.Ref, "inputs": inputs, "repository": repo, "sender": sender, "workflow": info.Workflow.Path}
	default:
		return map[string]any{
			"ref": info.Ref, "before": strings.Repeat("0", 40), "after": info.SHA,
			"repository": repo, "sender": sender, "pusher": map[string]any{"name": info.Actor},
			"head_commit": map[string]any{"id": info.SHA},
		}
	}
}

// schedule starts or skips each queued job whose needs have finished, and
// finishes the run when no job is left. s.mu is held.
func (s *Service) schedule(r *Run) {
	for progress := true; progress; {
		progress = false
		for _, j := range r.Jobs {
			if j.Status != StatusQueued || j.runnerToken != "" {
				continue
			}
			if r.Cancelling {
				s.finishJob(j, ConclusionCancelled)
				progress = true
				continue
			}
			needs, ready := s.needs(r, j)
			if !ready {
				continue
			}
			contexts := s.jobContexts(r, needs)
			if j.group == nil { // a matrix's jobs share their job's if:
				run, err := jobRuns(j.spec.If, needs, contexts, r.Cancelling)
				if err != nil || !run {
					if err != nil {
						s.event(r, Event{Type: "line", Job: j.ID, Text: fmt.Sprintf("jobs.%s.if: %v", j.Key, err)})
					}
					s.finishJob(j, map[bool]string{true: ConclusionFailure, false: ConclusionSkipped}[err != nil])
					progress = true
					continue
				}
			}
			if j.spec.Strategy != nil && !j.expanded {
				if err := s.expand(r, j, contexts); err != nil {
					s.event(r, Event{Type: "line", Job: j.ID, Text: err.Error()})
					s.finishJob(j, ConclusionFailure)
				}
				// r.Jobs changed: look again from the start.
				progress = true
				break
			}
			if j.group != nil && j.group.maxParallel > 0 && running(r, j.group) >= j.group.maxParallel {
				continue
			}
			env := j.env(contexts)
			labels, err := j.labels(env)
			if err != nil {
				s.event(r, Event{Type: "line", Job: j.ID, Text: err.Error()})
				s.finishJob(j, ConclusionFailure)
				progress = true
				continue
			}
			if j.group == nil {
				j.Name = interpolateName(j.spec.Name, env)
			}
			s.startRunner(j, labels)
		}
	}
	for _, j := range r.Jobs {
		if j.Status != StatusCompleted {
			if j.Status == StatusInProgress || j.runnerToken != "" {
				r.Status = StatusInProgress
			}
			return
		}
	}
	r.Status, r.Conclusion, r.Cancelling = StatusCompleted, ConclusionSuccess, false
	for _, j := range r.Jobs {
		switch j.conclusion() {
		case ConclusionFailure:
			r.Conclusion = ConclusionFailure
		case ConclusionCancelled:
			if r.Conclusion != ConclusionFailure {
				r.Conclusion = ConclusionCancelled
			}
		}
	}
	s.event(r, Event{Type: "run", Status: r.Status, Conclusion: r.Conclusion})
	s.save(r)
}

// needs returns the results of the jobs j needs, and whether all of them
// have finished. A job that ran as a matrix counts once, all its jobs
// together.
func (s *Service) needs(r *Run, j *Job) (map[string]Need, bool) {
	out := map[string]Need{}
	for _, id := range j.spec.Needs {
		var legs []*Job
		for _, other := range r.Jobs {
			if other.Key != id {
				continue
			}
			if other.Status != StatusCompleted {
				return nil, false
			}
			legs = append(legs, other)
		}
		if len(legs) > 0 {
			out[id] = combine(legs)
		}
	}
	return out, true
}

// jobRuns decides a job's if: from the results of the jobs it needs and
// the contexts a job's if: has. Without a status function it runs only when
// every job it needs succeeded, as on GitHub.
func jobRuns(cond string, needs map[string]Need, contexts map[string]any, cancelled bool) (bool, error) {
	allSucceeded, anyFailed := true, false
	for _, n := range needs {
		if n.Result != ConclusionSuccess {
			allSucceeded = false
		}
		if n.Result == ConclusionFailure {
			anyFailed = true
		}
	}
	env := expr.Env{Contexts: contexts, Status: func(name string) bool {
		switch name {
		case "success":
			return allSucceeded && !cancelled
		case "failure":
			return anyFailed
		case "cancelled":
			return cancelled
		}
		return true // always()
	}}
	if env.Contexts == nil {
		env.Contexts = map[string]any{"needs": needsContext(needs)}
	}
	v, err := expr.Eval(Condition(cond), env)
	if err != nil {
		return false, err
	}
	return expr.Truthy(v), nil
}

// startRunner starts an ephemeral runner container for j, in the image for
// its runs-on labels. s.mu is held.
func (s *Service) startRunner(j *Job, runsOn []string) {
	s.nextRunner++
	id := s.nextRunner
	j.runnerToken, j.jobToken = newToken(), JWT(map[string]any{
		"iss": "github-local", "aud": "github-local", "orch_id": j.run.planID + "." + j.ID,
		"nbf": s.now().Unix(), "exp": s.now().Add(24 * time.Hour).Unix(),
	})
	j.githubToken = "ghs_" + newToken()[:36]
	s.byGitHubToken[j.githubToken] = j
	j.requestID = id
	j.Runner = fmt.Sprintf("github-local-%d", id)
	j.runnerOut = &tail{max: 40}
	s.byRunnerToken[j.runnerToken] = j
	s.byJobToken[j.jobToken] = j
	labels := map[string]string{"github-local.run": fmt.Sprint(j.run.ID), "github-local.job": j.ID}
	for k, v := range s.labels {
		labels[k] = v
	}
	c := containers.Container{
		Image:   s.image(runsOn),
		Name:    fmt.Sprintf("github-local-%s-run%d-%s", stateLabel(s.labels), j.run.ID, safeName(j.ID)),
		Labels:  labels,
		Command: []string{"/home/runner/run.sh"},
		Args:    []string{"--jitconfig", JITConfig(s.baseURL, j.Runner, id, j.runnerToken)},
	}
	s.event(j.run, Event{Type: "job", Job: j.ID, Status: StatusQueued, Text: "Starting a runner (" + c.Image + ")"})
	ctx, stop := context.WithCancel(s.ctx)
	j.stop = stop
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer stop()
		code, err := s.runtime.Run(ctx, c, j.runnerOut)
		s.mu.Lock()
		defer s.mu.Unlock()
		if j.Status == StatusCompleted {
			return
		}
		// The runner stopped before it reported the job: say why, from its
		// own output.
		why := fmt.Sprintf("The runner exited (status %d) before the job finished.", code)
		if err != nil {
			why = "The runner container failed: " + err.Error()
		}
		conclusion := ConclusionFailure
		switch {
		case s.ctx.Err() != nil:
			why, conclusion = "github-local stopped.", ConclusionCancelled
		case j.cancelRequested:
			why, conclusion = "The job was cancelled, and its runner was stopped.", ConclusionCancelled
		}
		s.event(j.run, Event{Type: "line", Job: j.ID, Text: why})
		if conclusion == ConclusionFailure {
			for _, line := range j.runnerOut.lines() {
				s.event(j.run, Event{Type: "line", Job: j.ID, Text: "runner: " + line})
			}
		}
		s.finishJob(j, conclusion)
		s.schedule(j.run)
		s.notify()
	}()
}

// finishJob records a job's conclusion. s.mu is held.
func (s *Service) finishJob(j *Job, conclusion string) {
	now := s.now().UTC()
	if j.StartedAt == nil && conclusion != ConclusionSkipped {
		j.StartedAt = &now
	}
	j.Status, j.Conclusion, j.CompletedAt = StatusCompleted, conclusion, &now
	s.event(j.run, Event{Type: "job", Job: j.ID, Status: j.Status, Conclusion: j.Conclusion})
	s.failFast(j)
}

// event appends to a run's events. s.mu is held; the caller notifies.
func (s *Service) event(r *Run, e Event) { r.events = append(r.events, e) }

// notify wakes everyone waiting for a change. s.mu is held.
func (s *Service) notify() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// Runs lists the runs, newest first.
func (s *Service) Runs() []*Run {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := slices.Clone(s.runs)
	slices.Reverse(out)
	return out
}

// Get returns a run, or nil.
func (s *Service) Get(id int64) *Run {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.find(id)
}

// find returns the run with this ID, or nil. s.mu is held.
func (s *Service) find(id int64) *Run {
	i, ok := slices.BinarySearchFunc(s.runs, id, func(r *Run, id int64) int { return int(r.ID - id) })
	if !ok {
		return nil
	}
	return s.runs[i]
}

// Events returns a run's events from index from on, waiting until there is
// at least one or ctx ends. done is true once the run has finished and
// every event has been returned.
func (s *Service) Events(ctx context.Context, id int64, from int) (events []Event, done bool, err error) {
	for {
		s.mu.Lock()
		r := s.find(id)
		if r == nil {
			s.mu.Unlock()
			return nil, false, fmt.Errorf("no run %d", id)
		}
		if from < len(r.events) {
			events = slices.Clone(r.events[from:])
		}
		done = r.Status == StatusCompleted && from+len(events) == len(r.events)
		wait := s.changed
		s.mu.Unlock()
		if len(events) > 0 || done {
			return events, done, nil
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
}

// snapshot copies a run under the lock, so it can be encoded while the
// runner's calls change the original.
func (s *Service) snapshot(r *Run) Run {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.copyRun(r)
}

// copyRun copies a run, its jobs and their steps. s.mu is held.
func (s *Service) copyRun(r *Run) Run {
	c := *r
	c.Jobs = make([]*Job, len(r.Jobs))
	for i, j := range r.Jobs {
		jc := *j
		jc.Steps = make([]*Step, len(j.Steps))
		for k, st := range j.Steps {
			sc := *st
			jc.Steps[k] = &sc
		}
		c.Jobs[i] = &jc
	}
	return c
}

func newGUID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func newToken() string {
	var b [20]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// safeName keeps a job ID usable in a container name.
func safeName(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '-'
	}, s)
}

func stateLabel(labels map[string]string) string {
	if v := labels[containers.LabelState]; v != "" {
		return v
	}
	return "local"
}

// tail keeps the last lines written to it: a runner's output, for saying
// why it stopped.
type tail struct {
	mu      sync.Mutex
	max     int
	buf     []string
	partial string
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	text := t.partial + string(p)
	parts := strings.Split(text, "\n")
	t.partial = parts[len(parts)-1]
	for _, line := range parts[:len(parts)-1] {
		t.buf = append(t.buf, strings.TrimRight(line, "\r"))
		if len(t.buf) > t.max {
			t.buf = t.buf[1:]
		}
	}
	return len(p), nil
}

func (t *tail) lines() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := slices.Clone(t.buf)
	if t.partial != "" {
		out = append(out, t.partial)
	}
	return out
}

var errNoJob = errors.New("no job for this token")
