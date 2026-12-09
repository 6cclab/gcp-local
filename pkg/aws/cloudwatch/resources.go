package cloudwatch

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const (
	dashboardKind = "dashboard"
	detectorKind  = "detector"
	streamKind    = "metric-stream"
	ruleKind      = "insight-rule"
	tagKind       = "tags"
)

type dashboard struct {
	DashboardEntry
	Body string
}

var dashboardName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,255}$`)

func (s *Service) putDashboard(ctx context.Context, in *PutDashboardInput) (*PutDashboardOutput, error) {
	if !dashboardName.MatchString(in.DashboardName) {
		return nil, protocol.Invalid("Invalid dashboard name.")
	}
	var doc struct {
		Widgets []json.RawMessage `json:"widgets"`
	}
	if err := json.Unmarshal([]byte(in.DashboardBody), &doc); err != nil || doc.Widgets == nil {
		return nil, invalidDashboard("/widgets", "The field must be a JSON array.")
	}
	if len(doc.Widgets) > 500 {
		return nil, invalidDashboard("/widgets", "The dashboard can contain at most 500 widgets.")
	}
	out := &PutDashboardOutput{DashboardValidationMessages: []DashboardValidationMessage{}}
	for i, raw := range doc.Widgets {
		var item struct {
			Type       string                     `json:"type"`
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(raw, &item); err != nil || item.Type == "" || item.Properties == nil {
			return nil, invalidDashboard(fmt.Sprintf("/widgets/%d", i), "The widget must have a type and properties.")
		}
		if !slices.Contains([]string{"metric", "text", "log", "alarm", "explorer"}, item.Type) {
			out.DashboardValidationMessages = append(out.DashboardValidationMessages, DashboardValidationMessage{DataPath: fmt.Sprintf("/widgets/%d/type", i), Message: "Unrecognized widget type."})
		}
	}
	db, _, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	c := protocol.CallerFrom(ctx)
	arn := awslocal.MakeARN("cloudwatch", "", c.Account, "dashboard/"+in.DashboardName)
	entry := dashboard{DashboardEntry: DashboardEntry{DashboardName: in.DashboardName, DashboardArn: arn, Size: ptr(int64(len(in.DashboardBody))), LastModified: protocol.TimePtr(s.now())}, Body: in.DashboardBody}
	s.alarmMu.Lock()
	defer s.alarmMu.Unlock()
	return out, putTaggedObject(ctx, db, "", dashboardKind, in.DashboardName, arn, entry, in.Tags)
}

func invalidDashboard(path, message string) *protocol.Error {
	return &protocol.Error{
		Status: 400, Code: "DashboardInvalidInputError", QueryCode: "InvalidParameterInput",
		Message: "The dashboard body is invalid.",
		Details: map[string]any{"dashboardValidationMessages": []DashboardValidationMessage{{DataPath: path, Message: message}}},
	}
}

func (s *Service) getDashboard(ctx context.Context, in *GetDashboardInput) (*GetDashboardOutput, error) {
	db, _, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	d, found, err := getObject[dashboard](ctx, db, "", dashboardKind, in.DashboardName)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, &protocol.Error{Status: 404, Code: "DashboardNotFoundError", QueryCode: "ResourceNotFound", Message: fmt.Sprintf("Dashboard %s does not exist.", in.DashboardName)}
	}
	return &GetDashboardOutput{DashboardArn: d.DashboardArn, DashboardBody: d.Body, DashboardName: d.DashboardName}, nil
}

func (s *Service) listDashboards(ctx context.Context, in *ListDashboardsInput) (*ListDashboardsOutput, error) {
	db, _, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	all, err := objects[dashboard](ctx, db, "", dashboardKind)
	if err != nil {
		return nil, err
	}
	entries := []DashboardEntry{}
	for _, item := range all {
		if strings.HasPrefix(item.name, in.DashboardNamePrefix) {
			entries = append(entries, item.data.DashboardEntry)
		}
	}
	start, end, next, err := page(in.NextToken, 1000, len(entries))
	if err != nil {
		return nil, err
	}
	return &ListDashboardsOutput{DashboardEntries: entries[start:end], NextToken: next}, nil
}

func (s *Service) deleteDashboards(ctx context.Context, in *DeleteDashboardsInput) (*DeleteDashboardsOutput, error) {
	db, _, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	s.alarmMu.Lock()
	defer s.alarmMu.Unlock()
	return nil, deleteTaggedObjects(ctx, db, "", dashboardKind, protocol.CallerFrom(ctx).Account, in.DashboardNames)
}

func detectorID(namespace, name, stat string, dims []Dimension, single *SingleMetricAnomalyDetector, math *MetricMathAnomalyDetector) string {
	var account string
	if single != nil {
		namespace, name, stat, dims, account = single.Namespace, single.MetricName, single.Stat, single.Dimensions, single.AccountId
	}
	raw, _ := json.Marshal([]any{namespace, name, stat, dimsKey(dims), account, math})
	hash := sha256.Sum256(raw)
	return fmt.Sprintf("%x", hash[:16])
}

func (s *Service) putAnomalyDetector(ctx context.Context, in *PutAnomalyDetectorInput) (*PutAnomalyDetectorOutput, error) {
	db, region, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	if in.MetricMathAnomalyDetector == nil && in.SingleMetricAnomalyDetector == nil && (in.Namespace == "" || in.MetricName == "" || in.Stat == "") {
		return nil, protocol.Invalid("Specify a single metric or metric math anomaly detector.")
	}
	if m := in.MetricMathAnomalyDetector; m != nil {
		if _, err := compileQueries(m.MetricDataQueries); err != nil {
			return nil, err
		}
	}
	d, err := copyShape[AnomalyDetector](in)
	if err != nil {
		return nil, err
	}
	d.AnomalyDetectorId = detectorID(in.Namespace, in.MetricName, in.Stat, in.Dimensions, in.SingleMetricAnomalyDetector, in.MetricMathAnomalyDetector)
	d.StateValue = "PENDING_TRAINING"
	return &PutAnomalyDetectorOutput{AnomalyDetectorId: d.AnomalyDetectorId}, putObject(ctx, db, region, detectorKind, d.AnomalyDetectorId, d)
}

func (s *Service) describeAnomalyDetectors(ctx context.Context, in *DescribeAnomalyDetectorsInput) (*DescribeAnomalyDetectorsOutput, error) {
	db, region, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	all, err := objects[AnomalyDetector](ctx, db, region, detectorKind)
	if err != nil {
		return nil, err
	}
	out := []AnomalyDetector{}
	for _, item := range all {
		d := item.data
		ns, name, dims := d.Namespace, d.MetricName, d.Dimensions
		if m := d.SingleMetricAnomalyDetector; m != nil {
			ns, name, dims = m.Namespace, m.MetricName, m.Dimensions
		}
		kind := "SINGLE_METRIC"
		if d.MetricMathAnomalyDetector != nil {
			kind = "METRIC_MATH"
		}
		if in.Namespace != "" && in.Namespace != ns || in.MetricName != "" && in.MetricName != name ||
			len(in.Dimensions) > 0 && dimsKey(in.Dimensions) != dimsKey(dims) ||
			len(in.AnomalyDetectorIds) > 0 && !slices.Contains(in.AnomalyDetectorIds, d.AnomalyDetectorId) ||
			len(in.AnomalyDetectorTypes) > 0 && !slices.Contains(in.AnomalyDetectorTypes, kind) {
			continue
		}
		if trained, err := s.detectorTrained(ctx, db, region, d); err == nil && trained {
			d.StateValue = "TRAINED"
		}
		out = append(out, d)
	}
	start, end, next, err := page(in.NextToken, recordLimit(in.MaxResults), len(out))
	if err != nil {
		return nil, err
	}
	return &DescribeAnomalyDetectorsOutput{AnomalyDetectors: out[start:end], NextToken: next}, nil
}

func (s *Service) deleteAnomalyDetector(ctx context.Context, in *DeleteAnomalyDetectorInput) (*DeleteAnomalyDetectorOutput, error) {
	db, region, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	id := in.AnomalyDetectorId
	if id == "" {
		id = detectorID(in.Namespace, in.MetricName, in.Stat, in.Dimensions, in.SingleMetricAnomalyDetector, in.MetricMathAnomalyDetector)
	}
	return nil, deleteObjects(ctx, db, region, detectorKind, []string{id})
}

func (s *Service) putMetricStream(ctx context.Context, in *PutMetricStreamInput) (*PutMetricStreamOutput, error) {
	db, region, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	if in.Name == "" || len(in.Name) > 255 || in.FirehoseArn == "" || in.RoleArn == "" || in.OutputFormat == "" {
		return nil, protocol.Invalid("Name, FirehoseArn, RoleArn, and OutputFormat are required.")
	}
	dest, destErr := awslocal.ParseARN(in.FirehoseArn)
	role, roleErr := awslocal.ParseARN(in.RoleArn)
	if destErr != nil || dest.Service != "firehose" || dest.Region != region || !strings.HasPrefix(dest.Resource, "deliverystream/") ||
		roleErr != nil || role.Service != "iam" || role.Region != "" || !strings.HasPrefix(role.Resource, "role/") {
		return nil, protocol.Invalid("Invalid FirehoseArn or RoleArn.")
	}
	if !slices.Contains([]string{"json", "opentelemetry0.7", "opentelemetry1.0"}, in.OutputFormat) || len(in.IncludeFilters) > 0 && len(in.ExcludeFilters) > 0 {
		return nil, protocol.Invalid("Invalid output format or filters.")
	}
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	for _, conf := range in.StatisticsConfigurations {
		if len(conf.IncludeMetrics) == 0 || len(conf.IncludeMetrics) > 100 || len(conf.AdditionalStatistics) == 0 || len(conf.AdditionalStatistics) > 20 {
			return nil, protocol.Invalid("Invalid StatisticsConfigurations.")
		}
		for _, stat := range conf.AdditionalStatistics {
			_, percentileOK := percentile(stat)
			_, rangeOK := parseStatisticRange(stat)
			if !percentileOK && (in.OutputFormat != "json" || !rangeOK && !validStat(stat)) {
				return nil, protocol.Invalid("Invalid additional statistic %s.", stat)
			}
		}
	}
	old, found, err := getObject[GetMetricStreamOutput](ctx, db, region, streamKind, in.Name)
	if err != nil {
		return nil, err
	}
	st, err := copyShape[GetMetricStreamOutput](in)
	if err != nil {
		return nil, err
	}
	st.Arn = awslocal.MakeARN("cloudwatch", region, protocol.CallerFrom(ctx).Account, "metric-stream/"+in.Name)
	st.LastUpdateDate = protocol.TimePtr(s.now())
	st.CreationDate, st.State = st.LastUpdateDate, "running"
	if found {
		st.CreationDate, st.State = old.CreationDate, old.State
	}
	return &PutMetricStreamOutput{Arn: st.Arn}, putTaggedObject(ctx, db, region, streamKind, in.Name, st.Arn, st, in.Tags)
}

func (s *Service) getMetricStream(ctx context.Context, in *GetMetricStreamInput) (*GetMetricStreamOutput, error) {
	db, region, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	out, found, err := getObject[GetMetricStreamOutput](ctx, db, region, streamKind, in.Name)
	if err == nil && !found {
		err = protocol.Errorf(404, "ResourceNotFoundException", "Metric stream %s does not exist.", in.Name)
	}
	return &out, err
}

func (s *Service) listMetricStreams(ctx context.Context, in *ListMetricStreamsInput) (*ListMetricStreamsOutput, error) {
	db, region, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	all, err := objects[GetMetricStreamOutput](ctx, db, region, streamKind)
	if err != nil {
		return nil, err
	}
	start, end, next, err := page(in.NextToken, recordLimit(in.MaxResults), len(all))
	if err != nil {
		return nil, err
	}
	out := &ListMetricStreamsOutput{NextToken: next}
	for _, i := range all[start:end] {
		st := i.data
		out.Entries = append(out.Entries, MetricStreamEntry{Arn: st.Arn, Name: st.Name, CreationDate: st.CreationDate, LastUpdateDate: st.LastUpdateDate, FirehoseArn: st.FirehoseArn, State: st.State, OutputFormat: st.OutputFormat})
	}
	return out, nil
}

func (s *Service) deleteMetricStream(ctx context.Context, in *DeleteMetricStreamInput) (*DeleteMetricStreamOutput, error) {
	db, region, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	if err := deleteObjects(ctx, db, region, streamCursorKind, []string{in.Name}); err != nil {
		return nil, err
	}
	return nil, deleteTaggedObjects(ctx, db, region, streamKind, protocol.CallerFrom(ctx).Account, []string{in.Name})
}

func (s *Service) startMetricStreams(ctx context.Context, in *StartMetricStreamsInput) (*StartMetricStreamsOutput, error) {
	return nil, s.streamState(ctx, in.Names, "running")
}
func (s *Service) stopMetricStreams(ctx context.Context, in *StopMetricStreamsInput) (*StopMetricStreamsOutput, error) {
	return nil, s.streamState(ctx, in.Names, "stopped")
}
func (s *Service) streamState(ctx context.Context, names []string, state string) error {
	db, region, err := s.database(ctx)
	if err != nil {
		return err
	}
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := protocol.TimePtr(s.now())
	for _, name := range names {
		st, found, err := getObject[GetMetricStreamOutput](ctx, tx, region, streamKind, name)
		if err != nil {
			return err
		}
		if !found {
			return protocol.Errorf(404, "ResourceNotFoundException", "Metric stream %s does not exist.", name)
		}
		if strings.EqualFold(st.State, state) {
			continue
		}
		st.State, st.LastUpdateDate = state, now
		if err := putObject(ctx, tx, region, streamKind, name, st); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Service) putInsightRule(ctx context.Context, in *PutInsightRuleInput) (*PutInsightRuleOutput, error) {
	db, region, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := parseInsightDefinition(in.RuleDefinition); err != nil {
		return nil, err
	}
	if in.RuleName == "" || len(in.RuleName) > 128 || in.RuleState != "" && !slices.Contains([]string{"ENABLED", "DISABLED"}, in.RuleState) {
		return nil, protocol.Invalid("Invalid RuleName or RuleDefinition.")
	}
	s.alarmMu.Lock()
	defer s.alarmMu.Unlock()
	old, found, err := getObject[InsightRule](ctx, db, region, ruleKind, in.RuleName)
	if err != nil {
		return nil, err
	}
	state := in.RuleState
	if state == "" {
		state = "ENABLED"
		if found {
			state = old.State
		}
	}
	item := InsightRule{Name: in.RuleName, State: state, Definition: in.RuleDefinition, Schema: "CloudWatchLogRule", ManagedRule: ptr(false), ApplyOnTransformedLogs: in.ApplyOnTransformedLogs}
	arn := awslocal.MakeARN("cloudwatch", region, protocol.CallerFrom(ctx).Account, "insight-rule/"+in.RuleName)
	return nil, putTaggedObject(ctx, db, region, ruleKind, in.RuleName, arn, item, in.Tags)
}

func (s *Service) describeInsightRules(ctx context.Context, in *DescribeInsightRulesInput) (*DescribeInsightRulesOutput, error) {
	db, region, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	all, err := objects[InsightRule](ctx, db, region, ruleKind)
	if err != nil {
		return nil, err
	}
	start, end, next, err := page(in.NextToken, recordLimit(in.MaxResults), len(all))
	if err != nil {
		return nil, err
	}
	out := &DescribeInsightRulesOutput{NextToken: next}
	for _, a := range all[start:end] {
		out.InsightRules = append(out.InsightRules, a.data)
	}
	return out, nil
}

func (s *Service) deleteInsightRules(ctx context.Context, in *DeleteInsightRulesInput) (*DeleteInsightRulesOutput, error) {
	f, err := s.updateRules(ctx, in.RuleNames, "")
	return &DeleteInsightRulesOutput{Failures: f}, err
}
func (s *Service) enableInsightRules(ctx context.Context, in *EnableInsightRulesInput) (*EnableInsightRulesOutput, error) {
	f, err := s.updateRules(ctx, in.RuleNames, "ENABLED")
	return &EnableInsightRulesOutput{Failures: f}, err
}
func (s *Service) disableInsightRules(ctx context.Context, in *DisableInsightRulesInput) (*DisableInsightRulesOutput, error) {
	f, err := s.updateRules(ctx, in.RuleNames, "DISABLED")
	return &DisableInsightRulesOutput{Failures: f}, err
}
func (s *Service) updateRules(ctx context.Context, names []string, state string) ([]PartialFailure, error) {
	db, region, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	s.alarmMu.Lock()
	defer s.alarmMu.Unlock()
	var failures []PartialFailure
	for _, name := range names {
		st, found, err := getObject[InsightRule](ctx, db, region, ruleKind, name)
		if err != nil {
			return nil, err
		}
		if !found {
			failures = append(failures, PartialFailure{FailureResource: name, ExceptionType: "ResourceNotFound", FailureCode: "ResourceNotFound", FailureDescription: "Insight rule does not exist."})
			continue
		}
		if state == "" {
			err = deleteTaggedObjects(ctx, db, region, ruleKind, protocol.CallerFrom(ctx).Account, []string{name})
		} else {
			st.State = state
			err = putObject(ctx, db, region, ruleKind, name, st)
		}
		if err != nil {
			return nil, err
		}
	}
	return failures, nil
}

func (s *Service) listTagsForResource(ctx context.Context, in *ListTagsForResourceInput) (*ListTagsForResourceOutput, error) {
	tags, err := s.resourceTags(ctx, in.ResourceARN, nil)
	return &ListTagsForResourceOutput{Tags: tags}, err
}
func (s *Service) tagResource(ctx context.Context, in *TagResourceInput) (*TagResourceOutput, error) {
	_, err := s.resourceTags(ctx, in.ResourceARN, func(tags []Tag) []Tag {
		for _, t := range in.Tags {
			i := slices.IndexFunc(tags, func(old Tag) bool { return old.Key == t.Key })
			if i < 0 {
				tags = append(tags, t)
			} else {
				tags[i] = t
			}
		}
		return tags
	})
	return nil, err
}
func (s *Service) untagResource(ctx context.Context, in *UntagResourceInput) (*UntagResourceOutput, error) {
	_, err := s.resourceTags(ctx, in.ResourceARN, func(tags []Tag) []Tag {
		return slices.DeleteFunc(tags, func(t Tag) bool { return slices.Contains(in.TagKeys, t.Key) })
	})
	return nil, err
}

func (s *Service) resourceTags(ctx context.Context, raw string, update func([]Tag) []Tag) ([]Tag, error) {
	arn, err := awslocal.ParseARN(raw)
	c := protocol.CallerFrom(ctx)
	if err != nil || arn.Service != "cloudwatch" || arn.Account != c.Account || arn.Region != "" && arn.Region != c.Region {
		return nil, protocol.Invalid("Invalid ResourceARN.")
	}
	db, _, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	s.alarmMu.Lock()
	defer s.alarmMu.Unlock()
	if name, ok := strings.CutPrefix(arn.Resource, "alarm:"); ok {
		a, found, err := getObject[alarmRecord](ctx, db, arn.Region, alarmKind, name)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, protocol.Errorf(404, "ResourceNotFound", "Alarm %s does not exist.", name)
		}
		if update == nil {
			return a.Tags, nil
		}
		a.Tags = update(a.Tags)
		if err := validateTags(a.Tags); err != nil {
			return nil, err
		}
		return a.Tags, putObject(ctx, db, arn.Region, alarmKind, name, a)
	}
	kind, name, ok := strings.Cut(arn.Resource, "/")
	if !ok || !slices.Contains([]string{dashboardKind, streamKind, ruleKind}, kind) {
		return nil, protocol.Invalid("Invalid ResourceARN.")
	}
	_, found, err := getObject[json.RawMessage](ctx, db, arn.Region, kind, name)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, protocol.Errorf(404, "ResourceNotFound", "Resource %s does not exist.", raw)
	}
	tags, _, err := getObject[[]Tag](ctx, db, arn.Region, tagKind, raw)
	if err != nil || update == nil {
		return tags, err
	}
	tags = update(tags)
	if err := validateTags(tags); err != nil {
		return nil, err
	}
	return tags, putObject(ctx, db, arn.Region, tagKind, raw, tags)
}

func validateTags(tags []Tag) error {
	if len(tags) > 50 {
		return protocol.Invalid("A resource can have at most 50 tags.")
	}
	for _, t := range tags {
		if t.Key == "" || len(t.Key) > 128 || len(t.Value) > 256 || strings.HasPrefix(strings.ToLower(t.Key), "aws:") {
			return protocol.Invalid("Invalid tag key or value.")
		}
	}
	return nil
}

func putTaggedObject(ctx context.Context, db *sql.DB, region, kind, name, arn string, item any, tags []Tag) error {
	_, found, err := getObject[json.RawMessage](ctx, db, region, kind, name)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := putObject(ctx, tx, region, kind, name, item); err != nil {
		return err
	}
	if !found && len(tags) > 0 {
		if err := validateTags(tags); err != nil {
			return err
		}
		if err := putObject(ctx, tx, region, tagKind, arn, tags); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func deleteTaggedObjects(ctx context.Context, db *sql.DB, region, kind, account string, names []string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, name := range names {
		arn := awslocal.MakeARN("cloudwatch", region, account, kind+"/"+name)
		_, err := tx.ExecContext(ctx, `DELETE FROM cw_objects WHERE region=? AND ((kind=? AND name=?) OR (kind=? AND name=?))`,
			region, kind, name, tagKind, arn)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}
