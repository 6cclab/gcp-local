package asl

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

type Result struct {
	Value   any
	Failure *Failure
}

// Task represents asynchronous work. Poll is called only by the interpreter.
type Task interface {
	Poll(now time.Time) (Result, bool)
	Cancel()
}

type Hooks struct {
	StartTask func(resource, token string, input any, timeout, heartbeat time.Duration, now time.Time, emit func(string, Object)) Task
	Event     func(kind string, details Object) int
	Random    func() float64
	UUID      func() string
	Inspect   func(field string, value any)
	// StartMapRun runs a distributed Map state's child workflows. The interpreter
	// polls the task until the Map Run finishes.
	StartMapRun func(spec MapRunSpec, now time.Time, emit func(string, Object)) Task
}

type Run struct {
	definition       *Definition
	hooks            *Hooks
	context          Object
	vars             Object
	current          string
	input            any
	effective        any
	output           any
	started          time.Time
	wake             time.Time
	entered          bool
	done             bool
	failure          *Failure
	task             Task
	children         []*Run
	childInputs      []any
	childDefs        []*Definition
	childResults     []any
	completed        map[int]any
	resumed          map[int]any
	nextChild        int
	concurrency      int
	active           []int
	failedChildren   int
	toleratedCount   float64
	toleratedPercent float64
	hasTolerance     bool
	retries          map[int]int
	retryCount       int
	test             *StateTest
	now              time.Time
}

func NewRun(definition *Definition, input any, context Object, hooks *Hooks) *Run {
	return &Run{definition: definition, hooks: hooks, context: maps.Clone(context), vars: Object{}, current: definition.Start, input: input}
}

func (r *Run) Result() (Result, bool) { return Result{r.output, r.failure}, r.done }

func (r *Run) Cancel() {
	if r.task != nil {
		r.task.Cancel()
		r.task = nil
	}
	for _, child := range r.children {
		if child != nil {
			child.Cancel()
		}
	}
}

// Checkpoint contains the data needed to redrive a stopped state.
type Checkpoint struct {
	State     string
	Input     any
	Variables Object
	Completed map[int]any
}

func (r *Run) Checkpoint() Checkpoint {
	return Checkpoint{r.current, r.input, r.vars, r.completed}
}

func (r *Run) Restore(checkpoint Checkpoint) {
	if _, exists := r.definition.States[checkpoint.State]; !exists {
		return
	}
	r.current, r.input = checkpoint.State, checkpoint.Input
	r.vars = maps.Clone(checkpoint.Variables)
	if r.vars == nil {
		r.vars = Object{}
	}
	r.resumed = checkpoint.Completed
}

// StateTest stops an interpreter after one state and records its transition.
type StateTest struct {
	Status  string
	Next    string
	Details Object
}

func (r *Run) TestState(name string, variables Object, retryCount int) *StateTest {
	r.current = name
	maps.Copy(r.vars, variables)
	r.retryCount = retryCount
	r.test = &StateTest{}
	return r.test
}

func (r *Run) inspect(field string, value any) {
	if r.hooks.Inspect != nil {
		r.hooks.Inspect(field, value)
	}
}

func (r *Run) event(kind string, details Object) {
	if r.hooks.Event != nil {
		r.hooks.Event(kind, details)
	}
}

func (r *Run) env(input any) Env {
	return Env{Input: input, Context: r.context, Vars: r.vars, Random: r.hooks.Random, UUID: r.hooks.UUID}
}

// language is the query language of a state: its own, or its machine's.
func (r *Run) language(state Object) string {
	if language := String(state, "QueryLanguage"); language != "" {
		return language
	}
	if r.definition.Language != "" {
		return r.definition.Language
	}
	return JSONPath
}

func (r *Run) query(input any) Query {
	return Query{Input: input, Context: r.context, Vars: r.vars, Now: r.now, Random: r.hooks.Random, UUID: r.hooks.UUID}
}

// Step advances runnable states until the run needs a clock tick or a task result.
func (r *Run) Step(now time.Time) {
	if r.done {
		return
	}
	r.now = now
	if !r.wake.IsZero() && now.Before(r.wake) {
		return
	}
	// Bound the work of cyclic machines on each tick.
	for range 1000 {
		state := r.definition.States[r.current]
		kind := String(state, "Type")
		jsonata := r.language(state) == JSONata
		if !r.entered {
			r.entered = true
			r.started = now
			r.context["State"] = Object{"Name": r.current, "EnteredTime": now.UTC().Format(time.RFC3339Nano), "RetryCount": float64(r.retryCount)}
			r.event(kind+"StateEntered", Object{"name": r.current, "input": r.input})
			var effective any
			var err error
			if jsonata {
				// A JSONata state sees its whole input as $states.input.
				effective = r.input
				if arguments, ok := state["Arguments"]; ok && kind == "Parallel" {
					effective, err = r.query(r.input).Template(arguments)
				}
			} else {
				effective, err = r.env(r.input).Filter(state, "InputPath")
				if err == nil {
					r.inspect("afterInputPath", effective)
				}
				if parameters, ok := state["Parameters"]; err == nil && ok && kind != "Map" && kind != "Task" {
					effective, err = r.env(effective).Template(parameters)
					if err == nil {
						r.inspect("afterParameters", effective)
					}
				}
			}
			if err != nil {
				r.fail(state, now, runtimeFailure(err))
				return
			}
			r.effective = effective
		}
		result, ready, next, assign := r.evaluate(state, now)
		if !ready {
			return
		}
		if result.Failure != nil {
			if !r.fail(state, now, result.Failure) {
				return
			}
			continue
		}
		raw := result.Value
		r.inspect("result", raw)
		if err := CheckPayload(r.current, raw); err != nil {
			r.fail(state, now, runtimeFailure(err))
			return
		}
		var err error
		if jsonata {
			var updates Object
			raw, updates, err = r.queryOutput(assign, kind, result.Value)
			if err == nil {
				maps.Copy(r.vars, updates)
			}
		} else {
			if selector, ok := state["ResultSelector"]; ok {
				raw, err = r.env(raw).Template(selector)
				if err == nil {
					r.inspect("afterResultSelector", raw)
				}
			}
			if err == nil {
				switch kind {
				case "Task", "Parallel", "Map", "Pass":
					raw, err = Merge(r.input, raw, state)
				}
			}
			if err == nil {
				r.inspect("afterResultPath", raw)
				raw, err = r.env(raw).Filter(state, "OutputPath")
			}
			if err == nil {
				err = r.assign(assign, result.Value)
			}
		}
		if err == nil {
			err = CheckPayload(r.current, raw)
		}
		if err != nil {
			r.fail(state, now, runtimeFailure(err))
			return
		}
		r.event(kind+"StateExited", Object{"name": r.current, "output": raw})
		if r.test != nil {
			r.test.Status = "SUCCEEDED"
			r.test.Next = next
		}
		if next == "" || r.test != nil {
			r.output = raw
			r.done = true
			return
		}
		r.advance(next, raw)
	}
}

func (r *Run) assign(fields Object, input any) error {
	assignments, _ := fields["Assign"].(Object)
	updates := Object{}
	for _, name := range slices.Sorted(maps.Keys(assignments)) {
		value := assignments[name]
		if expression, ok := value.(string); ok && (strings.HasPrefix(expression, "$") || strings.HasPrefix(expression, "States.")) {
			evaluated, err := r.env(input).Eval(expression)
			if err != nil {
				return err
			}
			updates[name] = evaluated
			continue
		}
		resolved, err := r.env(input).Template(value)
		if err != nil {
			return err
		}
		updates[name] = resolved
	}
	maps.Copy(r.vars, updates)
	return nil
}

func (r *Run) evaluate(state Object, now time.Time) (result Result, ready bool, next string, assign Object) {
	ready = true
	next = String(state, "Next")
	assign = state
	result.Value = r.effective
	env := r.env(r.effective)
	var err error
	switch kind := String(state, "Type"); kind {
	case "Pass":
		if value, ok := state["Result"]; ok {
			result.Value = value
		}
	case "Choice":
		next = String(state, "Default")
		for _, choice := range Objects(state["Choices"]) {
			var matched bool
			if matched, err = r.matches(env, state, choice); err != nil || matched {
				next = String(choice, "Next")
				assign = choice
				break
			}
		}
		if next == "" && err == nil {
			result.Failure = &Failure{"States.NoChoiceMatched", "No Choice rule matched the input."}
		}
	case "Wait":
		var due time.Time
		timestamp, absolute := state["Timestamp"]
		if absolute && r.language(state) == JSONata {
			timestamp, err = r.query(r.effective).Template(timestamp)
		}
		if path, ok := state["TimestampPath"].(string); ok {
			timestamp, absolute = env.Lookup(path)
			if !absolute {
				err = fmt.Errorf("TimestampPath %q could not be found", path)
			}
		}
		if absolute && err == nil {
			text, _ := timestamp.(string)
			due, err = time.Parse(time.RFC3339Nano, text)
			due = due.Truncate(time.Second)
		} else if err == nil {
			var delay time.Duration
			delay, err = r.duration(env, state, "Seconds")
			due = r.started.Add(delay)
		}
		if err == nil && now.Before(due) {
			r.wake = due
			ready = false
		}
	case "Fail":
		failure := &Failure{String(state, "Error"), String(state, "Cause")}
		if r.language(state) == JSONata {
			for key, target := range map[string]*string{"Error": &failure.Error, "Cause": &failure.Cause} {
				var value any
				if value, err = r.query(r.effective).Template(state[key]); err != nil {
					break
				}
				text, ok := value.(string)
				if _, present := state[key]; present && !ok {
					err = queryErrorf("%s must produce a string", key)
					break
				}
				*target = text
			}
		}
		for key, target := range map[string]*string{"ErrorPath": &failure.Error, "CausePath": &failure.Cause} {
			if path, ok := state[key].(string); ok {
				var value any
				value, err = env.Eval(path)
				if err != nil {
					break
				}
				text, ok := value.(string)
				if !ok {
					err = fmt.Errorf("%s must produce a string", key)
					break
				}
				*target = text
			}
		}
		result.Failure = failure
	case "Task":
		if r.task == nil {
			var timeout, heartbeat time.Duration
			timeout, err = r.duration(env, state, "TimeoutSeconds")
			if err == nil {
				heartbeat, err = r.duration(env, state, "HeartbeatSeconds")
			}
			if err == nil {
				resource := String(state, "Resource")
				token := ""
				if strings.HasSuffix(resource, ".waitForTaskToken") || strings.Contains(resource, ":activity:") {
					token = r.hooks.UUID()
					r.context["Task"] = Object{"Token": token}
				}
				effective := r.effective
				if arguments, ok := state["Arguments"]; ok && r.language(state) == JSONata {
					q := r.query(r.input)
					q.Context = r.context
					effective, err = q.Template(arguments)
					if err != nil {
						break
					}
					r.inspect("afterArguments", effective)
				} else if parameters, ok := state["Parameters"]; ok {
					effective, err = r.env(effective).Template(parameters)
					if err != nil {
						break
					}
				}
				if r.language(state) != JSONata {
					r.inspect("afterParameters", effective)
				}
				details := taskDetails(resource)
				scheduled := taskEvent(resource, "Scheduled")
				if scheduled == "TaskScheduled" {
					details["parameters"] = effective
				} else {
					details["input"] = effective
				}
				if timeout > 0 {
					details["timeoutInSeconds"] = int64(timeout / time.Second)
				}
				if heartbeat > 0 {
					details["heartbeatInSeconds"] = int64(heartbeat / time.Second)
				}
				r.event(scheduled, details)
				r.task = r.hooks.StartTask(resource, token, effective, timeout, heartbeat, now, r.event)
				if scheduled != "ActivityScheduled" {
					r.event(taskEvent(resource, "Started"), taskDetails(resource))
				}
			}
		}
		if err == nil {
			resource := String(state, "Resource")
			result, ready = r.task.Poll(now)
			if ready {
				details := taskDetails(resource)
				switch {
				case result.Failure == nil:
					details["output"] = result.Value
					r.event(taskEvent(resource, "Succeeded"), details)
				case result.Failure.Error == "States.Timeout" || result.Failure.Error == "States.HeartbeatTimeout":
					details["error"], details["cause"] = result.Failure.Error, result.Failure.Cause
					r.event(taskEvent(resource, "TimedOut"), details)
				default:
					details["error"], details["cause"] = result.Failure.Error, result.Failure.Cause
					r.event(taskEvent(resource, "Failed"), details)
				}
			}
		}
	case "Parallel", "Map":
		if kind == "Map" && isDistributed(state) {
			result, ready, err = r.evaluateDistributed(state, now)
		} else {
			result, ready, err = r.evaluateChildren(state, now)
		}
	}
	if err != nil {
		result.Failure = runtimeFailure(err)
		ready = true
	}
	return
}

func taskEvent(resource, event string) string {
	switch {
	case strings.HasPrefix(resource, "arn:aws:lambda:"):
		return "LambdaFunction" + event
	case strings.Contains(resource, ":activity:"):
		return "Activity" + event
	default:
		return "Task" + event
	}
}

func taskDetails(resource string) Object {
	if strings.HasPrefix(resource, "arn:aws:lambda:") || strings.Contains(resource, ":activity:") {
		return Object{"resource": resource}
	}
	parts := strings.Split(strings.TrimPrefix(resource, "arn:aws:states:::"), ":")
	if len(parts) > 1 {
		service := parts[len(parts)-2]
		if parts[0] == "aws-sdk" {
			service = "aws-sdk:" + service
		}
		return Object{"resourceType": service, "resource": parts[len(parts)-1]}
	}
	return Object{"resource": resource}
}

func (r *Run) evaluateChildren(state Object, now time.Time) (Result, bool, error) {
	kind := String(state, "Type")
	if r.children == nil {
		switch kind {
		case "Parallel":
			for _, branch := range Objects(state["Branches"]) {
				r.childInputs = append(r.childInputs, r.effective)
				r.childDefs = append(r.childDefs, unchecked(branch, r.definition.Language))
			}
		case "Map":
			jsonata := r.language(state) == JSONata
			list, err := r.mapItems(state)
			if err != nil {
				return Result{}, true, err
			}
			proc, _ := Processor(state)
			definition := unchecked(proc, r.definition.Language)
			for index, item := range list {
				context := maps.Clone(r.context)
				context["Map"] = Object{"Item": Object{"Index": float64(index), "Value": item, "Source": "STATE_DATA"}}
				selector, ok := state["ItemSelector"]
				if !ok {
					selector, ok = state["Parameters"]
				}
				if ok {
					var err error
					if jsonata {
						q := r.query(r.input)
						q.Context = context
						item, err = q.Template(selector)
					} else {
						env := r.env(r.effective)
						env.Context = context
						item, err = env.Template(selector)
					}
					if err != nil {
						return Result{}, true, err
					}
				}
				r.childInputs = append(r.childInputs, item)
				r.childDefs = append(r.childDefs, definition)
			}
		}
		r.children = make([]*Run, len(r.childInputs))
		r.childResults = make([]any, len(r.childInputs))
		r.completed = maps.Clone(r.resumed)
		if r.completed == nil {
			r.completed = map[int]any{}
		}
		for index, value := range r.completed {
			if index >= 0 && index < len(r.childResults) {
				r.childResults[index] = value
			}
		}
		r.concurrency = len(r.children)
		details := Object{}
		if kind == "Map" {
			count, _, valid := r.mapLimit(state, "MaxConcurrency", float64(len(r.children)), 40)
			if !valid || count != float64(int(count)) {
				return Result{}, true, fmt.Errorf("MaxConcurrency must be a nonnegative integer")
			}
			r.concurrency = min(r.concurrency, 40)
			if count > 0 {
				r.concurrency = min(r.concurrency, int(count))
			}
			var hasCount, hasPercent, validPercent bool
			r.toleratedCount, hasCount, valid = r.mapLimit(state, "ToleratedFailureCount", float64(len(r.children)), float64(1<<31-1))
			r.toleratedPercent, hasPercent, validPercent = r.mapLimit(state, "ToleratedFailurePercentage", 100, 100)
			if !valid || !validPercent || r.toleratedCount != float64(int(r.toleratedCount)) {
				return Result{}, true, fmt.Errorf("Invalid Map failure threshold")
			}
			r.hasTolerance = hasCount || hasPercent
			details["length"] = len(r.children)
		}
		r.event(kind+"StateStarted", details)
	}
	for {
		for len(r.active) < r.concurrency && r.nextChild < len(r.children) {
			index := r.nextChild
			r.nextChild++
			if _, done := r.completed[index]; done {
				continue
			}
			child := NewRun(r.childDefs[index], r.childInputs[index], r.context, r.hooks)
			child.vars = maps.Clone(r.vars)
			r.children[index] = child
			r.active = append(r.active, index)
			if kind == "Map" {
				r.event("MapIterationStarted", Object{"name": r.current, "index": index})
			}
		}
		pending := r.active[:0]
		completed := false
		for _, index := range r.active {
			child := r.children[index]
			child.Step(now)
			result, done := child.Result()
			if !done {
				pending = append(pending, index)
				continue
			}
			completed = true
			r.childResults[index] = result.Value
			if result.Failure != nil {
				r.failedChildren++
				if kind == "Map" {
					r.event("MapIterationFailed", Object{"name": r.current, "index": index})
					if r.hasTolerance && float64(r.failedChildren) <= r.toleratedCount && 100*float64(r.failedChildren)/float64(len(r.children)) <= r.toleratedPercent {
						r.childResults[index] = Object{"Error": result.Failure.Error, "Cause": result.Failure.Cause}
						continue
					}
					if r.hasTolerance {
						result.Failure = &Failure{"States.ExceedToleratedFailureThreshold", "The Map state exceeded its tolerated failure threshold."}
					}
				}
				r.event(kind+"StateFailed", Object{})
				return result, true, nil
			}
			r.completed[index] = result.Value
			if kind == "Map" {
				r.event("MapIterationSucceeded", Object{"name": r.current, "index": index})
			}
		}
		r.active = pending
		if len(r.active) == 0 && r.nextChild == len(r.children) {
			r.event(kind+"StateSucceeded", Object{})
			return Result{Value: r.childResults}, true, nil
		}
		if !completed {
			return Result{}, false, nil
		}
	}
}

func (r *Run) mapLimit(state Object, field string, fallback, maximum float64) (float64, bool, bool) {
	value, provided := state[field]
	if provided && r.language(state) == JSONata {
		number, err := r.query(r.input).Number(value)
		return number, err == nil, err == nil && number >= 0 && number <= maximum
	}
	if path, ok := state[field+"Path"].(string); ok {
		var found bool
		value, found = r.env(r.effective).Lookup(path)
		if !found {
			return 0, true, false
		}
		provided = true
	}
	if !provided {
		return fallback, false, true
	}
	number, ok := value.(float64)
	return number, true, ok && number >= 0 && number <= maximum
}

func (r *Run) fail(state Object, now time.Time, failure *Failure) bool {
	completed := r.completed
	r.clearWork()
	for i, retrier := range Objects(state["Retry"]) {
		if !MatchError(retrier, failure.Error) {
			continue
		}
		attempts := r.retries[i]
		if r.test != nil {
			attempts = r.retryCount
		}
		if delay, ok := RetryDelay(retrier, attempts, r.hooks.Random); ok {
			if r.test != nil {
				r.test.Status = "RETRIABLE"
				r.test.Details = Object{"retryIndex": i, "retryBackoffIntervalSeconds": delay.Seconds()}
				r.failure, r.done = failure, true
				return false
			}
			if r.retries == nil {
				r.retries = map[int]int{}
			}
			r.retries[i]++
			r.retryCount++
			r.context["State"].(Object)["RetryCount"] = float64(r.retryCount)
			r.wake = now.Add(delay)
			return false
		}
		break
	}
	for i, catcher := range Objects(state["Catch"]) {
		if !MatchError(catcher, failure.Error) {
			continue
		}
		var input any
		var err error
		if r.language(state) == JSONata {
			input, err = r.queryCatch(catcher, failure)
		} else {
			input, err = Catch(catcher, r.input, failure)
			if err == nil {
				err = r.assign(catcher, Object{"Error": failure.Error, "Cause": failure.Cause})
			}
		}
		if err == nil {
			if r.test != nil {
				r.test.Status = "CAUGHT_ERROR"
				r.test.Next = String(catcher, "Next")
				r.test.Details = Object{"catchIndex": i}
				r.failure, r.output, r.done = failure, input, true
				return false
			}
			r.advance(String(catcher, "Next"), input)
			return true
		}
		failure = runtimeFailure(err)
		break
	}
	r.completed = completed
	r.failure = failure
	r.done = true
	return false
}

func (r *Run) clearWork() {
	r.Cancel()
	delete(r.context, "Task")
	r.children = nil
	r.childInputs = nil
	r.childDefs = nil
	r.childResults = nil
	r.completed = nil
	r.resumed = nil
	r.active = nil
	r.nextChild = 0
	r.failedChildren = 0
}

func (r *Run) advance(next string, input any) {
	r.clearWork()
	r.current, r.input, r.entered = next, input, false
	r.wake = time.Time{}
	r.retries = nil
	r.retryCount = 0
}

// FailureFor is the failure an interpreter error becomes.
func FailureFor(err error) *Failure { return runtimeFailure(err) }

func runtimeFailure(err error) *Failure {
	var query *queryError
	if errors.As(err, &query) {
		return &Failure{"States.QueryEvaluationError", err.Error()}
	}
	var limit *limitError
	if errors.As(err, &limit) {
		return &Failure{"States.DataLimitExceeded", err.Error()}
	}
	return &Failure{"States.Runtime", err.Error()}
}
func valueOr(fields Object, key string, fallback any) any {
	if value, ok := fields[key]; ok {
		return value
	}
	return fallback
}
func unchecked(object Object, inherited string) *Definition {
	definition := &Definition{Start: String(object, "StartAt"), States: map[string]Object{}, Timeout: Number(object["TimeoutSeconds"]), Language: inherited}
	if language := String(object, "QueryLanguage"); language != "" {
		definition.Language = language
	}
	for name, state := range object["States"].(Object) {
		definition.States[name], _ = state.(Object)
	}
	return definition
}
