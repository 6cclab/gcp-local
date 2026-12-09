package sfn

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/sfn/asl"
)

type execution struct {
	store          store
	data           document
	machine        document
	history        []document
	run            *asl.Run
	deadline       time.Time
	logging        int
	logTail        chan struct{}
	dirty          bool
	temporary      bool
	inspection     document
	pendingMetrics []string
}

func (s *Service) registerExecutions() {
	s.registerStored("StartExecution", s.startExecution)
	s.registerOperation("StartSyncExecution", s.startSyncExecution)
	s.registerStored("DescribeExecution", s.describeExecution)
	s.registerStored("ListExecutions", s.listExecutions)
	s.registerStored("StopExecution", s.stopExecution)
	s.registerStored("GetExecutionHistory", s.getExecutionHistory)
	s.registerStored("DescribeStateMachineForExecution", s.describeMachineForExecution)
	s.registerStored("RedriveExecution", s.redriveExecution)
	s.registerOperation("TestState", s.testState)
}

func (s *Service) resolveMachine(d store, arn string) (document, string, error) {
	kind := machineKind(arn)
	machine, err := d.get(kind, arn)
	if err != nil {
		return nil, "", err
	}
	if kind != "alias" {
		return machine, "", nil
	}
	alias := arn
	pick := s.random() * 100
	routes := asl.Objects(machine["routingConfiguration"])
	arn = asl.String(routes[len(routes)-1], "stateMachineVersionArn")
	for _, route := range routes {
		pick -= asl.Number(route["weight"])
		if pick < 0 {
			arn = asl.String(route, "stateMachineVersionArn")
			break
		}
	}
	machine, err = d.get("version", arn)
	return machine, alias, err
}

func decodeInput(in document) (string, any, error) {
	raw, provided := in["input"]
	if !provided {
		raw = "{}"
	}
	input, ok := raw.(string)
	var value any
	if !ok || len(input) > 262144 || json.Unmarshal([]byte(input), &value) != nil {
		return "", nil, problem("InvalidExecutionInput", "Invalid State Machine Execution Input: '%v'", raw)
	}
	return input, value, nil
}

func (s *Service) startExecution(d store, in document) (document, error) {
	execution, err := s.start(d, in, false)
	if err != nil {
		return nil, err
	}
	return selectFields(execution.data, "executionArn", "startDate"), nil
}

func (s *Service) start(d store, in document, syncExecution bool) (*execution, error) {
	if s.closed {
		return nil, problem("ServiceUnavailable", "Step Functions is closing.")
	}
	requested := asl.String(in, "stateMachineArn")
	machine, alias, err := s.resolveMachine(d, requested)
	if err != nil {
		return nil, err
	}
	if syncExecution && machine["type"] != "EXPRESS" {
		return nil, problem("StateMachineTypeNotSupported", "StartSyncExecution is only supported for EXPRESS state machines.")
	}
	raw, input, err := decodeInput(in)
	if err != nil {
		return nil, err
	}
	name := asl.String(in, "name")
	if name == "" {
		name = s.uuid()
	}
	if err := checkName(name); err != nil {
		return nil, err
	}
	base := asl.String(machine, "_baseArn")
	if base == "" {
		base = requested
	}
	arn := d.arn("execution:" + asl.String(machine, "name") + ":" + name)
	now := s.now()
	if machine["type"] == "EXPRESS" {
		arn = d.arn("express:" + asl.String(machine, "name") + ":" + name + ":" + s.uuid())
	} else {
		old, err := d.get("execution", arn)
		if err == nil && numberTime(now)-asl.Number(old["startDate"]) < 90*24*3600 {
			if old["status"] == "RUNNING" && old["input"] == raw {
				return &execution{data: old}, nil
			}
			return nil, problem("ExecutionAlreadyExists", "Execution Already Exists: '%s'", arn)
		}
		if err != nil && !missing(err) {
			return nil, err
		}
		if previous := s.active[arn]; previous != nil {
			previous.run.Cancel()
			delete(s.active, arn)
		}
	}
	data := document{"executionArn": arn, "name": name, "stateMachineArn": base, "status": "RUNNING", "startDate": numberTime(now), "input": raw, "inputDetails": document{"included": true}}
	updateFields(data, machine, "stateMachineVersionArn")
	updateFields(data, in, "traceHeader")
	if alias != "" {
		data["stateMachineAliasArn"] = alias
	}
	execution := &execution{store: d, data: data, machine: machine, history: []document{}, dirty: true}
	if err := s.initRun(execution, input, now); err != nil {
		return nil, err
	}
	execution.pendingMetrics = append(execution.pendingMetrics, "ExecutionsStarted")
	execution.event(now, "ExecutionStarted", document{"input": input, "roleArn": machine["roleArn"], "stateMachineVersionArn": data["stateMachineVersionArn"], "stateMachineAliasArn": data["stateMachineAliasArn"]})
	if err := s.save(execution); err != nil {
		return nil, err
	}
	s.active[arn] = execution
	s.advance(execution, now)
	if err := s.save(execution); err != nil {
		return nil, err
	}
	s.notify()
	return execution, nil
}

func (s *Service) initRun(e *execution, input any, now time.Time) error {
	definition, err := parseDefinition(asl.String(e.machine, "definition"))
	if err != nil {
		return err
	}
	timeout := time.Duration(definition.Timeout) * time.Second
	if e.machine["type"] == "EXPRESS" && (timeout == 0 || timeout > 5*time.Minute) {
		timeout = 5 * time.Minute
	}
	if timeout > 0 {
		e.deadline = now.Add(timeout)
	}
	context := document{
		"Execution":    document{"Id": e.data["executionArn"], "Input": input, "Name": e.data["name"], "RoleArn": e.machine["roleArn"], "StartTime": time.UnixMilli(int64(asl.Number(e.data["startDate"]) * 1000)).UTC().Format(time.RFC3339Nano)},
		"StateMachine": document{"Id": e.data["stateMachineArn"], "Name": e.machine["name"]},
	}
	if e.data["redriveCount"] != nil {
		context["Execution"].(document)["RedriveCount"] = e.data["redriveCount"]
		context["Execution"].(document)["RedriveTime"] = now.UTC().Format(time.RFC3339Nano)
	}
	e.run = asl.NewRun(definition, input, context, s.hooks(e))
	return nil
}

func (s *Service) hooks(e *execution) *asl.Hooks {
	return &asl.Hooks{
		StartTask: func(resource, token string, input any, timeout, heartbeat time.Duration, now time.Time, emit func(string, document)) asl.Task {
			return s.startTask(e.store, asl.String(e.machine, "roleArn"), asl.String(e.data, "stateMachineArn"), resource, token, input, timeout, heartbeat, now, emit)
		},
		Event: func(kind string, details document) int { return e.event(s.now(), kind, details) },
		Inspect: func(field string, value any) {
			if e.inspection != nil {
				e.inspection[field] = jsonString(value)
			}
		},
		StartMapRun: func(spec asl.MapRunSpec, now time.Time, emit func(string, document)) asl.Task {
			return s.startMapRun(e, spec, now, emit)
		},
		Random: s.random, UUID: s.uuid,
	}
}

func (s *Service) Tick(_ context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	now := s.now()
	for _, execution := range s.active {
		s.advance(execution, now)
		if err := s.save(execution); err != nil {
			continue
		}
	}
	// Tick also wakes activity polls whose deadline has passed.
	s.notify()
}

func (s *Service) advance(e *execution, now time.Time) {
	if e.data["status"] != "RUNNING" {
		return
	}
	if !e.deadline.IsZero() && !now.Before(e.deadline) {
		s.finish(e, now, "TIMED_OUT", "ExecutionTimedOut", &asl.Failure{Error: "States.Timeout", Cause: "Execution timed out."}, nil)
		return
	}
	e.run.Step(now)
	result, done := e.run.Result()
	if !done {
		return
	}
	if result.Failure != nil {
		s.finish(e, now, "FAILED", "ExecutionFailed", result.Failure, nil)
		return
	}
	s.finish(e, now, "SUCCEEDED", "ExecutionSucceeded", nil, result.Value)
}

func (s *Service) finish(e *execution, now time.Time, status, kind string, failure *asl.Failure, output any) {
	e.run.Cancel()
	e.data["status"] = status
	e.data["stopDate"] = numberTime(now)
	details := document{}
	if failure != nil {
		for key, value := range map[string]string{"error": failure.Error, "cause": failure.Cause} {
			if value != "" {
				details[key] = value
				e.data[key] = value
			}
		}
	} else {
		details["output"] = output
		e.data["output"] = jsonString(output)
		e.data["outputDetails"] = document{"included": true}
	}
	e.event(now, kind, details)
	name := map[string]string{"SUCCEEDED": "ExecutionsSucceeded", "FAILED": "ExecutionsFailed", "TIMED_OUT": "ExecutionsTimedOut", "ABORTED": "ExecutionsAborted"}[status]
	if name != "" && !e.temporary {
		e.pendingMetrics = append(e.pendingMetrics, name)
	}
}

func (e *execution) event(now time.Time, kind string, details document) int {
	id := len(e.history) + 1
	event := document{"id": id, "previousEventId": id - 1, "type": kind, "timestamp": numberTime(now)}
	key := strings.ToLower(kind[:1]) + kind[1:] + "EventDetails"
	switch {
	case strings.HasSuffix(kind, "StateEntered"):
		key = "stateEnteredEventDetails"
	case strings.HasSuffix(kind, "StateExited"):
		key = "stateExitedEventDetails"
	}
	switch kind {
	case "ParallelStateStarted", "ParallelStateSucceeded", "ParallelStateFailed", "MapStateSucceeded", "MapStateFailed":
	default:
		for _, field := range []string{"input", "output", "parameters"} {
			if value, exists := details[field]; exists {
				details[field] = jsonString(value)
				if field != "parameters" {
					details[field+"Details"] = document{"truncated": false}
				}
			}
		}
		for field, value := range details {
			if value == nil {
				delete(details, field)
			}
		}
		if len(details) > 0 {
			event[key] = details
		}
	}
	e.history = append(e.history, event)
	e.dirty = true
	return id
}

func (s *Service) save(e *execution) error {
	if e.temporary {
		if e.data["status"] != "RUNNING" {
			delete(s.active, asl.String(e.data, "executionArn"))
		}
		return nil
	}
	if e.dirty {
		data := clone(e.data)
		data["_machine"] = e.machine
		data["_history"] = e.history
		data["_checkpoint"] = e.run.Checkpoint()
		if err := e.store.put("execution", asl.String(data, "executionArn"), data); err != nil {
			return err
		}
		e.dirty = false
	}
	s.executionMetrics(e)
	s.flushLogs(e)
	if e.data["status"] != "RUNNING" {
		delete(s.active, asl.String(e.data, "executionArn"))
	}
	return nil
}

func (s *Service) startSyncExecution(ctx context.Context, in document) (document, error) {
	s.mu.Lock()
	d, err := s.store(ctx)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	e, err := s.start(d, in, true)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	return s.await(ctx, e, func() document {
		result := selectFields(e.data, "executionArn", "stateMachineArn", "name", "status", "startDate", "stopDate", "input", "inputDetails", "output", "outputDetails", "error", "cause", "traceHeader")
		result["billingDetails"] = document{"billedDurationInMilliseconds": max(1, int((asl.Number(e.data["stopDate"])-asl.Number(e.data["startDate"]))*1000)), "billedMemoryUsedInMB": 64}
		return result
	})
}

// await is entered with the service mutex held and releases it before returning.
func (s *Service) await(ctx context.Context, e *execution, output func() document) (document, error) {
	defer s.mu.Unlock()
	for e.data["status"] == "RUNNING" && !s.closed {
		wake := s.wake
		s.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			s.mu.Lock()
			return nil, ctx.Err()
		}
		s.mu.Lock()
	}
	if s.closed {
		return nil, problem("ServiceUnavailable", "Step Functions is closing.")
	}
	return output(), nil
}

func (s *Service) describeExecution(d store, in document) (document, error) {
	e, err := d.get("execution", asl.String(in, "executionArn"))
	if err != nil {
		return nil, err
	}
	machine, _ := e["_machine"].(document)
	if machine["type"] == "EXPRESS" {
		return nil, problem("ExecutionDoesNotExist", "Execution Does Not Exist: '%s'", e["executionArn"])
	}
	delete(e, "_machine")
	delete(e, "_history")
	delete(e, "_checkpoint")
	status := e["status"]
	switch {
	case status == "RUNNING":
		e["redriveStatus"] = "NOT_REDRIVABLE"
		e["redriveStatusReason"] = "Execution is RUNNING"
	case status == "SUCCEEDED":
		e["redriveStatus"] = "NOT_REDRIVABLE"
		e["redriveStatusReason"] = "Execution is SUCCEEDED"
	default:
		e["redriveStatus"] = "REDRIVABLE"
	}
	return e, nil
}

func (s *Service) listExecutions(d store, in document) (document, error) {
	arn := asl.String(in, "stateMachineArn")
	mapRun := asl.String(in, "mapRunArn")
	if arn != "" {
		machine, _, err := s.resolveMachine(d, arn)
		if err != nil {
			return nil, err
		}
		if machine["type"] == "EXPRESS" {
			return nil, problem("StateMachineTypeNotSupported", "ListExecutions is not supported for EXPRESS state machines.")
		}
	}
	rows, err := d.list("execution")
	if err != nil {
		return nil, err
	}
	rows = slices.DeleteFunc(rows, func(row document) bool {
		machine, _ := row["_machine"].(document)
		status := asl.String(in, "statusFilter")
		return machine["type"] == "EXPRESS" || (mapRun != "" && row["mapRunArn"] != mapRun) || (arn != "" && row["stateMachineArn"] != arn && row["stateMachineVersionArn"] != arn && row["stateMachineAliasArn"] != arn) || (status != "" && row["status"] != status)
	})
	slices.Reverse(rows)
	slices.SortStableFunc(rows, func(a, b document) int {
		if a["startDate"] == b["startDate"] {
			return 0
		}
		if asl.Number(a["startDate"]) > asl.Number(b["startDate"]) {
			return -1
		}
		return 1
	})
	for i, row := range rows {
		rows[i] = selectFields(row, "name", "executionArn", "stateMachineArn", "stateMachineVersionArn", "stateMachineAliasArn", "status", "startDate", "stopDate", "redriveCount", "redriveDate", "mapRunArn", "itemCount")
	}
	return page(in, "executions", rows)
}

func (s *Service) stopExecution(d store, in document) (document, error) {
	arn := asl.String(in, "executionArn")
	if active := s.active[arn]; active != nil && active.store.caller.Account == d.caller.Account && active.store.caller.Region == d.caller.Region {
		s.finish(active, s.now(), "ABORTED", "ExecutionAborted", &asl.Failure{Error: asl.String(in, "error"), Cause: asl.String(in, "cause")}, nil)
		if err := s.save(active); err != nil {
			return nil, err
		}
		s.notify()
		return selectFields(active.data, "stopDate"), nil
	}
	e, err := d.get("execution", arn)
	if err != nil {
		return nil, err
	}
	return selectFields(e, "stopDate"), nil
}
func (s *Service) getExecutionHistory(d store, in document) (document, error) {
	e, err := d.get("execution", asl.String(in, "executionArn"))
	if err != nil {
		return nil, err
	}
	machine, _ := e["_machine"].(document)
	if machine["type"] == "EXPRESS" {
		return nil, problem("InvalidArn", "GetExecutionHistory is not supported for EXPRESS state machines.")
	}
	events := asl.Objects(e["_history"])
	if in["reverseOrder"] == true {
		slices.Reverse(events)
	}
	if in["includeExecutionData"] == false {
		for _, event := range events {
			stripPayload(event)
		}
	}
	return page(in, "events", events)
}
func stripPayload(event document) {
	for _, value := range event {
		if details, ok := value.(document); ok {
			for _, key := range []string{"input", "output", "parameters", "inputDetails", "outputDetails"} {
				delete(details, key)
			}
		}
	}
}
func (s *Service) describeMachineForExecution(d store, in document) (document, error) {
	e, err := d.get("execution", asl.String(in, "executionArn"))
	if err != nil {
		return nil, err
	}
	machine, _ := e["_machine"].(document)
	out := selectFields(machine, "definition", "roleArn", "loggingConfiguration", "tracingConfiguration", "encryptionConfiguration", "revisionId", "stateMachineArn")
	out["updateDate"] = e["startDate"]
	return out, nil
}

func (s *Service) redriveExecution(d store, in document) (document, error) {
	arn := asl.String(in, "executionArn")
	e, err := d.get("execution", arn)
	if err != nil {
		return nil, err
	}
	machine, _ := e["_machine"].(document)
	status := e["status"]
	now := s.now()
	if machine["type"] == "EXPRESS" || status == "SUCCEEDED" || status == "RUNNING" || numberTime(now)-asl.Number(e["stopDate"]) > 14*24*3600 {
		return nil, problem("ExecutionNotRedrivable", "The execution is not redrivable.")
	}
	execution, err := s.revive(d, e, now)
	if err != nil {
		return nil, err
	}
	if err := s.save(execution); err != nil {
		return nil, err
	}
	s.notify()
	return document{"redriveDate": e["redriveDate"]}, nil
}

// revive restarts a stopped Standard execution from its checkpoint: the state
// that failed runs again, and the ones before it are not repeated. The
// execution keeps its ARN and counts the redrive.
func (s *Service) revive(d store, e document, now time.Time) (*execution, error) {
	machine, _ := e["_machine"].(document)
	_, input, err := decodeInput(e)
	if err != nil {
		return nil, err
	}
	history := asl.Objects(e["_history"])
	execution := &execution{store: d, data: e, machine: machine, history: history, logging: len(history), dirty: true}
	delete(e, "_history")
	delete(e, "_machine")
	var checkpoint asl.Checkpoint
	_ = json.Unmarshal([]byte(jsonString(e["_checkpoint"])), &checkpoint)
	delete(e, "_checkpoint")
	e["redriveCount"] = asl.Number(e["redriveCount"]) + 1
	e["redriveDate"] = numberTime(now)
	e["status"] = "RUNNING"
	for _, key := range []string{"stopDate", "error", "cause"} {
		delete(e, key)
	}
	if err := s.initRun(execution, input, now); err != nil {
		return nil, err
	}
	execution.run.Restore(checkpoint)
	execution.event(now, "ExecutionRedriven", document{"redriveCount": e["redriveCount"]})
	s.active[asl.String(e, "executionArn")] = execution
	s.advance(execution, now)
	return execution, nil
}

func (s *Service) testState(ctx context.Context, in document) (document, error) {
	raw := asl.String(in, "definition")
	var object document
	if json.Unmarshal([]byte(raw), &object) != nil || object == nil {
		return nil, problem("InvalidDefinition", "Invalid state definition.")
	}
	if in["mock"] != nil {
		return nil, problem("ValidationException", "TestState mocks are not supported.")
	}
	name := asl.String(in, "stateName")
	if name == "" {
		name = "Test"
		// TestState accepts a single state with transitions to states outside the test.
		states := document{name: object}
		addTarget := func(target string) {
			if target != "" && target != name {
				states[target] = document{"Type": "Succeed"}
			}
		}
		addTarget(asl.String(object, "Next"))
		addTarget(asl.String(object, "Default"))
		for _, field := range []string{"Choices", "Catch"} {
			for _, rule := range asl.Objects(object[field]) {
				addTarget(asl.String(rule, "Next"))
			}
		}
		if object["Next"] == nil {
			switch asl.String(object, "Type") {
			case "Task", "Pass", "Wait", "Map", "Parallel":
				object["End"] = true
			}
		}
		raw = jsonString(document{"StartAt": name, "States": states})
	}
	definition, err := parseDefinition(raw)
	if err != nil {
		return nil, err
	}
	state, ok := definition.States[name]
	if !ok {
		return nil, problem("InvalidDefinition", "State '%s' does not exist in the definition.", name)
	}
	resource := asl.String(state, "Resource")
	if state["Type"] == "Map" || state["Type"] == "Parallel" || strings.Contains(resource, ":activity:") ||
		strings.HasSuffix(resource, ".waitForTaskToken") || strings.HasSuffix(resource, ".sync") || strings.HasSuffix(resource, ".sync:2") {
		return nil, problem("ValidationException", "This state requires a mock for TestState.")
	}
	inputRaw, input, err := decodeInput(in)
	if err != nil {
		return nil, err
	}
	variables := document{}
	if raw := asl.String(in, "variables"); raw != "" {
		if json.Unmarshal([]byte(raw), &variables) != nil || variables == nil {
			return nil, problem("ValidationException", "variables must be a JSON object.")
		}
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, problem("ServiceUnavailable", "Step Functions is closing.")
	}
	d, err := s.store(ctx)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	arn := "test:" + s.uuid()
	now := s.now()
	machine := document{"type": "EXPRESS", "definition": raw, "roleArn": in["roleArn"]}
	e := &execution{store: d, machine: machine, temporary: true, data: document{"executionArn": arn, "status": "RUNNING", "startDate": numberTime(now)}}
	if in["inspectionLevel"] == "DEBUG" || in["inspectionLevel"] == "TRACE" {
		e.inspection = document{"input": inputRaw, "variables": jsonString(variables)}
	}
	if err := s.initRun(e, input, now); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	config, _ := in["stateConfiguration"].(document)
	result := e.run.TestState(name, variables, int(asl.Number(config["retrierRetryCount"])))
	s.active[arn] = e
	s.advance(e, now)
	out, err := s.await(ctx, e, func() document {
		out := selectFields(e.data, "status", "output", "error", "cause")
		if status := result.Status; status != "" {
			out["status"] = status
		}
		if out["status"] == "TIMED_OUT" {
			out["status"] = "FAILED"
		}
		if next := result.Next; next != "" {
			out["nextState"] = next
		}
		if result.Status == "CAUGHT_ERROR" {
			value, _ := e.run.Result()
			out["output"] = jsonString(value.Value)
		}
		if e.inspection != nil {
			if result.Details != nil {
				e.inspection["errorDetails"] = result.Details
			}
			out["inspectionData"] = e.inspection
		}
		return out
	})
	s.mu.Lock()
	delete(s.active, arn)
	e.run.Cancel()
	s.mu.Unlock()
	return out, err
}

func (s *Service) flushLogs(e *execution) {
	config, _ := e.machine["loggingConfiguration"].(document)
	level := asl.String(config, "level")
	if level == "" || level == "OFF" || s.tables["logs"] == nil {
		return
	}
	if e.logging == len(e.history) {
		return
	}
	destinations := asl.Objects(config["destinations"])
	if len(destinations) == 0 {
		return
	}
	group, _ := destinations[0]["cloudWatchLogsLogGroup"].(document)
	_, name, ok := strings.Cut(asl.String(group, "logGroupArn"), ":log-group:")
	if !ok {
		return
	}
	name = strings.TrimSuffix(name, ":*")
	stream := "states/" + strings.ReplaceAll(asl.String(e.data, "executionArn"), ":", "_")
	events := []document{}
	for _, event := range e.history[e.logging:] {
		kind := asl.String(event, "type")
		fatal := kind == "ExecutionFailed" || kind == "ExecutionTimedOut" || kind == "ExecutionAborted"
		failure := fatal || strings.HasSuffix(kind, "Failed") || strings.HasSuffix(kind, "TimedOut") || strings.HasSuffix(kind, "Aborted")
		if level == "FATAL" && !fatal || level == "ERROR" && !failure {
			continue
		}
		payload := clone(event)
		if config["includeExecutionData"] != true {
			for key, details := range payload {
				if object, ok := details.(document); ok {
					payload[key] = clone(object)
				}
			}
			stripPayload(payload)
		}
		payload["execution_arn"] = e.data["executionArn"]
		events = append(events, document{"timestamp": int64(asl.Number(event["timestamp"]) * 1000), "message": jsonString(payload)})
	}
	e.logging = len(e.history)
	if len(events) == 0 {
		return
	}
	previous := e.logTail
	done := make(chan struct{})
	e.logTail = done
	caller := e.store.caller
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		defer close(done)
		if previous != nil {
			<-previous
		}
		ctx := callerContext(caller)
		table := s.tables["logs"]
		_, _ = table.CallJSON(ctx, "CreateLogStream", []byte(jsonString(document{"logGroupName": name, "logStreamName": stream})))
		_, _ = table.CallJSON(ctx, "PutLogEvents", []byte(jsonString(document{"logGroupName": name, "logStreamName": stream, "logEvents": events})))
	}()
}

func (s *Service) pollChild(ctx context.Context, arn string) (any, *asl.Failure) {
	for {
		s.mu.Lock()
		wake := s.wake
		d, err := s.store(ctx)
		var data document
		if err == nil {
			data, err = d.get("execution", arn)
		}
		s.mu.Unlock()
		if err != nil {
			return nil, &asl.Failure{Error: "StepFunctions.ExecutionDoesNotExist", Cause: err.Error()}
		}
		switch data["status"] {
		case "RUNNING":
			select {
			case <-ctx.Done():
				return nil, &asl.Failure{Error: "States.TaskFailed", Cause: ctx.Err().Error()}
			case <-wake:
			}
		case "SUCCEEDED":
			return data, nil
		default:
			return nil, &asl.Failure{Error: "States.TaskFailed", Cause: fmt.Sprintf("Child execution %s ended with status %s", arn, data["status"])}
		}
	}
}
