package ssm

import (
	"context"
	"encoding/json"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/events"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/google/uuid"
)

const associations = "association"

type associationRecord struct {
	Versions   []AssociationDescription
	Tags       []Tag
	Caller     protocol.Caller
	Next       time.Time
	Executions []associationRun
}

type associationRun struct {
	AssociationExecution
	CommandID string
}

func (r *associationRecord) latest() *AssociationDescription { return &r.Versions[len(r.Versions)-1] }

func (s *Service) registerAssociations() {
	registerSSM(s, "CreateAssociation", serial(s, s.createAssociation))
	registerSSM(s, "UpdateAssociation", serial(s, s.updateAssociation))
	registerSSM(s, "DeleteAssociation", serial(s, s.deleteAssociation))
	registerSSM(s, "DescribeAssociation", s.describeAssociation)
	registerSSM(s, "ListAssociations", s.listAssociations)
	registerSSM(s, "DescribeAssociationExecutions", s.describeAssociationExecutions)
	registerSSM(s, "DescribeAssociationExecutionTargets", s.describeAssociationTargets)
	registerSSM(s, "StartAssociationsOnce", serial(s, s.startAssociationsOnce))
	registerSSM(s, "ListAssociationVersions", s.listAssociationVersions)
}

func associationSchedule(expr string) (events.Schedule, error) {
	if strings.HasPrefix(expr, "cron(") && strings.HasSuffix(expr, ")") {
		fields := strings.Fields(strings.TrimSuffix(strings.TrimPrefix(expr, "cron("), ")"))
		// State Manager permits seconds and permits omitting the year.
		switch len(fields) {
		case 5:
			fields = append(fields, "*")
		case 6:
			if fields[0] == "0" && (fields[3] == "?" || fields[5] == "?") {
				fields = append(fields[1:], "*")
			}
		case 7:
			if fields[0] != "0" {
				return events.Schedule{}, ssmerr("InvalidSchedule", "The cron seconds field must be zero.")
			}
			fields = fields[1:]
		}
		expr = "cron(" + strings.Join(fields, " ") + ")"
	}
	return events.ParseSchedule(expr)
}

func scheduleAssociation(a AssociationDescription, now time.Time, runNow bool) (time.Time, error) {
	if a.ScheduleExpression == "" {
		if enabled(a.ApplyOnlyAtCronInterval) || a.ScheduleOffset != 0 {
			return time.Time{}, ssmerr("InvalidSchedule", "A cron schedule is required.")
		}
		return now, nil
	}
	schedule, err := associationSchedule(a.ScheduleExpression)
	if err != nil {
		return time.Time{}, ssmerr("InvalidSchedule", "%s", err)
	}
	if a.ScheduleOffset < 0 || a.ScheduleOffset > 6 || (enabled(a.ApplyOnlyAtCronInterval) || a.ScheduleOffset > 0) && !strings.HasPrefix(a.ScheduleExpression, "cron(") {
		return time.Time{}, ssmerr("InvalidSchedule", "Schedule offsets and ApplyOnlyAtCronInterval require cron.")
	}
	if runNow && !enabled(a.ApplyOnlyAtCronInterval) {
		return now, nil
	}
	offset := time.Duration(a.ScheduleOffset) * 24 * time.Hour
	next := schedule.Next(a.LastUpdateAssociationDate.Time, now.Add(-offset))
	if next.IsZero() {
		return next, nil
	}
	return next.Add(offset), nil
}

func (s *Service) validateAssociation(ctx context.Context, a AssociationDescription) error {
	d, err := s.document(ctx, a.Name, a.DocumentVersion, "")
	if err != nil {
		return err
	}
	if d.DocumentType != "Command" {
		return ssmerr("InvalidDocument", "State Manager requires a Command document in aws-local.")
	}
	if len(a.Targets) == 0 && a.InstanceId == "" {
		return ssmerr("InvalidTarget", "An instance ID or targets are required.")
	}
	if a.InstanceId != "" && len(a.Targets) > 0 {
		return ssmerr("InvalidTarget", "Specify either InstanceId or Targets.")
	}
	return nil
}

func (s *Service) createAssociation(ctx context.Context, in *CreateAssociationInput) (*CreateAssociationOutput, error) {
	var a AssociationDescription
	if err := json.Unmarshal(marshalPayload(in), &a); err != nil {
		return nil, err
	}
	if a.DocumentVersion == "" {
		a.DocumentVersion = "$DEFAULT"
	}
	if err := s.validateAssociation(ctx, a); err != nil {
		return nil, err
	}
	if err := checkTags(in.Tags); err != nil {
		return nil, err
	}
	if in.InstanceId != "" {
		if _, err := s.association(ctx, "", in.Name, in.InstanceId); err == nil {
			return nil, ssmerr("AssociationAlreadyExists", "The association already exists.")
		}
	}
	now := s.now()
	a.AssociationId, a.AssociationVersion, a.Date, a.LastUpdateAssociationDate = uuid.NewString(), "1", stamp(now), stamp(now)
	a.Status = &AssociationStatus{Date: stamp(now), Name: "Pending", Message: "Association created."}
	a.Overview = &AssociationOverview{Status: "Pending", DetailedStatus: "Creating"}
	next, err := scheduleAssociation(a, now, true)
	if err != nil {
		return nil, err
	}
	c := protocol.CallerFrom(ctx)
	record := associationRecord{Versions: []AssociationDescription{a}, Caller: c, Tags: in.Tags, Next: next}
	if err := s.save(ctx, associations, a.AssociationId, record); err != nil {
		return nil, err
	}
	s.associationScopes[scopeKey{c.Account, c.Region}] = true
	return &CreateAssociationOutput{AssociationDescription: &a}, nil
}

func (s *Service) association(ctx context.Context, id, name, instance string) (associationRecord, error) {
	if id != "" {
		r, err := readResource[associationRecord](s, ctx, associations, id)
		if missing(err) {
			err = ssmerr("AssociationDoesNotExist", "The specified association does not exist.")
		}
		return r, err
	}
	records, err := listResources[associationRecord](s, ctx, associations)
	if err != nil {
		return associationRecord{}, err
	}
	for _, r := range records {
		a := r.latest()
		if a.Name == name && a.InstanceId == instance {
			return r, nil
		}
	}
	return associationRecord{}, ssmerr("AssociationDoesNotExist", "The specified association does not exist.")
}

func (s *Service) updateAssociation(ctx context.Context, in *UpdateAssociationInput) (*UpdateAssociationOutput, error) {
	r, err := s.association(ctx, in.AssociationId, "", "")
	if err != nil {
		return nil, err
	}
	a := *r.latest()
	if in.AssociationVersion != "" && in.AssociationVersion != a.AssociationVersion {
		return nil, ssmerr("InvalidAssociationVersion", "The association version does not match the latest version.")
	}
	if err := json.Unmarshal(marshalPayload(in), &a); err != nil {
		return nil, err
	}
	// Nil denotes an omitted patch field. A supplied empty list or map clears it.
	if in.Parameters != nil {
		a.Parameters = in.Parameters
	}
	if in.Targets != nil {
		a.Targets = in.Targets
	}
	if in.CalendarNames != nil {
		a.CalendarNames = in.CalendarNames
	}
	if in.TargetLocations != nil {
		a.TargetLocations = in.TargetLocations
	}
	if in.TargetMaps != nil {
		a.TargetMaps = in.TargetMaps
	}
	if err := s.validateAssociation(ctx, a); err != nil {
		return nil, err
	}
	n, _ := strconv.Atoi(r.latest().AssociationVersion)
	a.AssociationVersion = strconv.Itoa(n + 1)
	now := s.now()
	a.LastUpdateAssociationDate = stamp(now)
	next, err := scheduleAssociation(a, now, true)
	if err != nil {
		return nil, err
	}
	r.Next = next
	r.Caller = protocol.CallerFrom(ctx)
	r.Versions = append(r.Versions, a)
	return &UpdateAssociationOutput{AssociationDescription: &a}, s.save(ctx, associations, a.AssociationId, r)
}

func (s *Service) deleteAssociation(ctx context.Context, in *DeleteAssociationInput) (*DeleteAssociationOutput, error) {
	r, err := s.association(ctx, in.AssociationId, in.Name, in.InstanceId)
	if err != nil {
		return nil, err
	}
	return nil, s.remove(ctx, associations, r.latest().AssociationId)
}

func (s *Service) describeAssociation(ctx context.Context, in *DescribeAssociationInput) (*DescribeAssociationOutput, error) {
	r, err := s.association(ctx, in.AssociationId, in.Name, in.InstanceId)
	if err != nil {
		return nil, err
	}
	if in.AssociationVersion == "" || in.AssociationVersion == "$LATEST" {
		return &DescribeAssociationOutput{AssociationDescription: r.latest()}, nil
	}
	for _, a := range r.Versions {
		if a.AssociationVersion == in.AssociationVersion {
			return &DescribeAssociationOutput{AssociationDescription: &a}, nil
		}
	}
	return nil, ssmerr("InvalidAssociationVersion", "The specified association version does not exist.")
}

func (s *Service) listAssociations(ctx context.Context, in *ListAssociationsInput) (*ListAssociationsOutput, error) {
	recs, err := listResources[associationRecord](s, ctx, associations)
	if err != nil {
		return nil, err
	}
	var out []Association
	for _, r := range recs {
		a := r.latest()
		if slices.ContainsFunc(in.AssociationFilterList, func(f AssociationFilter) bool {
			switch f.Key {
			case "Name":
				return f.Value != a.Name
			case "AssociationName":
				return f.Value != a.AssociationName
			case "AssociationId":
				return f.Value != a.AssociationId
			case "InstanceId":
				return f.Value != a.InstanceId && !slices.ContainsFunc(a.Targets, func(t Target) bool {
					return t.Key == "InstanceIds" && slices.Contains(t.Values, f.Value)
				})
			case "Status":
				return a.Overview == nil || f.Value != a.Overview.Status
			case "AssociationVersion":
				return f.Value != a.AssociationVersion
			}
			return false
		}) {
			continue
		}
		var item Association
		if err := json.Unmarshal(marshalPayload(a), &item); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	items, next, err := page(out, in.MaxResults, in.NextToken)
	return &ListAssociationsOutput{Associations: items, NextToken: next}, err
}

func (s *Service) listAssociationVersions(ctx context.Context, in *ListAssociationVersionsInput) (*ListAssociationVersionsOutput, error) {
	r, err := s.association(ctx, in.AssociationId, "", "")
	if err != nil {
		return nil, err
	}
	var versions []AssociationVersionInfo
	for _, a := range r.Versions {
		var version AssociationVersionInfo
		if err := json.Unmarshal(marshalPayload(a), &version); err != nil {
			return nil, err
		}
		version.CreatedDate = a.LastUpdateAssociationDate
		versions = append(versions, version)
	}
	items, next, err := page(versions, in.MaxResults, in.NextToken)
	return &ListAssociationVersionsOutput{AssociationVersions: items, NextToken: next}, err
}

func (s *Service) advanceAssociations(ctx context.Context) {
	records, err := listResources[associationRecord](s, ctx, associations)
	if err != nil {
		log.Printf("SSM read associations: %v", err)
		return
	}
	for _, r := range records {
		ctx := protocol.WithCaller(ctx, r.Caller)
		a := r.latest()
		changed := false
		for i := range r.Executions {
			run := &r.Executions[i]
			if run.Status != "InProgress" {
				continue
			}
			cmd, err := s.command(ctx, run.CommandID)
			if err == nil && terminalCommand(cmd.Status) {
				run.Status, run.DetailedStatus, run.LastExecutionDate = cmd.Status, cmd.StatusDetails, stamp(s.now())
				run.ResourceCountByStatus = string(marshalPayload(invocationCounts(cmd)))
				changed = true
				if i == len(r.Executions)-1 && a.AssociationVersion == run.AssociationVersion {
					s.recordAssociationStatus(a, *run, invocationCounts(cmd))
				}
			}
		}
		if !r.Next.IsZero() && !s.now().Before(r.Next) {
			s.runAssociation(ctx, &r)
			r.Next = time.Time{}
			if a.ScheduleExpression != "" {
				r.Next, _ = scheduleAssociation(*a, s.now(), false)
			}
			changed = true
		}
		if changed {
			if err := s.save(ctx, associations, a.AssociationId, r); err != nil {
				log.Printf("SSM save association %s: %v", a.AssociationId, err)
			}
		}
	}
}

func invocationCounts(cmd commandRecord) map[string]int {
	counts := map[string]int{}
	for _, v := range cmd.Invocations {
		counts[v.Status]++
	}
	return counts
}

func (s *Service) recordAssociationStatus(a *AssociationDescription, run associationRun, counts map[string]int) {
	a.LastExecutionDate = run.LastExecutionDate
	a.Status = &AssociationStatus{Date: stamp(s.now()), Name: run.Status, Message: run.DetailedStatus}
	a.Overview = &AssociationOverview{Status: run.Status, DetailedStatus: run.DetailedStatus, AssociationStatusAggregatedCount: counts}
	if run.Status == "Success" {
		a.LastSuccessfulExecutionDate = a.LastExecutionDate
	}
}

func (s *Service) runAssociation(ctx context.Context, r *associationRecord) {
	a := r.latest()
	now := stamp(s.now())
	run := associationRun{AssociationExecution: AssociationExecution{AssociationId: a.AssociationId, AssociationVersion: a.AssociationVersion, ExecutionId: uuid.NewString(),
		Status: "InProgress", DetailedStatus: "In Progress", CreatedTime: now, LastExecutionDate: now, AlarmConfiguration: a.AlarmConfiguration}}
	input := &SendCommandInput{DocumentName: a.Name, DocumentVersion: a.DocumentVersion, Parameters: a.Parameters, Targets: a.Targets, MaxConcurrency: a.MaxConcurrency,
		MaxErrors: a.MaxErrors, Comment: "State Manager association " + a.AssociationId}
	if a.InstanceId != "" {
		input.InstanceIds = []string{a.InstanceId}
	}
	if out := a.OutputLocation; out != nil && out.S3Location != nil {
		input.OutputS3BucketName, input.OutputS3KeyPrefix = out.S3Location.OutputS3BucketName, out.S3Location.OutputS3KeyPrefix
	}
	cmd, err := s.sendCommand(ctx, input)
	if err != nil {
		run.Status, run.DetailedStatus = "Failed", err.Error()
	} else {
		run.CommandID = cmd.Command.CommandId
	}
	r.Executions = append(r.Executions, run)
	s.recordAssociationStatus(a, run, nil)
}

func (s *Service) startAssociationsOnce(ctx context.Context, in *StartAssociationsOnceInput) (*StartAssociationsOnceOutput, error) {
	records := make([]associationRecord, 0, len(in.AssociationIds))
	for _, id := range in.AssociationIds {
		r, err := s.association(ctx, id, "", "")
		if err != nil {
			return nil, err
		}
		records = append(records, r)
	}
	for _, r := range records {
		s.runAssociation(protocol.WithCaller(ctx, r.Caller), &r)
		if err := s.save(ctx, associations, r.latest().AssociationId, r); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func (s *Service) describeAssociationExecutions(ctx context.Context, in *DescribeAssociationExecutionsInput) (*DescribeAssociationExecutionsOutput, error) {
	r, err := s.association(ctx, in.AssociationId, "", "")
	if err != nil {
		return nil, err
	}
	var out []AssociationExecution
	for i := len(r.Executions) - 1; i >= 0; i-- {
		run := r.Executions[i]
		if slices.ContainsFunc(in.Filters, func(f AssociationExecutionFilter) bool {
			switch f.Key {
			case "ExecutionId":
				return f.Value != run.ExecutionId
			case "Status":
				return f.Value != run.Status
			case "CreatedTime":
				t, err := time.Parse(time.RFC3339, f.Value)
				if err != nil {
					return true
				}
				switch f.Type {
				case "GREATER_THAN":
					return !run.CreatedTime.After(t)
				case "LESS_THAN":
					return !run.CreatedTime.Before(t)
				default:
					return !run.CreatedTime.Equal(t)
				}
			}
			return false
		}) {
			continue
		}
		out = append(out, run.AssociationExecution)
	}
	items, next, err := page(out, in.MaxResults, in.NextToken)
	return &DescribeAssociationExecutionsOutput{AssociationExecutions: items, NextToken: next}, err
}

func (s *Service) describeAssociationTargets(ctx context.Context, in *DescribeAssociationExecutionTargetsInput) (*DescribeAssociationExecutionTargetsOutput, error) {
	r, err := s.association(ctx, in.AssociationId, "", "")
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(r.Executions, func(run associationRun) bool { return run.ExecutionId == in.ExecutionId })
	if i < 0 {
		return nil, ssmerr("AssociationExecutionDoesNotExist", "The specified association execution does not exist.")
	}
	run := r.Executions[i]
	var out []AssociationExecutionTarget
	if run.CommandID != "" {
		cmd, err := s.command(ctx, run.CommandID)
		if err != nil {
			return nil, err
		}
		for _, inv := range cmd.Invocations {
			if slices.ContainsFunc(in.Filters, func(f AssociationExecutionTargetsFilter) bool {
				switch f.Key {
				case "Status":
					return inv.Status != f.Value
				case "ResourceId":
					return inv.InstanceID != f.Value
				case "ResourceType":
					return f.Value != "ManagedInstance"
				}
				return false
			}) {
				continue
			}
			out = append(out, AssociationExecutionTarget{AssociationId: run.AssociationId, AssociationVersion: run.AssociationVersion, ExecutionId: run.ExecutionId,
				ResourceId: inv.InstanceID, ResourceType: "ManagedInstance", Status: inv.Status, DetailedStatus: statusDetails(inv.Status),
				LastExecutionDate: run.LastExecutionDate, OutputSource: &OutputSource{OutputSourceId: run.CommandID, OutputSourceType: "RunCommand"}})
		}
	}
	items, next, err := page(out, in.MaxResults, in.NextToken)
	return &DescribeAssociationExecutionTargetsOutput{AssociationExecutionTargets: items, NextToken: next}, err
}
