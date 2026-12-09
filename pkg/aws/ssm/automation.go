package ssm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/google/uuid"
	"github.com/ohler55/ojg/jp"
	"sigs.k8s.io/yaml"
)

const automations = "automation"

type automationRecord struct {
	AutomationExecution
	Caller          protocol.Caller
	ClientToken     string
	Role            string
	Steps           []documentStep
	DocumentOutputs []string
	Index           int
	Wake            time.Time
	Deadline        time.Time
	CommandID       string
	Approvers       []string
}

type automationJob struct {
	record automationRecord
	cancel context.CancelFunc
}

type automationCaller func(ctx context.Context, role, source, service, action string, inputs map[string]any) ([]byte, error)

func (s *Service) SetAutomationCaller(call automationCaller, authorizeRole func(context.Context, string) error) {
	s.automationCall = call
	s.authorizeServiceRole = authorizeRole
}

func (s *Service) registerAutomation() {
	registerSSM(s, "StartAutomationExecution", serial(s, s.startAutomation))
	registerSSM(s, "GetAutomationExecution", s.getAutomation)
	registerSSM(s, "DescribeAutomationExecutions", s.describeAutomations)
	registerSSM(s, "DescribeAutomationStepExecutions", s.describeAutomationSteps)
	registerSSM(s, "SendAutomationSignal", serial(s, s.signalAutomation))
	registerSSM(s, "StopAutomationExecution", serial(s, s.stopAutomation))
}

func (s *Service) startAutomation(ctx context.Context, in *StartAutomationExecutionInput) (*StartAutomationExecutionOutput, error) {
	if s.closed {
		return nil, errors.New("SSM is closed")
	}
	if in.ClientToken != "" {
		existing, err := listResources[automationRecord](s, ctx, automations)
		if err != nil {
			return nil, err
		}
		for _, r := range existing {
			if r.ClientToken == in.ClientToken {
				if r.DocumentName != in.DocumentName || !reflect.DeepEqual(r.Parameters, in.Parameters) {
					return nil, ssmerr("IdempotentParameterMismatch", "The client token has already been used with different parameters.")
				}
				return &StartAutomationExecutionOutput{AutomationExecutionId: r.AutomationExecutionId}, nil
			}
		}
	}
	d, err := s.document(ctx, in.DocumentName, in.DocumentVersion, "")
	if err != nil {
		return nil, err
	}
	var body documentBody
	if err := yaml.Unmarshal([]byte(d.Content), &body); err != nil {
		return nil, err
	}
	if d.DocumentType != "Automation" || body.SchemaVersion != "0.3" || len(body.MainSteps) == 0 {
		return nil, ssmerr("InvalidAutomationExecutionParametersException", "Specify an Automation document with schema version 0.3 and at least one step.")
	}
	if in.Mode != "" && in.Mode != "Auto" {
		return nil, ssmerr("InvalidAutomationExecutionParametersException", "Only Auto mode is available in aws-local.")
	}
	names := map[string]bool{}
	for _, step := range body.MainSteps {
		if step.Name == "" || names[step.Name] {
			return nil, ssmerr("InvalidDocumentContent", "Automation step names must be unique and nonempty.")
		}
		names[step.Name] = true
	}
	c := protocol.CallerFrom(ctx)
	id := uuid.NewString()
	params := documentParams(body, in.Parameters)
	params["automation:EXECUTION_ID"] = []string{id}
	params["global:ACCOUNT_ID"] = []string{c.Account}
	params["global:REGION"] = []string{c.Region}
	role := replaceParams(body.AssumeRole, params)
	if role != "" && s.authorizeServiceRole != nil {
		if err := s.authorizeServiceRole(ctx, role); err != nil {
			return nil, err
		}
	}
	job := &automationJob{record: automationRecord{Caller: c, ClientToken: in.ClientToken, Role: role, Steps: body.MainSteps,
		DocumentOutputs: body.Outputs, AutomationExecution: AutomationExecution{AutomationExecutionId: id, DocumentName: d.Name, DocumentVersion: d.DocumentVersion,
			ExecutionStartTime: stamp(s.now()), AutomationExecutionStatus: "InProgress", Parameters: maps.Clone(in.Parameters), Variables: params,
			Mode: "Auto", ExecutedBy: c.Arn, TargetParameterName: in.TargetParameterName, Targets: in.Targets, TargetMaps: in.TargetMaps,
			TargetLocations: in.TargetLocations, MaxConcurrency: in.MaxConcurrency, MaxErrors: in.MaxErrors,
			AlarmConfiguration: in.AlarmConfiguration, TargetLocationsURL: in.TargetLocationsURL}}}
	if err := s.save(ctx, automations, id, job.record); err != nil {
		return nil, err
	}
	s.automation[id] = job
	s.advanceAutomation(job)
	return &StartAutomationExecutionOutput{AutomationExecutionId: id}, nil
}

func (r *automationRecord) ctx() context.Context {
	return protocol.WithCaller(context.Background(), r.Caller)
}

func (r *automationRecord) step() *StepExecution { return &r.StepExecutions[len(r.StepExecutions)-1] }

func terminalAutomation(status string) bool {
	switch status {
	case "Pending", "InProgress", "Waiting":
		return false
	}
	return true
}

func (s *Service) storeAutomation(job *automationJob) {
	r := &job.record
	if err := s.save(r.ctx(), automations, r.AutomationExecutionId, *r); err != nil {
		log.Printf("SSM save automation %s: %v", r.AutomationExecutionId, err)
	}
	if terminalAutomation(r.AutomationExecutionStatus) {
		delete(s.automation, r.AutomationExecutionId)
	}
}

func (s *Service) advanceAutomation(job *automationJob) {
	r := &job.record
	for !terminalAutomation(r.AutomationExecutionStatus) {
		now := s.now()
		if r.Index < 0 || r.Index >= len(r.Steps) {
			r.AutomationExecutionStatus = "Success"
			r.ExecutionEndTime = stamp(now)
			r.Outputs = map[string][]string{}
			for _, key := range r.DocumentOutputs {
				if values, ok := r.Variables[key]; ok {
					r.Outputs[key] = values
				}
			}
			break
		}
		spec := r.Steps[r.Index]
		if !r.Deadline.IsZero() {
			switch {
			case !r.Wake.IsZero() && !r.Wake.After(r.Deadline) && !now.Before(r.Wake):
				s.endAutomationStep(r, "Success", "", nil, nil, nil)
			case !now.Before(r.Deadline):
				if job.cancel != nil {
					job.cancel()
					job.cancel = nil
				}
				if r.CommandID != "" {
					_, _ = s.cancelCommand(r.ctx(), &CancelCommandInput{CommandId: r.CommandID})
				}
				s.endAutomationStep(r, "TimedOut", "", errors.New("Automation step timed out"), nil, nil)
			case r.CommandID != "":
				cmd, err := s.command(r.ctx(), r.CommandID)
				if err != nil {
					s.endAutomationStep(r, "Failed", "", err, nil, nil)
					continue
				}
				if !terminalCommand(cmd.Status) {
					s.storeAutomation(job)
					return
				}
				result := map[string]any{"CommandId": cmd.CommandId, "Status": cmd.Status}
				if len(cmd.Invocations) == 1 && len(cmd.Invocations[0].Plugins) > 0 {
					result["Output"] = cmd.Invocations[0].Plugins[0].StandardOutputContent
				}
				if cmd.Status != "Success" {
					err = fmt.Errorf("Run Command finished with status %s", cmd.Status)
				}
				s.endAutomationStep(r, statusForError(err), "", err, result, nil)
			default:
				s.storeAutomation(job)
				return
			}
			continue
		}
		if len(r.StepExecutions) >= 1000 {
			r.AutomationExecutionStatus, r.ExecutionEndTime, r.FailureMessage = "Failed", stamp(now), "Automation reached the local step execution limit."
			break
		}
		timeout := spec.TimeoutSeconds
		if timeout <= 0 {
			timeout = 3600
			if spec.Action == "aws:sleep" || spec.Action == "aws:approve" {
				timeout = 7 * 24 * 3600
			}
		}
		r.Deadline = now.Add(time.Duration(timeout) * time.Second)
		r.CurrentStepName, r.CurrentAction = spec.Name, spec.Action
		inputs := resolveInputs(spec.Inputs, r.Variables)
		history := StepExecution{StepExecutionId: uuid.NewString(), StepName: spec.Name, Action: spec.Action, StepStatus: "InProgress",
			ExecutionStartTime: stamp(now), TimeoutSeconds: int64(timeout), OnFailure: spec.OnFailure, NextStep: spec.NextStep, IsEnd: pointer(spec.IsEnd), Inputs: map[string]string{}}
		for key, value := range inputs {
			if literal, ok := value.(string); ok {
				history.Inputs[key] = literal
			} else {
				history.Inputs[key] = string(marshalPayload(value))
			}
		}
		r.StepExecutions = append(r.StepExecutions, history)
		switch spec.Action {
		case "aws:sleep":
			duration, err := automationDuration(inputString(inputs, "Duration"))
			if err == nil && duration == 0 {
				r.Wake, err = time.Parse(time.RFC3339, inputString(inputs, "Timestamp"))
			} else if err == nil {
				r.Wake = now.Add(duration)
			}
			if err != nil {
				s.endAutomationStep(r, "Failed", "", err, nil, nil)
			}
		case "aws:branch":
			next, err := chooseBranch(inputs)
			s.endAutomationStep(r, statusForError(err), next, err, nil, nil)
		case "aws:approve":
			r.AutomationExecutionStatus, r.step().StepStatus = "Waiting", "Waiting"
			if topic := inputString(inputs, "NotificationArn"); topic != "" && s.targets != nil {
				source := awslocal.MakeARN("ssm", r.Caller.Region, r.Caller.Account, "automation-execution/"+r.AutomationExecutionId)
				body := marshalPayload(map[string]any{"AutomationExecutionId": r.AutomationExecutionId, "Message": inputString(inputs, "Message")})
				if err := s.targets.Send(r.ctx(), topic, awslocal.Message{Body: body, Source: source, SourceAccount: r.Caller.Account, RoleARN: r.Role, Action: "sns:Publish"}); err != nil {
					s.endAutomationStep(r, "Failed", "", err, nil, nil)
				}
			}
		case "aws:executeScript":
			s.endAutomationStep(r, "Failed", "", errors.New("aws:executeScript execution is unavailable in aws-local"), nil, nil)
		case "aws:runCommand", "aws:executeAwsApi":
			s.dispatchAutomationStep(job, spec, inputs)
			s.storeAutomation(job)
			return
		default:
			s.endAutomationStep(r, "Failed", "", fmt.Errorf("Automation action %s is unavailable in aws-local", spec.Action), nil, nil)
		}
	}
	s.storeAutomation(job)
}

func (s *Service) dispatchAutomationStep(job *automationJob, spec documentStep, inputs map[string]any) {
	r := &job.record
	ctx, cancel := context.WithCancel(r.ctx())
	job.cancel = cancel
	role, id, stepID := r.Role, r.AutomationExecutionId, r.step().StepExecutionId
	source := awslocal.MakeARN("ssm", r.Caller.Region, r.Caller.Account, "automation-execution/"+id)
	service, action := inputString(inputs, "Service"), inputString(inputs, "Api")
	if spec.Action == "aws:runCommand" {
		service, action = "ssm", "SendCommand"
		if ids, ok := inputs["InstanceIds"]; ok {
			inputs["InstanceIds"] = stringList(ids)
		}
		if params, ok := inputs["Parameters"].(map[string]any); ok {
			for name, value := range params {
				params[name] = stringList(value)
			}
		}
	} else {
		delete(inputs, "Service")
		delete(inputs, "Api")
	}
	s.work.Add(1)
	go func() {
		defer s.work.Done()
		defer cancel()
		var data []byte
		var err error
		if s.automationCall != nil {
			data, err = s.automationCall(ctx, role, source, service, action, inputs)
		} else if service == "ssm" && role == "" {
			data, err = callJSON(ctx, s.table, action, inputs)
		} else {
			err = fmt.Errorf("Automation cannot call %s:%s", service, action)
		}
		var result map[string]any
		if err == nil {
			err = json.Unmarshal(data, &result)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed || s.automation[id] != job || r.step().StepExecutionId != stepID || r.Deadline.IsZero() {
			return
		}
		job.cancel = nil
		if spec.Action == "aws:runCommand" && err == nil {
			command, _ := result["Command"].(map[string]any)
			r.CommandID = inputString(command, "CommandId")
			if r.CommandID == "" {
				err = errors.New("SendCommand returned no command ID")
			}
		}
		if r.CommandID == "" {
			s.endAutomationStep(r, statusForError(err), "", err, result, data)
		}
		s.advanceAutomation(job)
	}()
}

func statusForError(err error) string {
	if err != nil {
		return "Failed"
	}
	return "Success"
}

func (s *Service) endAutomationStep(r *automationRecord, status, next string, err error, result map[string]any, raw []byte) {
	spec, step := r.Steps[r.Index], r.step()
	step.StepStatus, step.ExecutionEndTime, step.Response = status, stamp(s.now()), string(raw)
	r.Deadline, r.Wake, r.CommandID, r.Approvers = time.Time{}, time.Time{}, "", nil
	if result != nil {
		step.Outputs = map[string][]string{}
		if spec.Action == "aws:runCommand" {
			for _, key := range []string{"CommandId", "Status", "Output"} {
				if val, ok := result[key]; ok {
					step.Outputs[key] = []string{fmt.Sprint(val)}
				}
			}
		}
		for _, output := range spec.Outputs {
			expr, e := jp.ParseString(output.Selector)
			if e != nil {
				continue
			}
			values := expr.Get(result)
			if len(values) == 1 {
				if list, ok := values[0].([]any); ok {
					values = list
				}
			}
			for _, v := range values {
				step.Outputs[output.Name] = append(step.Outputs[output.Name], fmt.Sprint(v))
			}
		}
		for key, value := range step.Outputs {
			r.Variables[spec.Name+"."+key] = value
		}
	}
	r.AutomationExecutionStatus = "InProgress"
	if err != nil {
		step.FailureMessage = err.Error()
		switch {
		case strings.HasPrefix(spec.OnFailure, "step:"):
			next = strings.TrimPrefix(spec.OnFailure, "step:")
		case spec.OnFailure == "Continue":
		default:
			r.AutomationExecutionStatus, r.FailureMessage, r.ExecutionEndTime = status, err.Error(), stamp(s.now())
			return
		}
	}
	if spec.IsEnd && next == "" {
		r.Index = len(r.Steps)
		return
	}
	if next == "" {
		next = spec.NextStep
	}
	if next == "" {
		r.Index++
		return
	}
	r.Index = slices.IndexFunc(r.Steps, func(step documentStep) bool { return step.Name == next })
	if r.Index < 0 {
		r.AutomationExecutionStatus, r.ExecutionEndTime, r.FailureMessage = "Failed", stamp(s.now()), "Unknown next step "+next+"."
	}
}

func resolveInputs(inputs map[string]any, vars map[string][]string) map[string]any {
	out := make(map[string]any, len(inputs))
	for key, v := range inputs {
		out[key] = resolveValue(v, vars)
	}
	return out
}

func resolveValue(value any, vars map[string][]string) any {
	switch v := value.(type) {
	case string:
		if match := substitution.FindStringSubmatch(v); len(match) > 0 && match[0] == v {
			if vals := vars[match[1]]; len(vals) > 1 {
				return vals
			}
		}
		return replaceParams(v, vars)
	case []any:
		out := make([]any, 0, len(v))
		for _, val := range v {
			resolved := resolveValue(val, vars)
			if list, ok := resolved.([]string); ok {
				for _, item := range list {
					out = append(out, item)
				}
			} else {
				out = append(out, resolved)
			}
		}
		return out
	case map[string]any:
		return resolveInputs(v, vars)
	default:
		return value
	}
}

func inputString(inputs map[string]any, key string) string {
	value := inputs[key]
	if value == nil {
		return ""
	}
	return fmt.Sprint(value)
}

func automationDuration(raw string) (time.Duration, error) {
	if raw == "" {
		return 0, nil
	}
	if !strings.HasPrefix(raw, "PT") {
		return 0, fmt.Errorf("invalid Automation sleep duration %q", raw)
	}
	d, err := time.ParseDuration(strings.ToLower(raw[2:]))
	if d <= 0 || err != nil {
		return 0, fmt.Errorf("invalid Automation sleep duration %q", raw)
	}
	return d, nil
}

func chooseBranch(inputs map[string]any) (string, error) {
	choices, _ := inputs["Choices"].([]any)
	for _, choice := range choices {
		c, _ := choice.(map[string]any)
		match, err := branchMatch(c)
		if err != nil {
			return "", err
		}
		if match {
			return inputString(c, "NextStep"), nil
		}
	}
	return inputString(inputs, "Default"), nil
}

func branchMatch(c map[string]any) (bool, error) {
	value := inputString(c, "Variable")
	for _, operator := range sortedKeys(c) {
		v := c[operator]
		switch operator {
		case "Variable", "NextStep":
		case "StringEquals":
			return value == fmt.Sprint(v), nil
		case "EqualsIgnoreCase":
			return strings.EqualFold(value, fmt.Sprint(v)), nil
		case "StartsWith":
			return strings.HasPrefix(value, fmt.Sprint(v)), nil
		case "EndsWith":
			return strings.HasSuffix(value, fmt.Sprint(v)), nil
		case "Contains":
			return strings.Contains(value, fmt.Sprint(v)), nil
		case "BooleanEquals":
			left, e1 := strconv.ParseBool(value)
			right, e2 := strconv.ParseBool(fmt.Sprint(v))
			return e1 == nil && e2 == nil && left == right, nil
		case "NumericEquals", "NumericGreater", "NumericGreaterOrEquals", "NumericLesser", "NumericLesserOrEquals":
			left, e1 := strconv.ParseFloat(value, 64)
			right, e2 := strconv.ParseFloat(fmt.Sprint(v), 64)
			if e1 != nil || e2 != nil {
				return false, nil
			}
			switch operator {
			case "NumericEquals":
				return left == right, nil
			case "NumericGreater":
				return left > right, nil
			case "NumericGreaterOrEquals":
				return left >= right, nil
			case "NumericLesser":
				return left < right, nil
			default:
				return left <= right, nil
			}
		case "Not":
			nested, _ := v.(map[string]any)
			match, err := branchMatch(nested)
			return !match, err
		case "And", "Or":
			children, _ := v.([]any)
			for _, child := range children {
				nested, _ := child.(map[string]any)
				match, err := branchMatch(nested)
				if err != nil || match == (operator == "Or") {
					return match, err
				}
			}
			return operator == "And", nil
		default:
			return false, fmt.Errorf("unsupported branch operator %s", operator)
		}
	}
	return false, errors.New("branch choice requires a comparison")
}

func (s *Service) automationRecord(ctx context.Context, id string) (automationRecord, error) {
	r, err := readResource[automationRecord](s, ctx, automations, id)
	if missing(err) {
		err = ssmerr("AutomationExecutionNotFoundException", "Automation execution %s does not exist.", id)
	}
	return r, err
}

func (s *Service) getAutomation(ctx context.Context, in *GetAutomationExecutionInput) (*GetAutomationExecutionOutput, error) {
	r, err := s.automationRecord(ctx, in.AutomationExecutionId)
	return &GetAutomationExecutionOutput{AutomationExecution: &r.AutomationExecution}, err
}

func (s *Service) describeAutomations(ctx context.Context, in *DescribeAutomationExecutionsInput) (*DescribeAutomationExecutionsOutput, error) {
	records, err := listResources[automationRecord](s, ctx, automations)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(records, func(a, b automationRecord) int { return b.ExecutionStartTime.Compare(a.ExecutionStartTime.Time) })
	var out []AutomationExecutionMetadata
	for _, r := range records {
		if slices.ContainsFunc(in.Filters, func(f AutomationExecutionFilter) bool {
			switch f.Key {
			case "DocumentNamePrefix":
				return !slices.ContainsFunc(f.Values, func(prefix string) bool { return strings.HasPrefix(r.DocumentName, prefix) })
			case "ExecutionStatus":
				return !slices.Contains(f.Values, r.AutomationExecutionStatus)
			case "ExecutionId":
				return !slices.Contains(f.Values, r.AutomationExecutionId)
			}
			return false
		}) {
			continue
		}
		var item AutomationExecutionMetadata
		if err := json.Unmarshal(marshalPayload(r.AutomationExecution), &item); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	items, next, err := page(out, in.MaxResults, in.NextToken)
	return &DescribeAutomationExecutionsOutput{AutomationExecutionMetadataList: items, NextToken: next}, err
}

func (s *Service) describeAutomationSteps(ctx context.Context, in *DescribeAutomationStepExecutionsInput) (*DescribeAutomationStepExecutionsOutput, error) {
	r, err := s.automationRecord(ctx, in.AutomationExecutionId)
	if err != nil {
		return nil, err
	}
	steps := slices.DeleteFunc(r.StepExecutions, func(v StepExecution) bool {
		return slices.ContainsFunc(in.Filters, func(f StepExecutionFilter) bool {
			switch f.Key {
			case "StepName":
				return !slices.Contains(f.Values, v.StepName)
			case "StepExecutionStatus":
				return !slices.Contains(f.Values, v.StepStatus)
			case "StepExecutionId":
				return !slices.Contains(f.Values, v.StepExecutionId)
			case "Action":
				return !slices.Contains(f.Values, v.Action)
			}
			return false
		})
	})
	if enabled(in.ReverseOrder) {
		slices.Reverse(steps)
	}
	items, next, err := page(steps, in.MaxResults, in.NextToken)
	return &DescribeAutomationStepExecutionsOutput{StepExecutions: items, NextToken: next}, err
}

func (s *Service) signalAutomation(ctx context.Context, in *SendAutomationSignalInput) (*SendAutomationSignalOutput, error) {
	if _, err := s.automationRecord(ctx, in.AutomationExecutionId); err != nil {
		return nil, err
	}
	job := s.automation[in.AutomationExecutionId]
	if job == nil || job.record.AutomationExecutionStatus != "Waiting" {
		return nil, ssmerr("InvalidAutomationSignalException", "The Automation execution is not waiting for approval.")
	}
	r := &job.record
	if in.SignalType != "Approve" && in.SignalType != "Reject" {
		return nil, ssmerr("InvalidAutomationSignalException", "SignalType must be Approve or Reject.")
	}
	caller := protocol.CallerFrom(ctx).Arn
	inputs := resolveInputs(r.Steps[r.Index].Inputs, r.Variables)
	if approvers := stringList(inputs["Approvers"]); len(approvers) > 0 && !slices.Contains(approvers, caller) {
		return nil, ssmerr("InvalidAutomationSignalException", "The caller is not an approver for this step.")
	}
	if in.SignalType == "Reject" {
		s.endAutomationStep(r, "Failed", "", errors.New("Automation approval was rejected"), nil, nil)
	} else if !slices.Contains(r.Approvers, caller) {
		r.Approvers = append(r.Approvers, caller)
		required, _ := strconv.Atoi(inputString(inputs, "MinRequiredApprovals"))
		if len(r.Approvers) >= max(required, 1) {
			s.endAutomationStep(r, "Success", "", nil, nil, nil)
		}
	}
	s.advanceAutomation(job)
	return nil, nil
}

func stringList(value any) []string {
	switch v := value.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, val := range v {
			out = append(out, fmt.Sprint(val))
		}
		return out
	case string:
		return []string{v}
	default:
		return nil
	}
}

func (s *Service) stopAutomation(ctx context.Context, in *StopAutomationExecutionInput) (*StopAutomationExecutionOutput, error) {
	if _, err := s.automationRecord(ctx, in.AutomationExecutionId); err != nil {
		return nil, err
	}
	job := s.automation[in.AutomationExecutionId]
	if job == nil {
		return nil, nil
	}
	r := &job.record
	if job.cancel != nil {
		job.cancel()
		job.cancel = nil
	}
	if r.CommandID != "" {
		_, _ = s.cancelCommand(r.ctx(), &CancelCommandInput{CommandId: r.CommandID})
	}
	if len(r.StepExecutions) > 0 {
		r.step().StepStatus, r.step().ExecutionEndTime = "Cancelled", stamp(s.now())
	}
	r.AutomationExecutionStatus, r.ExecutionEndTime = "Cancelled", stamp(s.now())
	s.storeAutomation(job)
	return nil, nil
}
