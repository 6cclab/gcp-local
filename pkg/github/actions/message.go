package actions

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/6cclab/stackyard/pkg/github/expr"
	"github.com/6cclab/stackyard/pkg/github/workflow"
)

// The runner's wire format is in actions/runner's src/Sdk (AgentJobRequestMessage,
// PipelineContextData, TemplateToken). github-local speaks its V2 flow: the
// broker hands out a RunnerJobRequest, the run service serves the job and
// takes its result, and the Results service takes step status and logs.

// RunnerJobRequest is the job message type that keeps the runner on the V2
// flow: with any other type it reports to the legacy pipelines APIs
// (actions/runner Runner.Listener/JobDispatcher.cs, _isRunServiceJob).
const RunnerJobRequest = "RunnerJobRequest"

// Paths the runner calls, under the runner-facing base URL. Each base ends in
// a slash: the runner joins paths with new Uri(base, "relative"), which
// drops a last segment without one.
const (
	RunnerPrefix   = "/_runner/"
	brokerPath     = RunnerPrefix + "broker/"
	runServicePath = RunnerPrefix + "runservice/"
	resultsPath    = RunnerPrefix + "results/"
	feedPath       = RunnerPrefix + "feed"
	blobPath       = RunnerPrefix + "blob/"
	actionsPath    = RunnerPrefix + "actions/"
)

// RunInfo is what every job of a run shares: the repository, the event and
// the run's numbers.
type RunInfo struct {
	// Repository is owner/name.
	Repository string
	Event      string
	// Payload is the event's webhook payload (github.event).
	Payload    map[string]any
	Ref, SHA   string
	Actor      string
	RunID      int64
	RunNumber  int64
	RunAttempt int64
	Workflow   *workflow.Workflow
	// Inputs are workflow_dispatch's inputs.
	Inputs map[string]string
}

// Need is a finished job another job needs, for the needs context.
type Need struct {
	Result  string // success, failure, cancelled or skipped
	Outputs map[string]string
}

// JobSpec is one job's message, before it's JSON.
type JobSpec struct {
	Run       RunInfo
	Job       *workflow.Job
	Needs     map[string]Need
	PlanID    string
	JobID     string // the job's GUID: its timeline record and Results ID
	Timeline  string
	RequestID int64
	// StepIDs are the steps' GUIDs, in order.
	StepIDs []string
	// BaseURL is where the runner reaches github-local, without a slash at
	// the end (http://host.docker.internal:9901).
	BaseURL string
	// AccessToken authenticates the job's calls to the run service and
	// Results; GitHubToken is GITHUB_TOKEN.
	AccessToken, GitHubToken string
	LockedUntil              time.Time
	// DisplayName is the job's name as shown, its name: evaluated (and a
	// matrix's values); Job.Name if empty.
	DisplayName string
	// Matrix and Strategy are the job's matrix and strategy contexts; nil
	// for a job without a matrix.
	Matrix   *expr.Object
	Strategy map[string]any
}

// Message builds the job message the run service answers acquirejob with.
func Message(s JobSpec) (map[string]any, error) {
	if err := Supported(s.Job); err != nil {
		return nil, err
	}
	if len(s.StepIDs) != len(s.Job.Steps) {
		return nil, fmt.Errorf("%d step IDs for %d steps", len(s.StepIDs), len(s.Job.Steps))
	}
	steps := make([]any, 0, len(s.Job.Steps))
	names := map[string]int{}
	for i, n := range s.Job.Steps {
		step, err := actionStep(n, s.StepIDs[i], names)
		if err != nil {
			return nil, fmt.Errorf("jobs.%s.steps[%d]: %w", s.Job.ID, i, err)
		}
		steps = append(steps, step)
	}
	var env, defaults []any
	for _, n := range []*yaml.Node{s.Run.Workflow.Env, s.Job.Env} {
		if n != nil {
			env = append(env, workflow.Token(n))
		}
	}
	if merged := mergeDefaults(s.Run.Workflow.Defaults, s.Job.Defaults); merged != nil {
		defaults = []any{workflow.Token(merged)}
	}
	msg := map[string]any{
		"messageType": RunnerJobRequest,
		"plan": map[string]any{
			"scopeIdentifier": "00000000-0000-0000-0000-000000000000",
			"planType":        "actions",
			"version":         12,
			"planId":          s.PlanID,
		},
		"timeline":       map[string]any{"id": s.Timeline, "changeId": 1},
		"jobId":          s.JobID,
		"jobDisplayName": cmp.Or(s.DisplayName, s.Job.Name),
		"jobName":        s.Job.ID,
		"requestId":      s.RequestID,
		"lockedUntil":    s.LockedUntil.UTC().Format(time.RFC3339),
		"resources": map[string]any{
			"endpoints": []any{map[string]any{
				"name": "SystemVssConnection",
				"url":  s.BaseURL + runServicePath,
				"authorization": map[string]any{
					"scheme":     "OAuth",
					"parameters": map[string]any{"AccessToken": s.AccessToken},
				},
				"data": map[string]any{
					"FeedStreamUrl": wsURL(s.BaseURL) + feedPath,
				},
				"isShared": false,
				"isReady":  true,
			}},
		},
		"variables": map[string]any{
			"system.github.token":            map[string]any{"value": s.GitHubToken, "isSecret": true},
			"system.github.job":              map[string]any{"value": s.Job.ID, "isSecret": false},
			"system.github.results_endpoint": map[string]any{"value": s.BaseURL + resultsPath, "isSecret": false},
			// The runner asks Launch where to download each action, at
			// /actions/build/… on this host (Runner.Worker/ActionManager.cs).
			"system.github.launch_endpoint": map[string]any{"value": s.BaseURL + "/", "isSecret": false},
			"system.runnerEnvironment":      map[string]any{"value": "self-hosted", "isSecret": false},
		},
		"contextData": contextData(s),
		"steps":       steps,
	}
	if env != nil {
		msg["environmentVariables"] = env
	}
	if defaults != nil {
		msg["defaults"] = defaults
	}
	if s.Job.Outputs != nil {
		msg["jobOutputs"] = workflow.Token(s.Job.Outputs)
	}
	return msg, nil
}

// Supported says what in a job github-local can't run yet, so a run fails
// with that reason instead of a runner error.
func Supported(j *workflow.Job) error {
	var missing []string
	if j.Uses != "" {
		missing = append(missing, "calling a reusable workflow (jobs.<id>.uses)")
	}
	if j.Container != nil {
		missing = append(missing, "container")
	}
	if j.Services != nil {
		missing = append(missing, "services")
	}
	for _, n := range j.Steps {
		if v := valueOf(n, "uses"); v != nil && strings.HasPrefix(v.Value, "docker://") {
			missing = append(missing, "Docker container actions (uses: "+v.Value+")")
			break
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("github-local can't run %s yet", strings.Join(missing, ", "))
}

// actionStep converts one workflow step to the runner's ActionStep. names
// counts the step names given so far: a step without an id: gets GitHub's
// generated name (__run, __actions_checkout), with _2, _3 … for repeats.
func actionStep(n *yaml.Node, id string, names map[string]int) (map[string]any, error) {
	if n.Kind != yaml.MappingNode {
		return nil, errors.New("a step is a mapping")
	}
	script, uses := valueOf(n, "run"), valueOf(n, "uses")
	var reference map[string]any
	var inputs *yaml.Node
	var generated, display string
	switch {
	case script != nil && uses != nil:
		return nil, errors.New("a step has run: or uses:, not both")
	case script != nil:
		reference = map[string]any{"type": "script"}
		inputs = &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{scalar("script"), script}}
		// The script handler reads workingDirectory; working-directory is
		// only defaults.run's spelling (Runner.Worker/Handlers/ScriptHandler.cs).
		for _, key := range [][2]string{{"shell", "shell"}, {"working-directory", "workingDirectory"}} {
			if v := valueOf(n, key[0]); v != nil {
				inputs.Content = append(inputs.Content, scalar(key[1]), v)
			}
		}
		generated, display = "__run", "Run "+firstLine(script.Value)
	case uses != nil:
		var err error
		reference, err = ActionReference(uses.Value)
		if err != nil {
			return nil, err
		}
		inputs = valueOf(n, "with")
		generated, display = "__"+generatedName(uses.Value), "Run "+uses.Value
	default:
		return nil, errors.New("a step needs run: or uses:")
	}
	name := generated
	if v := valueOf(n, "id"); v != nil {
		name = v.Value
	} else {
		names[generated]++
		if c := names[generated]; c > 1 {
			name += "_" + strconv.Itoa(c)
		}
	}
	step := map[string]any{
		"type":        "action",
		"id":          id,
		"name":        name,
		"contextName": name,
		"condition":   Condition(stringOf(n, "if")),
		"reference":   reference,
		// Only as a token, as GitHub sends it: a plain displayName would
		// also name the step's post step, which the runner calls "Post
		// <name>" itself (ActionRunner.cs, DisplayName).
		"displayNameToken": workflow.StringToken(display),
	}
	if inputs != nil {
		step["inputs"] = workflow.Token(inputs)
	}
	if v := valueOf(n, "name"); v != nil {
		step["displayNameToken"] = workflow.StringToken(v.Value)
	}
	if v := valueOf(n, "env"); v != nil {
		step["environment"] = workflow.Token(v)
	}
	if v := valueOf(n, "continue-on-error"); v != nil {
		step["continueOnError"] = workflow.Token(v)
	}
	if v := valueOf(n, "timeout-minutes"); v != nil {
		step["timeoutInMinutes"] = workflow.Token(v)
	}
	return step, nil
}

// ActionReference is the runner's reference to the action a uses: names:
// owner/repo[/path]@ref on GitHub, or ./path in the job's own workspace.
func ActionReference(uses string) (map[string]any, error) {
	if strings.HasPrefix(uses, "./") {
		return map[string]any{"type": "repository", "repositoryType": "self", "path": uses}, nil
	}
	spec, ref, found := strings.Cut(uses, "@")
	parts := strings.SplitN(spec, "/", 3)
	if !found || ref == "" || len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return nil, fmt.Errorf("uses: %s isn't an action: want owner/repo@ref, owner/repo/path@ref or ./path", uses)
	}
	r := map[string]any{"type": "repository", "repositoryType": "GitHub", "name": parts[0] + "/" + parts[1], "ref": ref}
	if len(parts) == 3 {
		r["path"] = parts[2]
	}
	return r, nil
}

// generatedName is a uses: value as GitHub names an unnamed step that runs
// it: actions/checkout@v4 becomes actions_checkout.
func generatedName(uses string) string {
	spec, _, _ := strings.Cut(uses, "@")
	spec = strings.TrimPrefix(spec, "./")
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, spec)
}

// mergeDefaults merges the workflow's and the job's defaults.run into one
// defaults mapping, the job's settings winning, as GitHub uses the most
// specific default. The runner can't merge them itself: it starts run's
// defaults afresh for each defaults token (Runner.Worker/JobExtension.cs).
func mergeDefaults(nodes ...*yaml.Node) *yaml.Node {
	run := &yaml.Node{Kind: yaml.MappingNode}
	for _, n := range nodes {
		if n == nil {
			continue
		}
		r := valueOf(n, "run")
		if r == nil || r.Kind != yaml.MappingNode {
			continue
		}
		for i := 0; i+1 < len(r.Content); i += 2 {
			key, value := r.Content[i], r.Content[i+1]
			replaced := false
			for k := 0; k+1 < len(run.Content); k += 2 {
				if run.Content[k].Value == key.Value {
					run.Content[k+1], replaced = value, true
				}
			}
			if !replaced {
				run.Content = append(run.Content, key, value)
			}
		}
	}
	if len(run.Content) == 0 {
		return nil
	}
	return &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{scalar("run"), run}}
}

var statusFunction = regexp.MustCompile(`\b(success|failure|always|cancelled)\s*\(`)

// Condition is a step's or job's if:, as the runner evaluates it: without
// a status function it only runs after success, as on GitHub.
func Condition(expr string) string {
	expr = strings.TrimSpace(expr)
	if strings.HasPrefix(expr, "${{") && strings.HasSuffix(expr, "}}") {
		expr = strings.TrimSpace(expr[3 : len(expr)-2])
	}
	switch {
	case expr == "":
		return "success()"
	case statusFunction.MatchString(expr):
		return expr
	}
	return "success() && (" + expr + ")"
}

func contextData(s JobSpec) map[string]any {
	inputs := map[string]any{}
	for k, v := range s.Run.Inputs {
		inputs[k] = v
	}
	strategy := s.Strategy
	if strategy == nil {
		strategy = map[string]any{"fail-fast": true, "job-index": 0, "job-total": 1, "max-parallel": 1}
	}
	var matrix any
	if s.Matrix != nil {
		matrix = ContextValue(expr.Plain(s.Matrix))
	}
	return map[string]any{
		"github": ContextValue(githubContext(s.Run, s.BaseURL)),
		"needs":  ContextValue(needsContext(s.Needs)),
		"inputs": ContextValue(inputs),
		"vars":   ContextValue(map[string]any{}),
		// The runner expands an expression only when every context its place
		// allows is present: an action's input defaults allow strategy and
		// matrix (Runner.Worker/action_yaml.json), so a job without a matrix
		// still has both, as on GitHub.
		"strategy": ContextValue(strategy),
		"matrix":   matrix,
	}
}

// githubContext is the github context of a run's jobs.
func githubContext(run RunInfo, baseURL string) map[string]any {
	owner, _, _ := strings.Cut(run.Repository, "/")
	refName, refType := run.Ref, ""
	if b, ok := strings.CutPrefix(run.Ref, "refs/heads/"); ok {
		refName, refType = b, "branch"
	} else if t, ok := strings.CutPrefix(run.Ref, "refs/tags/"); ok {
		refName, refType = t, "tag"
	}
	wf := run.Workflow
	return map[string]any{
		"repository":          run.Repository,
		"repository_owner":    owner,
		"server_url":          baseURL,
		"api_url":             baseURL + "/api/v3",
		"graphql_url":         baseURL + "/api/graphql",
		"event_name":          run.Event,
		"event":               orEmpty(run.Payload),
		"actor":               run.Actor,
		"triggering_actor":    run.Actor,
		"run_id":              strconv.FormatInt(run.RunID, 10),
		"run_number":          strconv.FormatInt(run.RunNumber, 10),
		"run_attempt":         strconv.FormatInt(run.RunAttempt, 10),
		"workflow":            wf.Name,
		"workflow_ref":        run.Repository + "/" + wf.Path + "@" + run.Ref,
		"workflow_sha":        run.SHA,
		"sha":                 run.SHA,
		"ref":                 run.Ref,
		"ref_name":            refName,
		"ref_type":            refType,
		"head_ref":            "",
		"base_ref":            "",
		"retention_days":      "90",
		"repository_id":       "1",
		"repository_owner_id": "1",
	}
}

// needsContext is the needs context: each needed job's result and outputs.
func needsContext(needs map[string]Need) map[string]any {
	out := map[string]any{}
	for id, n := range needs {
		outputs := map[string]any{}
		for k, v := range n.Outputs {
			outputs[k] = v
		}
		out[id] = map[string]any{"result": n.Result, "outputs": outputs}
	}
	return out
}

// ContextValue encodes a value as the runner's PipelineContextData:
// scalars as bare JSON, a map as {"t":2,"d":[{"k","v"}]} and a slice as
// {"t":1,"a":[…]}, with keys in sorted order.
func ContextValue(v any) any {
	switch v := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		d := make([]any, 0, len(keys))
		for _, k := range keys {
			d = append(d, map[string]any{"k": k, "v": ContextValue(v[k])})
		}
		if len(d) == 0 {
			return map[string]any{"t": 2}
		}
		return map[string]any{"t": 2, "d": d}
	case []any:
		a := make([]any, 0, len(v))
		for _, e := range v {
			a = append(a, ContextValue(e))
		}
		if len(a) == 0 {
			return map[string]any{"t": 1}
		}
		return map[string]any{"t": 1, "a": a}
	case int:
		return float64(v)
	case int64:
		return float64(v)
	}
	return v
}

// JWT is a JWT-shaped token with these claims and no signature. The runner
// parses the job's access token as a JWT without checking a signature
// (Runner.Listener/JobDispatcher.cs); nothing else reads it.
func JWT(claims map[string]any) string {
	enc := base64.RawURLEncoding
	header, _ := json.Marshal(map[string]any{"typ": "JWT", "alg": "none"})
	body, _ := json.Marshal(claims)
	return enc.EncodeToString(header) + "." + enc.EncodeToString(body) + "."
}

// JITConfig is the runner's --jitconfig: the base64 of a JSON map from the
// runner's config file names to their base64 content. The runner then needs
// no config.sh registration (Runner.Listener/Runner.cs). It authenticates
// with a static bearer token (the OAuthAccessToken scheme) and talks to the
// broker at baseURL.
func JITConfig(baseURL, name string, id int64, token string) string {
	enc := base64.StdEncoding
	runner, _ := json.Marshal(map[string]any{
		"agentId":       id,
		"agentName":     name,
		"poolId":        1,
		"poolName":      "Default",
		"ephemeral":     true,
		"disableUpdate": true,
		"workFolder":    "_work",
		"serverUrlV2":   baseURL + brokerPath,
		"useV2Flow":     true,
	})
	creds, _ := json.Marshal(map[string]any{"Scheme": "OAuthAccessToken", "Data": map[string]string{"token": token}})
	files, _ := json.Marshal(map[string]string{
		".runner":      enc.EncodeToString(runner),
		".credentials": enc.EncodeToString(creds),
	})
	return enc.EncodeToString(files)
}

func wsURL(base string) string {
	if rest, ok := strings.CutPrefix(base, "https://"); ok {
		return "wss://" + rest
	}
	return "ws://" + strings.TrimPrefix(base, "http://")
}

func valueOf(n *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

func stringOf(n *yaml.Node, key string) string {
	if v := valueOf(n, key); v != nil {
		return v.Value
	}
	return ""
}

func scalar(s string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s} }

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	line, _, _ := strings.Cut(s, "\n")
	return line
}

func orEmpty(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}
