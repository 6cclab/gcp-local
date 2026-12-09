package ssm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/ec2"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/google/uuid"
	"sigs.k8s.io/yaml"
)

const commands = "command"

type commandRecord struct {
	Command
	Invocations []invocationRecord
}

type invocationRecord struct {
	InstanceID string
	Status     string
	Plugins    []GetCommandInvocationOutput
}

type commandJob struct {
	ctx                    context.Context
	record                 commandRecord
	guests                 []ec2.ManagedGuest
	steps                  []shellStep
	active                 map[int]*commandProcess
	concurrency, maxErrors int
}

type commandProcess struct {
	cancel   context.CancelFunc
	deadline time.Time
	step     int
}

type shellStep struct {
	name, action, script, directory string
	timeout                         time.Duration
}

type outputWriter interface {
	PutObject(context.Context, string, string, string, string, []byte) error
}

func (s *Service) SetCommandOutput(writer outputWriter, logs *protocol.Table) {
	s.objects, s.logs = writer, logs
}

var substitution = regexp.MustCompile(`\{\{\s*([^{}]+?)\s*\}\}`)

func replaceParams(value string, params map[string][]string) string {
	return substitution.ReplaceAllStringFunc(value, func(match string) string {
		if p, ok := params[substitution.FindStringSubmatch(match)[1]]; ok {
			return strings.Join(p, "\n")
		}
		return match
	})
}

func documentParams(body documentBody, given map[string][]string) map[string][]string {
	params := make(map[string][]string, len(body.Parameters)+len(given))
	for name, p := range body.Parameters {
		switch v := p.Default.(type) {
		case nil:
		case []any:
			for _, entry := range v {
				params[name] = append(params[name], fmt.Sprint(entry))
			}
		default:
			params[name] = []string{fmt.Sprint(v)}
		}
	}
	for name, p := range given {
		params[name] = p
	}
	return params
}

func stringInput(value any, params map[string][]string) string {
	switch v := value.(type) {
	case nil:
		return ""
	case []any:
		var lines []string
		for _, line := range v {
			lines = append(lines, replaceParams(fmt.Sprint(line), params))
		}
		return strings.Join(lines, "\n")
	default:
		return replaceParams(fmt.Sprint(v), params)
	}
}

func commandSteps(doc documentVersion, given map[string][]string) ([]shellStep, error) {
	var body documentBody
	if err := yaml.Unmarshal([]byte(doc.Content), &body); err != nil {
		return nil, err
	}
	if doc.DocumentType != "Command" || body.SchemaVersion != "2.2" || len(body.MainSteps) == 0 {
		return nil, ssmerr("InvalidDocument", "%s must be a Command document with schema version 2.2 and at least one step.", doc.Name)
	}
	params := documentParams(body, given)
	for name := range given {
		if _, ok := body.Parameters[name]; !ok {
			return nil, ssmerr("InvalidParameters", "Parameter %s is not defined in the document.", name)
		}
	}
	var steps []shellStep
	for _, p := range body.MainSteps {
		st := shellStep{name: p.Name, action: p.Action, timeout: time.Hour}
		switch p.Action {
		case "aws:runShellScript":
			st.script = stringInput(p.Inputs["runCommand"], params)
			st.directory = stringInput(p.Inputs["workingDirectory"], params)
			if text := stringInput(p.Inputs["timeoutSeconds"], params); text != "" {
				seconds, err := strconv.Atoi(text)
				if err != nil || seconds < 1 || seconds > 172800 {
					return nil, ssmerr("InvalidParameters", "Invalid execution timeout %s.", text)
				}
				st.timeout = time.Duration(seconds) * time.Second
			}
		case "aws:softwareInventory":
		case "aws:runPowerShellScript":
			return nil, ssmerr("UnsupportedPlatformType", "AWS-RunPowerShellScript is unavailable on local Linux instances.")
		case "aws:runPatchBaseline":
			return nil, ssmerr("InvalidDocument", "AWS-RunPatchBaseline execution is unavailable in aws-local.")
		default:
			return nil, ssmerr("InvalidDocument", "Command action %s is unavailable in aws-local.", p.Action)
		}
		steps = append(steps, st)
	}
	return steps, nil
}

func commandLimit(value string, count int, round func(float64) float64) (int, error) {
	pct := strings.HasSuffix(value, "%")
	number, err := strconv.Atoi(strings.TrimSuffix(value, "%"))
	if err != nil || number < 0 || pct && number > 100 {
		return 0, invalid("Invalid command limit %q.", value)
	}
	if pct {
		number = int(round(float64(number) * float64(count) / 100))
	}
	return number, nil
}

func (s *Service) registerCommands() {
	registerSSM(s, "SendCommand", serial(s, s.sendCommand))
	registerSSM(s, "CancelCommand", serial(s, s.cancelCommand))
	registerSSM(s, "GetCommandInvocation", s.getCommandInvocation)
	registerSSM(s, "ListCommands", s.listCommands)
	registerSSM(s, "ListCommandInvocations", s.listCommandInvocations)
	registerSSM(s, "DescribeInstanceInformation", s.describeManaged)
}

func (s *Service) sendCommand(ctx context.Context, in *SendCommandInput) (*SendCommandOutput, error) {
	if s.closed {
		return nil, errors.New("SSM is closed")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if in.ServiceRoleArn != "" && s.authorizeServiceRole != nil {
		if err := s.authorizeServiceRole(ctx, in.ServiceRoleArn); err != nil {
			return nil, err
		}
	}
	doc, err := s.document(ctx, in.DocumentName, in.DocumentVersion, "")
	if err != nil {
		return nil, err
	}
	if in.DocumentHash != "" {
		want := doc.Hash
		if strings.EqualFold(in.DocumentHashType, "Sha1") {
			want = doc.Sha1
		}
		if !strings.EqualFold(in.DocumentHash, want) {
			return nil, ssmerr("InvalidDocument", "The document hash does not match the specified document version.")
		}
	}
	steps, err := commandSteps(doc, in.Parameters)
	if err != nil {
		return nil, err
	}
	if len(in.InstanceIds) == 0 && len(in.Targets) == 0 {
		return nil, invalid("Specify instance IDs or targets.")
	}
	guests, err := s.managed(ctx)
	if err != nil {
		return nil, err
	}
	guests = selectGuests(guests, in.InstanceIds, in.Targets)
	for _, id := range in.InstanceIds {
		if !slices.ContainsFunc(guests, func(g ec2.ManagedGuest) bool { return g.ID == id }) {
			return nil, ssmerr("InvalidInstanceId", "Instance %s is not managed.", id)
		}
	}
	concurrency, maxErrors, timeout := in.MaxConcurrency, in.MaxErrors, in.TimeoutSeconds
	if concurrency == "" {
		concurrency = "50"
	}
	if maxErrors == "" {
		maxErrors = "0"
	}
	if timeout == 0 {
		timeout = 600
	}
	if timeout < 30 || timeout > 2592000 {
		return nil, invalid("TimeoutSeconds must be between 30 and 2592000.")
	}
	workers, err := commandLimit(concurrency, len(guests), math.Ceil)
	if err != nil || concurrency == "0" || concurrency == "0%" {
		return nil, invalid("Invalid MaxConcurrency %q.", concurrency)
	}
	failures, err := commandLimit(maxErrors, len(guests), math.Floor)
	if err != nil {
		return nil, err
	}
	id := uuid.NewString()
	now := s.now()
	group := in.CloudWatchOutputConfig
	if group != nil && enabled(group.CloudWatchOutputEnabled) && group.CloudWatchLogGroupName == "" {
		copy := *group
		copy.CloudWatchLogGroupName = "aws/ssm/" + in.DocumentName
		group = &copy
	}
	caller := protocol.CallerFrom(ctx)
	cmd := Command{CommandId: id, DocumentName: doc.Name, DocumentVersion: doc.DocumentVersion, Comment: in.Comment,
		ExpiresAfter: stamp(now.Add(time.Duration(timeout) * time.Second)), RequestedDateTime: stamp(now), Status: "Pending", StatusDetails: "Pending",
		Parameters: in.Parameters, InstanceIds: in.InstanceIds, Targets: in.Targets, TargetCount: len(guests), TimeoutSeconds: timeout,
		MaxConcurrency: concurrency, MaxErrors: maxErrors, ServiceRole: in.ServiceRoleArn, NotificationConfig: in.NotificationConfig,
		OutputS3BucketName: in.OutputS3BucketName, OutputS3KeyPrefix: in.OutputS3KeyPrefix, OutputS3Region: caller.Region,
		CloudWatchOutputConfig: group, AlarmConfiguration: in.AlarmConfiguration}
	job := &commandJob{ctx: context.WithoutCancel(ctx), record: commandRecord{Command: cmd}, guests: guests, steps: steps,
		active: map[int]*commandProcess{}, concurrency: max(workers, 1), maxErrors: failures}
	for _, g := range guests {
		job.record.Invocations = append(job.record.Invocations, invocationRecord{InstanceID: g.ID, Status: "Pending"})
	}
	if err := s.save(ctx, commands, id, job.record); err != nil {
		return nil, err
	}
	s.jobs[id] = job
	s.notifyCommand(job.ctx, cmd, "", cmd.Status)
	s.advanceCommand(id, job)
	return &SendCommandOutput{Command: &cmd}, nil
}

func enabled(v *bool) bool { return v != nil && *v }

func terminalCommand(status string) bool {
	switch status {
	case "Pending", "InProgress", "Delayed":
		return false
	}
	return true
}

func (s *Service) advanceCommand(id string, job *commandJob) {
	before := job.record.Status
	cmd := &job.record.Command
	now := s.now()
	for i := range job.record.Invocations {
		inv := &job.record.Invocations[i]
		if process := job.active[i]; process != nil && !now.Before(process.deadline) {
			process.cancel()
			delete(job.active, i)
			plugin := &inv.Plugins[process.step]
			finishPlugin(plugin, "TimedOut", "Execution Timed Out", -1, now)
			s.changeInvocation(job, inv, "TimedOut")
		}
	}
	s.countCommand(job)
	for i := range job.record.Invocations {
		inv := &job.record.Invocations[i]
		if inv.Status != "Pending" {
			continue
		}
		switch {
		case !now.Before(cmd.ExpiresAfter.Time):
			s.changeInvocation(job, inv, "DeliveryTimedOut")
		case cmd.ErrorCount > job.maxErrors:
			s.changeInvocation(job, inv, "Terminated")
		case len(job.active) < job.concurrency:
			g := job.guests[i]
			if !g.Online || g.Container == "" {
				continue
			}
			s.changeInvocation(job, inv, "InProgress")
			s.startPlugin(job, i, 0)
		}
	}
	s.countCommand(job)
	cmd.Status = "InProgress"
	switch {
	case cmd.CompletedCount == cmd.TargetCount:
		cmd.Status = "Success"
		if cmd.ErrorCount > job.maxErrors || cmd.ErrorCount > 0 && cmd.ErrorCount+cmd.DeliveryTimedOutCount == cmd.TargetCount {
			cmd.Status = "Failed"
		}
		if cmd.DeliveryTimedOutCount == cmd.TargetCount && cmd.TargetCount > 0 {
			cmd.Status = "TimedOut"
		}
		if cmd.TargetCount > 0 && slices.ContainsFunc(job.record.Invocations, func(i invocationRecord) bool { return i.Status == "Cancelled" }) {
			cmd.Status = "Cancelled"
		}
	case len(job.active) == 0 && cmd.CompletedCount == 0:
		cmd.Status = "Pending"
	}
	cmd.StatusDetails = statusDetails(cmd.Status)
	if err := s.save(job.ctx, commands, id, job.record); err != nil {
		log.Printf("SSM save command %s: %v", id, err)
	}
	if before != cmd.Status {
		s.notifyCommand(job.ctx, *cmd, "", cmd.Status)
	}
	if terminalCommand(cmd.Status) {
		delete(s.jobs, id)
	}
}

func invocationStatus(status string) string {
	switch status {
	case "DeliveryTimedOut":
		return "TimedOut"
	case "Terminated":
		return "Failed"
	default:
		return status
	}
}

func statusDetails(status string) string {
	switch status {
	case "InProgress":
		return "In Progress"
	case "TimedOut":
		return "Execution Timed Out"
	case "DeliveryTimedOut":
		return "Delivery Timed Out"
	default:
		return status
	}
}

func (s *Service) countCommand(job *commandJob) {
	cmd := &job.record.Command
	cmd.CompletedCount, cmd.ErrorCount, cmd.DeliveryTimedOutCount = 0, 0, 0
	for _, inv := range job.record.Invocations {
		if terminalCommand(inv.Status) {
			cmd.CompletedCount++
		}
		switch inv.Status {
		case "Failed", "TimedOut":
			cmd.ErrorCount++
		case "DeliveryTimedOut":
			cmd.DeliveryTimedOutCount++
		}
	}
}

func (s *Service) changeInvocation(job *commandJob, inv *invocationRecord, status string) {
	inv.Status = status
	s.notifyCommand(job.ctx, job.record.Command, inv.InstanceID, status)
}

func (s *Service) startPlugin(job *commandJob, i, j int) {
	ctx, cancel := context.WithCancel(job.ctx)
	step, g, cmd := job.steps[j], job.guests[i], job.record.Command
	now := s.now()
	process := &commandProcess{cancel: cancel, deadline: now.Add(step.timeout), step: j}
	job.active[i] = process
	inv := &job.record.Invocations[i]
	inv.Plugins = append(inv.Plugins, GetCommandInvocationOutput{CommandId: cmd.CommandId, InstanceId: g.ID, DocumentName: cmd.DocumentName,
		DocumentVersion: cmd.DocumentVersion, PluginName: step.name, Comment: cmd.Comment, CloudWatchOutputConfig: cmd.CloudWatchOutputConfig,
		Status: "InProgress", StatusDetails: "In Progress", ResponseCode: -1, ExecutionStartDateTime: now.UTC().Format(time.RFC3339Nano)})
	s.work.Add(1)
	go func() {
		defer s.work.Done()
		defer cancel()
		var out, stderr []byte
		var err error
		if step.action == "aws:softwareInventory" {
			err = s.collectInventory(ctx, g)
		} else {
			script := step.script
			if step.directory != "" {
				script = "cd -- \"$1\" || exit $?\n" + script
			}
			out, stderr, err = s.ec2.ExecManagedOutput(ctx, g, "/bin/sh", "-c", script, "ssm", step.directory)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed {
			return
		}
		if job.active[i] == process && !s.now().Before(process.deadline) {
			s.advanceCommand(cmd.CommandId, job)
		}
		plugin := &inv.Plugins[j]
		plugin.StandardOutputContent, plugin.StandardErrorContent = truncateOutput(out, 24000), truncateOutput(stderr, 8000)
		if job.active[i] != process {
			if len(out) > 0 || len(stderr) > 0 {
				s.writeCommandOutput(job.ctx, cmd, plugin, out, stderr)
				if err := s.save(job.ctx, commands, cmd.CommandId, job.record); err != nil {
					log.Printf("SSM save interrupted command %s output: %v", cmd.CommandId, err)
				}
			}
			return
		}
		delete(job.active, i)
		status, code := "Success", 0
		if err != nil {
			status, code = "Failed", 1
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				code = exit.ExitCode()
			}
			if len(stderr) == 0 {
				stderr = []byte(err.Error())
			}
		}
		plugin.StandardErrorContent = truncateOutput(stderr, 8000)
		s.writeCommandOutput(job.ctx, cmd, plugin, out, stderr)
		finishPlugin(plugin, status, status, code, s.now())
		switch {
		case status == "Failed" || j+1 == len(job.steps):
			s.changeInvocation(job, inv, status)
		default:
			s.startPlugin(job, i, j+1)
		}
		s.advanceCommand(cmd.CommandId, job)
	}()
}

func finishPlugin(plugin *GetCommandInvocationOutput, status, details string, code int, now time.Time) {
	plugin.Status, plugin.StatusDetails, plugin.ResponseCode = status, details, code
	plugin.ExecutionEndDateTime = now.UTC().Format(time.RFC3339Nano)
	start, _ := time.Parse(time.RFC3339Nano, plugin.ExecutionStartDateTime)
	plugin.ExecutionElapsedTime = fmt.Sprintf("PT%gS", now.Sub(start).Seconds())
}

func truncateOutput(data []byte, limit int) string {
	text := []rune(string(data))
	return string(text[:min(len(text), limit)])
}

func (s *Service) writeCommandOutput(ctx context.Context, cmd Command, plugin *GetCommandInvocationOutput, stdout, stderr []byte) {
	c := protocol.CallerFrom(ctx)
	for _, stream := range []struct {
		name string
		data []byte
		url  *string
	}{
		{"stdout", stdout, &plugin.StandardOutputUrl}, {"stderr", stderr, &plugin.StandardErrorUrl},
	} {
		if s.objects != nil && cmd.OutputS3BucketName != "" {
			key := path.Join(cmd.OutputS3KeyPrefix, cmd.CommandId, plugin.InstanceId, plugin.PluginName, stream.name)
			if err := s.objects.PutObject(ctx, c.Account, c.Region, cmd.OutputS3BucketName, key, stream.data); err != nil {
				log.Printf("SSM write command output to S3: %v", err)
			} else {
				*stream.url = fmt.Sprintf("https://%s.s3.%s.amazonaws.com/%s", cmd.OutputS3BucketName, c.Region, key)
			}
		}
		cfg := cmd.CloudWatchOutputConfig
		if cfg == nil || !enabled(cfg.CloudWatchOutputEnabled) || s.logs == nil || len(stream.data) == 0 {
			continue
		}
		group := cfg.CloudWatchLogGroupName
		name := strings.Join([]string{cmd.CommandId, plugin.InstanceId, plugin.PluginName, stream.name}, "/")
		_, _ = callJSON(ctx, s.logs, "CreateLogGroup", map[string]any{"logGroupName": group})
		_, _ = callJSON(ctx, s.logs, "CreateLogStream", map[string]any{"logGroupName": group, "logStreamName": name})
		for _, chunk := range outputChunks(string(stream.data), 240000) {
			if _, err := callJSON(ctx, s.logs, "PutLogEvents", map[string]any{"logGroupName": group, "logStreamName": name,
				"logEvents": []map[string]any{{"timestamp": s.now().UnixMilli(), "message": chunk}}}); err != nil {
				log.Printf("SSM write command output to CloudWatch Logs: %v", err)
			}
		}
	}
}

func outputChunks(text string, maxBytes int) []string {
	var chunks []string
	start := 0
	for i := range text {
		if i-start >= maxBytes {
			chunks = append(chunks, text[start:i])
			start = i
		}
	}
	return append(chunks, text[start:])
}

func callJSON(ctx context.Context, table *protocol.Table, action string, params any) ([]byte, error) {
	body, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	return table.CallJSON(ctx, action, body)
}

func (s *Service) notifyCommand(ctx context.Context, cmd Command, instance, status string) {
	if s.targets == nil {
		return
	}
	c := protocol.CallerFrom(ctx)
	detail := map[string]any{"command-id": cmd.CommandId, "document-name": cmd.DocumentName, "status": statusDetails(status)}
	eventType := "EC2 Command Status-change Notification"
	if instance != "" {
		detail["instance-id"] = instance
		eventType = "EC2 Command Invocation Status-change Notification"
	}
	event, _ := json.Marshal(map[string]any{"source": "aws.ssm", "detail-type": eventType, "detail": detail, "resources": []string{}})
	source := awslocal.MakeARN("ssm", c.Region, c.Account, "command/"+cmd.CommandId)
	_ = s.targets.Send(ctx, awslocal.MakeARN("events", c.Region, c.Account, "event-bus/default"), awslocal.Message{Body: event, Source: source, SourceAccount: c.Account})
	cfg := cmd.NotificationConfig
	if cfg == nil || cfg.NotificationArn == "" || (cfg.NotificationType == "Invocation") != (instance != "") {
		return
	}
	if len(cfg.NotificationEvents) > 0 && !slices.Contains(cfg.NotificationEvents, "All") && !slices.Contains(cfg.NotificationEvents, invocationStatus(status)) {
		return
	}
	msg, _ := json.Marshal(map[string]any{"commandId": cmd.CommandId, "documentName": cmd.DocumentName, "instanceId": instance, "status": invocationStatus(status)})
	if err := s.targets.Send(ctx, cfg.NotificationArn, awslocal.Message{Body: msg, Source: source, SourceAccount: c.Account, RoleARN: cmd.ServiceRole, Action: "sns:Publish"}); err != nil {
		log.Printf("SSM publish command notification: %v", err)
	}
}

func (s *Service) cancelCommand(ctx context.Context, in *CancelCommandInput) (*CancelCommandOutput, error) {
	rec, err := s.command(ctx, in.CommandId)
	if err != nil {
		return nil, err
	}
	job := s.jobs[in.CommandId]
	if job == nil || terminalCommand(rec.Status) {
		return nil, nil
	}
	for i := range job.record.Invocations {
		inv := &job.record.Invocations[i]
		if terminalCommand(inv.Status) || len(in.InstanceIds) > 0 && !slices.Contains(in.InstanceIds, inv.InstanceID) {
			continue
		}
		if p := job.active[i]; p != nil {
			p.cancel()
			delete(job.active, i)
			finishPlugin(&inv.Plugins[p.step], "Cancelled", "Cancelled", -1, s.now())
		}
		s.changeInvocation(job, inv, "Cancelled")
	}
	s.advanceCommand(in.CommandId, job)
	return nil, nil
}

func (s *Service) command(ctx context.Context, id string) (commandRecord, error) {
	r, err := readResource[commandRecord](s, ctx, commands, id)
	if missing(err) {
		err = ssmerr("InvalidCommandId", "The command ID %s does not exist.", id)
	}
	return r, err
}

func (s *Service) getCommandInvocation(ctx context.Context, in *GetCommandInvocationInput) (*GetCommandInvocationOutput, error) {
	r, err := s.command(ctx, in.CommandId)
	if err != nil {
		return nil, err
	}
	for _, v := range r.Invocations {
		if v.InstanceID != in.InstanceId {
			continue
		}
		for _, p := range v.Plugins {
			if in.PluginName == p.PluginName || in.PluginName == "" && len(v.Plugins) == 1 {
				return &p, nil
			}
		}
		if len(v.Plugins) > 1 && in.PluginName == "" {
			return nil, ssmerr("InvalidPluginName", "Specify the step name for a document with multiple steps.")
		}
		if len(v.Plugins) == 0 {
			return &GetCommandInvocationOutput{CommandId: r.CommandId, InstanceId: v.InstanceID, DocumentName: r.DocumentName, DocumentVersion: r.DocumentVersion,
				Status: invocationStatus(v.Status), StatusDetails: statusDetails(v.Status), ResponseCode: -1, CloudWatchOutputConfig: r.CloudWatchOutputConfig}, nil
		}
		return nil, ssmerr("InvalidPluginName", "The specified plugin name does not exist.")
	}
	return nil, ssmerr("InvocationDoesNotExist", "The command invocation does not exist.")
}

func matchCommandFilters(c Command, status string, filters []CommandFilter) bool {
	return !slices.ContainsFunc(filters, func(f CommandFilter) bool {
		switch f.Key {
		case "Status":
			return status != f.Value
		case "DocumentName":
			return c.DocumentName != f.Value
		case "ExecutionStage":
			return f.Value == "Complete" && !terminalCommand(status) || f.Value == "Executing" && terminalCommand(status)
		case "InvokedAfter", "InvokedBefore":
			t, err := time.Parse(time.RFC3339, f.Value)
			return err != nil || f.Key == "InvokedAfter" && !c.RequestedDateTime.After(t) || f.Key == "InvokedBefore" && !c.RequestedDateTime.Before(t)
		}
		return false
	})
}

func (s *Service) commandList(ctx context.Context, id string) ([]commandRecord, error) {
	if id != "" {
		r, err := s.command(ctx, id)
		return []commandRecord{r}, err
	}
	r, err := listResources[commandRecord](s, ctx, commands)
	slices.SortStableFunc(r, func(a, b commandRecord) int { return b.RequestedDateTime.Compare(a.RequestedDateTime.Time) })
	return r, err
}

func (s *Service) listCommands(ctx context.Context, in *ListCommandsInput) (*ListCommandsOutput, error) {
	recs, err := s.commandList(ctx, in.CommandId)
	if err != nil {
		return nil, err
	}
	var out []Command
	for _, r := range recs {
		if in.InstanceId != "" && !slices.ContainsFunc(r.Invocations, func(i invocationRecord) bool { return i.InstanceID == in.InstanceId }) {
			continue
		}
		if matchCommandFilters(r.Command, r.Status, in.Filters) {
			out = append(out, r.Command)
		}
	}
	items, next, err := page(out, in.MaxResults, in.NextToken)
	return &ListCommandsOutput{Commands: items, NextToken: next}, err
}

func (s *Service) listCommandInvocations(ctx context.Context, in *ListCommandInvocationsInput) (*ListCommandInvocationsOutput, error) {
	recs, err := s.commandList(ctx, in.CommandId)
	if err != nil {
		return nil, err
	}
	var out []CommandInvocation
	for _, r := range recs {
		for _, v := range r.Invocations {
			if in.InstanceId != "" && in.InstanceId != v.InstanceID || !matchCommandFilters(r.Command, invocationStatus(v.Status), in.Filters) {
				continue
			}
			item := CommandInvocation{CommandId: r.CommandId, InstanceId: v.InstanceID, Comment: r.Comment, DocumentName: r.DocumentName,
				DocumentVersion: r.DocumentVersion, RequestedDateTime: r.RequestedDateTime, Status: invocationStatus(v.Status), StatusDetails: statusDetails(v.Status),
				ServiceRole: r.ServiceRole, NotificationConfig: r.NotificationConfig, CloudWatchOutputConfig: r.CloudWatchOutputConfig}
			for _, p := range v.Plugins {
				item.StandardOutputUrl, item.StandardErrorUrl = p.StandardOutputUrl, p.StandardErrorUrl
				if !enabled(in.Details) {
					continue
				}
				start, _ := time.Parse(time.RFC3339Nano, p.ExecutionStartDateTime)
				plugin := CommandPlugin{Name: p.PluginName, Status: p.Status, StatusDetails: p.StatusDetails, ResponseCode: p.ResponseCode,
					ResponseStartDateTime: stamp(start), Output: truncateOutput([]byte(p.StandardOutputContent+p.StandardErrorContent), 2500),
					StandardOutputUrl: p.StandardOutputUrl, StandardErrorUrl: p.StandardErrorUrl,
					OutputS3Region: r.OutputS3Region, OutputS3BucketName: r.OutputS3BucketName, OutputS3KeyPrefix: r.OutputS3KeyPrefix}
				if end, e := time.Parse(time.RFC3339Nano, p.ExecutionEndDateTime); e == nil {
					plugin.ResponseFinishDateTime = stamp(end)
				}
				item.CommandPlugins = append(item.CommandPlugins, plugin)
			}
			out = append(out, item)
		}
	}
	items, next, err := page(out, in.MaxResults, in.NextToken)
	return &ListCommandInvocationsOutput{CommandInvocations: items, NextToken: next}, err
}
