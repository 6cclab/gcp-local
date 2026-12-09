package sfn

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/aws/sfn/asl"
)

type task struct {
	owner      *Service
	caller     protocol.Caller
	token      string
	activity   string
	claimed    bool
	callback   bool
	input      any
	cancel     context.CancelFunc
	timeout    time.Time
	heartbeat  time.Duration
	beatDue    time.Time
	completion chan taskCompletion
	emit       func(string, document)
	queued     time.Time
	result     *asl.Result
}

type taskCompletion struct {
	result asl.Result
	at     time.Time
}

func callerContext(c protocol.Caller) context.Context {
	return protocol.WithCaller(context.Background(), c)
}

func (t *task) Poll(now time.Time) (asl.Result, bool) {
	if t.result != nil {
		return *t.result, true
	}
	select {
	case complete := <-t.completion:
		if !t.expired(complete.at) && (complete.result.Failure != nil || !t.callback) {
			return complete.result, true
		}
	default:
	}
	if !t.timeout.IsZero() && !now.Before(t.timeout) {
		return asl.Result{Failure: &asl.Failure{Error: "States.Timeout", Cause: "The task timed out."}}, true
	}
	if !t.beatDue.IsZero() && !now.Before(t.beatDue) {
		return asl.Result{Failure: &asl.Failure{Error: "States.Timeout", Cause: "The task did not send a heartbeat before its heartbeat deadline."}}, true
	}
	return asl.Result{}, false
}
func (t *task) expired(now time.Time) bool {
	return !t.timeout.IsZero() && !now.Before(t.timeout) || !t.beatDue.IsZero() && !now.Before(t.beatDue)
}

func (t *task) Cancel() {
	t.cancel()
	if t.owner.tokens[t.token] == t {
		delete(t.owner.tokens, t.token)
	}
}

func (s *Service) startTask(d store, role, source, resource, token string, input any, timeout, heartbeat time.Duration, now time.Time, emit func(string, document)) asl.Task {
	ctx, cancel := context.WithCancel(callerContext(d.caller))
	t := &task{owner: s, caller: d.caller, input: input, cancel: cancel, heartbeat: heartbeat, completion: make(chan taskCompletion, 1), queued: now, emit: emit}
	if timeout > 0 {
		t.timeout = now.Add(timeout)
	}
	arn, err := awslocal.ParseARN(resource)
	activity := err == nil && arn.Service == "states" && strings.HasPrefix(arn.Resource, "activity:")
	t.callback = activity || strings.HasSuffix(resource, ".waitForTaskToken")
	if t.callback {
		t.token = token
		s.tokens[t.token] = t
	}
	// Lambda callback tasks start the heartbeat clock after the invocation returns.
	waitForLambda := t.callback && strings.Contains(resource, ":::lambda:invoke")
	if heartbeat > 0 && !activity && !waitForLambda {
		t.beatDue = now.Add(heartbeat)
	}
	if activity {
		if _, err := d.get("activity", resource); err != nil {
			t.result = &asl.Result{Failure: &asl.Failure{Error: "States.TaskFailed", Cause: err.Error()}}
		} else {
			t.activity = resource
		}
		s.notify()
		return t
	}
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		result := s.integrate(ctx, role, source, resource, input, func(details document) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if ctx.Err() == nil {
				t.emit("TaskSubmitted", details)
				s.notify()
			}
		})
		completed := s.now()
		s.mu.Lock()
		if ctx.Err() == nil {
			if waitForLambda && heartbeat > 0 {
				t.beatDue = completed.Add(heartbeat)
			}
			t.completion <- taskCompletion{result, completed}
		}
		s.notify()
		s.mu.Unlock()
	}()
	return t
}

func (s *Service) integrate(ctx context.Context, role, source, resource string, input any, submitted func(document)) asl.Result {
	service, action, pattern := "", "", ""
	directLambda := false
	if arn, err := awslocal.ParseARN(resource); err == nil && arn.Service == "lambda" {
		service, action, directLambda = "lambda", "invoke", true
		input = document{"FunctionName": resource, "Payload": input}
	} else {
		prefix, ok := strings.CutPrefix(resource, "arn:aws:states:::")
		if !ok {
			return failed("States.TaskFailed", fmt.Sprintf("Unsupported task resource %q", resource))
		}
		operation, suffix, _ := strings.Cut(prefix, ".")
		pattern = suffix
		operation, _ = strings.CutPrefix(operation, "aws-sdk:")
		service, action, _ = strings.Cut(operation, ":")
	}
	if pattern != "" && pattern != "sync" && pattern != "sync:2" && pattern != "waitForTaskToken" {
		return failed("States.TaskFailed", fmt.Sprintf("Unsupported task integration pattern %q", pattern))
	}
	table := s.tables[tableName(service)]
	if tableName(service) == "states" && table == nil {
		table = s.table
	}
	if table == nil {
		return failed("States.Permissions", fmt.Sprintf("Service %q is unavailable", service))
	}
	if ctx.Err() != nil {
		return failed("States.TaskFailed", ctx.Err().Error())
	}
	if table.Service == "states" || table.Service == "logs" {
		if parameters, ok := input.(document); ok {
			mapped := document{}
			for key, value := range parameters {
				key = lowerFirst(key)
				if key == "input" && table.Service == "states" && (action == "startExecution" || action == "startSyncExecution") {
					if _, ok := value.(string); !ok {
						value = jsonString(value)
					}
				}
				mapped[key] = value
			}
			input = mapped
		}
	}
	if s.taskAuthorization != nil {
		roleCtx, authorize, err := s.taskAuthorization(ctx, role, source, table.Service)
		if err != nil {
			return failed("States.Permissions", protocol.AsError(err).Message)
		}
		ctx = protocol.WithAuthorizer(roleCtx, authorize)
	}
	raw, err := table.CallJSON(ctx, upperFirst(action), []byte(jsonString(input)))
	if err != nil {
		aws := protocol.AsError(err)
		if aws.Code == "AccessDenied" || aws.Code == "AccessDeniedException" {
			return failed("States.Permissions", aws.Message)
		}
		code := aws.Code
		if aws.Status == 403 {
			return failed("States.Permissions", aws.Message)
		}
		return failed(errorPrefix(service, resource)+"."+code, aws.Message)
	}
	var output any
	if err := json.Unmarshal(raw, &output); err != nil {
		return failed("States.TaskFailed", err.Error())
	}
	object, _ := output.(document)
	if service == "lambda" && action == "invoke" {
		payload := object["Payload"]
		if encoded, ok := payload.(string); ok {
			if raw, err := base64.StdEncoding.DecodeString(encoded); err == nil {
				if err := json.Unmarshal(raw, &payload); err != nil {
					payload = string(raw)
				}
			}
		}
		object["Payload"] = payload
		if functionError := asl.String(object, "FunctionError"); functionError != "" {
			details, _ := payload.(document)
			code := asl.String(details, "errorType")
			if code == "" {
				code = fmt.Sprint(functionError)
			}
			return failed(code, jsonString(payload))
		}
		if directLambda {
			return asl.Result{Value: payload}
		}
		object["SdkHttpMetadata"] = document{"HttpStatusCode": object["StatusCode"], "HttpHeaders": document{}}
		object["SdkResponseMetadata"] = document{"RequestId": protocol.RequestID()}
	}
	if table.Service == "states" && action == "startExecution" && (pattern == "sync" || pattern == "sync:2") {
		arn := asl.String(object, "executionArn")
		submitted(document{"resourceType": "states", "resource": "startExecution." + pattern, "output": document{"ExecutionArn": arn, "StartDate": object["startDate"]}})
		child, failure := s.pollChild(ctx, arn)
		if ctx.Err() != nil {
			detached := context.WithoutCancel(ctx)
			_, _ = table.CallJSON(detached, "StopExecution", []byte(jsonString(document{"executionArn": arn})))
		}
		if failure != nil {
			return asl.Result{Failure: failure}
		}
		for _, key := range []string{"executionArn", "stateMachineArn", "name", "startDate", "stopDate", "status", "input", "output"} {
			if value, ok := child.(document)[key]; ok {
				object[upperFirst(key)] = value
			}
			delete(object, key)
		}
		if pattern == "sync:2" {
			var value any
			_ = json.Unmarshal([]byte(asl.String(object, "Output")), &value)
			object["Output"] = value
		}
	}
	if (table.Service == "states" || table.Service == "logs") && pattern != "sync" && pattern != "sync:2" {
		for key, value := range clone(object) {
			delete(object, key)
			object[upperFirst(key)] = value
		}
	}
	if table.Service == "events" && action == "putEvents" && asl.Number(object["FailedEntryCount"]) > 0 {
		return failed("EventBridge.FailedEntry", jsonString(object))
	}
	return asl.Result{Value: output}
}

func failed(code, cause string) asl.Result {
	return asl.Result{Failure: &asl.Failure{Error: code, Cause: cause}}
}

func upperFirst(value string) string {
	r, size := utf8.DecodeRuneInString(value)
	if size == 0 {
		return value
	}
	return string(unicode.ToUpper(r)) + value[size:]
}
func lowerFirst(value string) string {
	r, size := utf8.DecodeRuneInString(value)
	if size == 0 {
		return value
	}
	return string(unicode.ToLower(r)) + value[size:]
}

func tableName(service string) string {
	switch service {
	case "sfn", "stepfunctions":
		return "states"
	case "eventbridge":
		return "events"
	case "cloudwatchlogs":
		return "logs"
	default:
		return service
	}
}
func errorPrefix(service, resource string) string {
	switch service {
	case "dynamodb":
		if strings.Contains(resource, ":::aws-sdk:") {
			return "DynamoDb"
		}
		return "DynamoDB"
	case "states", "sfn", "stepfunctions":
		if strings.Contains(resource, ":::aws-sdk:") {
			return "Sfn"
		}
		return "StepFunctions"
	case "events", "eventbridge":
		return "EventBridge"
	case "logs", "cloudwatchlogs":
		return "CloudWatchLogs"
	case "secretsmanager":
		return "SecretsManager"
	default:
		return upperFirst(service)
	}
}
