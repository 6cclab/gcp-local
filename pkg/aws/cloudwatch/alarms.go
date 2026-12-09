package cloudwatch

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const alarmKind = "alarm"

type alarmRecord struct {
	Metric                *MetricAlarm
	Composite             *CompositeAlarm
	Tags                  []Tag
	Suppression           suppression
	Pending               *alarmDelivery `json:",omitempty"`
	SuppressionTransition bool           `json:",omitempty"`
	LastAlarmExit         *protocol.Time `json:",omitempty"`
}

func (a alarmRecord) fields() *MetricAlarm {
	if a.Metric != nil {
		return a.Metric
	}
	c := a.Composite
	return &MetricAlarm{
		AlarmName: c.AlarmName, AlarmArn: c.AlarmArn, AlarmDescription: c.AlarmDescription,
		ActionsEnabled: c.ActionsEnabled, AlarmActions: c.AlarmActions, OKActions: c.OKActions, InsufficientDataActions: c.InsufficientDataActions,
		StateValue: c.StateValue, StateReason: c.StateReason, StateReasonData: c.StateReasonData,
		StateUpdatedTimestamp: c.StateUpdatedTimestamp, StateTransitionedTimestamp: c.StateTransitionedTimestamp,
	}
}

func (a alarmRecord) kind() string {
	if a.Composite != nil {
		return "CompositeAlarm"
	}
	return "MetricAlarm"
}

func copyShape[T any](v any) (out T, err error) {
	data, err := json.Marshal(v)
	if err != nil {
		return out, err
	}
	return out, json.Unmarshal(data, &out)
}

func (s *Service) putMetricAlarm(ctx context.Context, in *PutMetricAlarmInput) (*empty, error) {
	if comparisons[in.ComparisonOperator] == nil && !anomalyComparison(in.ComparisonOperator) {
		return nil, protocol.Invalid("Invalid ComparisonOperator %q.", in.ComparisonOperator)
	}
	if n, m := value(in.EvaluationPeriods), value(in.DatapointsToAlarm); n < 1 || n > 86400 || m < 0 || m > n || in.DatapointsToAlarm != nil && m == 0 {
		return nil, protocol.Invalid("Invalid EvaluationPeriods or DatapointsToAlarm.")
	}
	if !slices.Contains([]string{"", "missing", "ignore", "breaching", "notBreaching"}, in.TreatMissingData) {
		return nil, protocol.Invalid("Invalid TreatMissingData.")
	}
	if !slices.Contains([]string{"", "ignore", "evaluate"}, in.EvaluateLowSampleCountPercentile) {
		return nil, protocol.Invalid("Invalid EvaluateLowSampleCountPercentile.")
	}
	if len(in.Metrics) == 0 {
		if in.Namespace == "" || in.MetricName == "" || !validPeriod(value(in.Period)) || value(in.Period) < 10 ||
			!validDimensions(in.Dimensions) || !validUnit(in.Unit) || (in.Statistic == "") == (in.ExtendedStatistic == "") || !validStat(in.Statistic+in.ExtendedStatistic) {
			return nil, protocol.Invalid("Specify a metric, a valid period and exactly one statistic.")
		}
	} else {
		if in.MetricName != "" || in.Namespace != "" || in.Period != nil || in.Statistic != "" || in.ExtendedStatistic != "" || in.Unit != "" || len(in.Dimensions) > 0 {
			return nil, protocol.Invalid("A metric math alarm cannot also specify a single metric.")
		}
		if _, err := compileQueries(in.Metrics); err != nil {
			return nil, err
		}
		count := 0
		for _, q := range in.Metrics {
			if q.Id != in.ThresholdMetricId && (q.ReturnData == nil || *q.ReturnData) {
				count++
			}
		}
		if count != 1 {
			return nil, protocol.Invalid("Exactly one alarm metric query must return data.")
		}
	}
	period := value(in.Period)
	if len(in.Metrics) > 0 {
		period = alarmQueryPeriod(in.Metrics)
	}
	maxWindow := 24 * time.Hour
	if period >= 3600 {
		maxWindow *= 7
	}
	if period < 10 || int64(period)*int64(*in.EvaluationPeriods) > int64(maxWindow/time.Second) {
		return nil, protocol.Invalid("Period and EvaluationPeriods exceed the maximum evaluation window.")
	}
	if anomalyComparison(in.ComparisonOperator) {
		if in.ThresholdMetricId == "" || !slices.ContainsFunc(in.Metrics, func(q MetricDataQuery) bool {
			return q.Id == in.ThresholdMetricId && strings.HasPrefix(strings.TrimSpace(q.Expression), "ANOMALY_DETECTION_BAND")
		}) {
			return nil, protocol.Invalid("ThresholdMetricId is required for anomaly detection.")
		}
	} else if in.ThresholdMetricId != "" || in.Threshold == nil || !validNumber(*in.Threshold) {
		return nil, protocol.Invalid("A finite Threshold is required.")
	}
	alarm, err := copyShape[MetricAlarm](in)
	if err != nil {
		return nil, err
	}
	if alarm.TreatMissingData == "" {
		alarm.TreatMissingData = "missing"
		if alarm.Namespace == "AWS/DynamoDB" {
			alarm.TreatMissingData = "ignore"
		}
	}
	return nil, s.putAlarm(ctx, alarmRecord{Metric: &alarm, Tags: in.Tags})
}

func (s *Service) putCompositeAlarm(ctx context.Context, in *PutCompositeAlarmInput) (*empty, error) {
	r, err := parseRule(in.AlarmRule)
	if err != nil {
		return nil, protocol.Invalid("Invalid AlarmRule: %v.", err)
	}
	if in.ActionsSuppressor != "" {
		c := protocol.CallerFrom(ctx)
		suppressor := in.ActionsSuppressor
		if arn, err := awslocal.ParseARN(suppressor); err == nil {
			name, ok := strings.CutPrefix(arn.Resource, "alarm:")
			if !ok || name == "" || arn.Service != "cloudwatch" || arn.Account != c.Account || arn.Region != c.Region {
				return nil, protocol.Invalid("Invalid ActionsSuppressor ARN.")
			}
			suppressor = name
		}
		if suppressor == in.AlarmName || in.ActionsSuppressorWaitPeriod == nil || in.ActionsSuppressorExtensionPeriod == nil ||
			value(in.ActionsSuppressorWaitPeriod) < 0 || value(in.ActionsSuppressorExtensionPeriod) < 0 {
			return nil, protocol.Invalid("Specify a different ActionsSuppressor alarm and nonnegative wait and extension periods.")
		}
	}
	if r.references(in.AlarmName) {
		return nil, protocol.Invalid("An alarm cannot reference itself.")
	}
	a, err := copyShape[CompositeAlarm](in)
	if err != nil {
		return nil, err
	}
	return nil, s.putAlarm(ctx, alarmRecord{Composite: &a, Tags: in.Tags})
}

func (s *Service) putAlarm(ctx context.Context, a alarmRecord) error {
	f := a.fields()
	if len(f.AlarmName) > 255 || strings.TrimSpace(f.AlarmName) == "" || strings.ContainsAny(f.AlarmName, "\r\n\x00") {
		return protocol.Invalid("Invalid AlarmName.")
	}
	for _, actions := range [][]string{f.AlarmActions, f.OKActions, f.InsufficientDataActions} {
		if len(actions) > 5 {
			return protocol.Invalid("An alarm can have at most five actions per state.")
		}
		for _, arn := range actions {
			if _, err := awslocal.ParseARN(arn); err != nil {
				return protocol.Invalid("Invalid action ARN %s.", arn)
			}
		}
	}
	c := protocol.CallerFrom(ctx)
	db, region, err := s.database(ctx)
	if err != nil {
		return err
	}
	s.alarmMu.Lock()
	defer s.alarmMu.Unlock()
	old, found, err := getObject[alarmRecord](ctx, db, region, alarmKind, f.AlarmName)
	if err != nil {
		return err
	}
	if found && old.kind() != a.kind() {
		return protocol.Invalid("An alarm with another type already exists with this name.")
	}
	now := protocol.TimePtr(s.now())
	arn := awslocal.MakeARN("cloudwatch", region, c.Account, "alarm:"+f.AlarmName)
	if err := validateTags(a.Tags); err != nil {
		return err
	}
	if f.ActionsEnabled == nil {
		f.ActionsEnabled = ptr(true)
	}
	state, reason, data, updated, transitioned := missingState, "Unchecked: Initial alarm creation", "", now, now
	if found {
		prev := old.fields()
		state, reason, data, updated, transitioned = prev.StateValue, prev.StateReason, prev.StateReasonData, prev.StateUpdatedTimestamp, prev.StateTransitionedTimestamp
		a.Tags = old.Tags
		a.LastAlarmExit = old.LastAlarmExit
		if a.Composite != nil && a.Composite.ActionsSuppressor == old.Composite.ActionsSuppressor {
			a.Pending, a.Suppression, a.SuppressionTransition = old.Pending, old.Suppression, old.SuppressionTransition
			a.Composite.ActionsSuppressedBy = old.Composite.ActionsSuppressedBy
			a.Composite.ActionsSuppressedReason = old.Composite.ActionsSuppressedReason
		}
	}
	if m := a.Metric; m != nil {
		m.AlarmArn, m.ActionsEnabled, m.AlarmConfigurationUpdatedTimestamp = arn, f.ActionsEnabled, now
		m.StateValue, m.StateReason, m.StateReasonData, m.StateUpdatedTimestamp, m.StateTransitionedTimestamp = state, reason, data, updated, transitioned
	} else {
		m := a.Composite
		m.AlarmArn, m.ActionsEnabled, m.AlarmConfigurationUpdatedTimestamp = arn, f.ActionsEnabled, now
		m.StateValue, m.StateReason, m.StateReasonData, m.StateUpdatedTimestamp, m.StateTransitionedTimestamp = state, reason, data, updated, transitioned
	}
	summary := "Alarm created"
	if found {
		summary = "Alarm updated"
	}
	return s.saveAlarm(ctx, db, region, a, "ConfigurationUpdate", summary, a.fields())
}

func (s *Service) saveAlarm(ctx context.Context, db *sql.DB, region string, a alarmRecord, kind, summary string, details any) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := putObject(ctx, tx, region, alarmKind, a.fields().AlarmName, a); err != nil {
		return err
	}
	if err := s.history(ctx, tx, region, a, kind, summary, details); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) history(ctx context.Context, db executor, region string, a alarmRecord, kind, summary string, details any) error {
	doc, err := json.Marshal(details)
	if err != nil {
		return err
	}
	name := a.fields().AlarmName
	ts := s.now()
	data, err := json.Marshal(AlarmHistoryItem{AlarmName: name, AlarmType: a.kind(), Timestamp: protocol.TimePtr(ts), HistoryItemType: kind, HistorySummary: summary, HistoryData: string(doc)})
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO cw_history VALUES (?,?,?,?)`, region, name, ts.UnixMilli(), data)
	return err
}

func (s *Service) describeAlarms(ctx context.Context, in *DescribeAlarmsInput) (*DescribeAlarmsOutput, error) {
	db, region, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	all, err := objects[alarmRecord](ctx, db, region, alarmKind)
	if err != nil {
		return nil, err
	}
	var children *rule
	if in.ChildrenOfAlarmName != "" {
		for _, a := range all {
			if a.name == in.ChildrenOfAlarmName && a.data.Composite != nil {
				children, _ = parseRule(a.data.Composite.AlarmRule)
			}
		}
	}
	filtered := make([]alarmRecord, 0, len(all))
	for _, item := range all {
		a := item.data
		f := a.fields()
		switch {
		case in.ChildrenOfAlarmName != "":
			if !children.references(item.name) {
				continue
			}
		case in.ParentsOfAlarmName != "":
			if a.Composite == nil {
				continue
			}
			r, err := parseRule(a.Composite.AlarmRule)
			if err != nil || !r.references(in.ParentsOfAlarmName) {
				continue
			}
		default:
			types := in.AlarmTypes
			if len(types) == 0 {
				types = []string{"MetricAlarm"}
			}
			if !slices.Contains(types, a.kind()) || !strings.HasPrefix(item.name, in.AlarmNamePrefix) ||
				len(in.AlarmNames) > 0 && !slices.Contains(in.AlarmNames, item.name) || in.StateValue != "" && in.StateValue != f.StateValue {
				continue
			}
			if in.ActionPrefix != "" {
				actions := slices.Concat(f.AlarmActions, f.OKActions, f.InsufficientDataActions)
				if !slices.ContainsFunc(actions, func(v string) bool { return strings.HasPrefix(v, in.ActionPrefix) }) {
					continue
				}
			}
		}
		filtered = append(filtered, a)
	}
	start, end, next, err := page(in.NextToken, recordLimit(in.MaxRecords), len(filtered))
	if err != nil {
		return nil, err
	}
	out := &DescribeAlarmsOutput{NextToken: next}
	for _, a := range filtered[start:end] {
		if a.Metric != nil {
			out.MetricAlarms = append(out.MetricAlarms, *a.Metric)
		} else {
			out.CompositeAlarms = append(out.CompositeAlarms, *a.Composite)
		}
	}
	return out, nil
}

func recordLimit(v *int32) int {
	if v == nil {
		return 100
	}
	return int(max(1, min(100, *v)))
}

func (s *Service) describeAlarmsForMetric(ctx context.Context, in *DescribeAlarmsForMetricInput) (*DescribeAlarmsForMetricOutput, error) {
	db, region, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	all, err := objects[alarmRecord](ctx, db, region, alarmKind)
	if err != nil {
		return nil, err
	}
	out := &DescribeAlarmsForMetricOutput{}
	for _, a := range all {
		m := a.data.Metric
		if m != nil && m.Namespace == in.Namespace && m.MetricName == in.MetricName && dimsKey(m.Dimensions) == dimsKey(in.Dimensions) &&
			(in.Period == nil || value(m.Period) == *in.Period) && (in.Unit == "" || in.Unit == m.Unit) &&
			(in.Statistic == "" || in.Statistic == m.Statistic) && (in.ExtendedStatistic == "" || in.ExtendedStatistic == m.ExtendedStatistic) {
			out.MetricAlarms = append(out.MetricAlarms, *m)
		}
	}
	return out, nil
}

func (s *Service) describeAlarmHistory(ctx context.Context, in *DescribeAlarmHistoryInput) (*DescribeAlarmHistoryOutput, error) {
	db, region, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	order := "DESC"
	if in.ScanBy == "TimestampAscending" {
		order = "ASC"
	}
	rows, err := db.QueryContext(ctx, `SELECT data FROM cw_history WHERE region=? AND (?='' OR name=?) ORDER BY ts `+order+`,rowid `+order, region, in.AlarmName, in.AlarmName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []AlarmHistoryItem
	for rows.Next() {
		var data []byte
		var h AlarmHistoryItem
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &h); err != nil {
			return nil, err
		}
		if in.HistoryItemType != "" && in.HistoryItemType != h.HistoryItemType ||
			in.StartDate != nil && h.Timestamp.Before(in.StartDate.Time) || in.EndDate != nil && h.Timestamp.After(in.EndDate.Time) ||
			len(in.AlarmTypes) > 0 && !slices.Contains(in.AlarmTypes, h.AlarmType) {
			continue
		}
		items = append(items, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	start, end, next, err := page(in.NextToken, recordLimit(in.MaxRecords), len(items))
	if err != nil {
		return nil, err
	}
	return &DescribeAlarmHistoryOutput{AlarmHistoryItems: items[start:end], NextToken: next}, nil
}

func (s *Service) deleteAlarms(ctx context.Context, in *DeleteAlarmsInput) (*empty, error) {
	db, region, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	s.alarmMu.Lock()
	defer s.alarmMu.Unlock()
	return nil, deleteObjects(ctx, db, region, alarmKind, in.AlarmNames)
}

func (s *Service) enableAlarmActions(ctx context.Context, in *EnableAlarmActionsInput) (*empty, error) {
	return nil, s.alarmActions(ctx, in.AlarmNames, true)
}
func (s *Service) disableAlarmActions(ctx context.Context, in *DisableAlarmActionsInput) (*empty, error) {
	return nil, s.alarmActions(ctx, in.AlarmNames, false)
}

func (s *Service) alarmActions(ctx context.Context, names []string, enabled bool) error {
	db, region, err := s.database(ctx)
	if err != nil {
		return err
	}
	s.alarmMu.Lock()
	defer s.alarmMu.Unlock()
	for _, name := range names {
		a, found, err := getObject[alarmRecord](ctx, db, region, alarmKind, name)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		if a.Metric != nil {
			a.Metric.ActionsEnabled = &enabled
		} else {
			a.Composite.ActionsEnabled = &enabled
		}
		if err := s.saveAlarm(ctx, db, region, a, "ConfigurationUpdate", "Alarm actions updated", map[string]bool{"actionsEnabled": enabled}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) setAlarmState(ctx context.Context, in *SetAlarmStateInput) (*empty, error) {
	if !slices.Contains([]string{alarmState, okState, missingState}, in.StateValue) || in.StateReason == "" || in.StateReasonData != "" && !json.Valid([]byte(in.StateReasonData)) {
		return nil, protocol.Invalid("Invalid StateValue, StateReason, or StateReasonData.")
	}
	db, region, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	delivery, err := s.changeAlarm(ctx, db, region, in.AlarmName, in.StateValue, in.StateReason, in.StateReasonData, nil)
	if err == nil {
		if delivery != nil && delivery.Alarm.Composite != nil {
			s.deliverComposite(ctx, db, region, in.AlarmName, delivery)
		} else {
			s.deliver(ctx, db, region, delivery)
		}
	}
	return nil, err
}

type alarmDelivery struct {
	Alarm          alarmRecord
	Old            string
	PreviousReason string
	PreviousData   string
	PreviousTime   *protocol.Time
	Actions        []string
	Repeat         bool
}

func (s *Service) changeAlarm(ctx context.Context, db *sql.DB, region, name, state, reason, data string, expected *alarmRecord) (*alarmDelivery, error) {
	s.alarmMu.Lock()
	defer s.alarmMu.Unlock()
	a, found, err := getObject[alarmRecord](ctx, db, region, alarmKind, name)
	if err != nil {
		return nil, err
	}
	if !found {
		if expected != nil {
			return nil, nil
		}
		return nil, protocol.Errorf(404, "ResourceNotFound", "Alarm %s does not exist.", name)
	}
	f := a.fields()
	if expected != nil {
		b1, _ := json.Marshal(a)
		b2, _ := json.Marshal(expected)
		if string(b1) != string(b2) {
			return nil, nil
		}
		if f.StateValue == state {
			if state != alarmState || !value(f.ActionsEnabled) {
				return nil, nil
			}
			actions := slices.DeleteFunc(slices.Clone(f.AlarmActions), func(target string) bool {
				arn, err := awslocal.ParseARN(target)
				return err != nil || arn.Service != "autoscaling" || !strings.HasPrefix(arn.Resource, "scalingPolicy:")
			})
			if len(actions) == 0 {
				return nil, nil
			}
			if a.Metric != nil {
				a.Metric.StateReasonData = data
			}
			return &alarmDelivery{Alarm: a, Actions: actions, Repeat: true}, nil
		}
	}
	now := protocol.TimePtr(s.now())
	delivery := &alarmDelivery{Alarm: a, Old: f.StateValue, PreviousReason: f.StateReason, PreviousData: f.StateReasonData, PreviousTime: f.StateUpdatedTimestamp}
	delivery.Alarm.Pending = nil
	transitioned := f.StateTransitionedTimestamp
	if state != f.StateValue {
		transitioned = now
		if f.StateValue == alarmState {
			a.LastAlarmExit = now
		}
	}
	if m := a.Metric; m != nil {
		m.StateValue, m.StateReason, m.StateReasonData, m.StateUpdatedTimestamp, m.StateTransitionedTimestamp = state, reason, data, now, transitioned
	} else {
		m := a.Composite
		m.StateValue, m.StateReason, m.StateReasonData, m.StateUpdatedTimestamp, m.StateTransitionedTimestamp = state, reason, data, now, transitioned
	}

	if delivery.Old != state && value(f.ActionsEnabled) {
		switch state {
		case alarmState:
			delivery.Actions = f.AlarmActions
		case okState:
			delivery.Actions = f.OKActions
		case missingState:
			delivery.Actions = f.InsufficientDataActions
		}
	}
	if delivery.Old != state && a.Composite != nil && a.Composite.ActionsSuppressor != "" {
		a.Pending = delivery
		a.SuppressionTransition = true
	}
	if err := s.saveAlarm(ctx, db, region, a, "StateUpdate", fmt.Sprintf("Alarm updated from %s to %s", delivery.Old, state), map[string]any{
		"oldState": map[string]string{"stateValue": delivery.Old, "stateReason": delivery.PreviousReason},
		"newState": map[string]string{"stateValue": state, "stateReason": reason, "stateReasonData": data},
	}); err != nil {
		return nil, err
	}
	return delivery, nil
}

func (s *Service) deliver(ctx context.Context, db *sql.DB, region string, d *alarmDelivery) {
	if d == nil || len(d.Actions) == 0 {
		return
	}
	a := d.Alarm
	f := a.fields()
	source, _ := awslocal.ParseARN(f.AlarmArn)
	stamp := f.StateUpdatedTimestamp.ISO()
	for _, target := range d.Actions {
		arn, _ := awslocal.ParseARN(target)
		var body any
		var action string
		switch arn.Service {
		case "autoscaling":
			if strings.HasPrefix(arn.Resource, "scalingPolicy:") {
				if !s.scalingActionDue(f.AlarmArn, target, f.StateValue, d.Repeat) {
					continue
				}
				var data struct{ RecentDatapoints []float64 }
				_ = json.Unmarshal([]byte(f.StateReasonData), &data)
				body = map[string]any{"AlarmName": f.AlarmName, "State": f.StateValue,
					"Threshold": f.Threshold, "Datapoints": data.RecentDatapoints}
			}
		case "automate":
			if arn.Account == "ec2" && a.Metric != nil {
				for _, dimension := range a.Metric.Dimensions {
					if dimension.Name == "InstanceId" {
						body = map[string]string{"InstanceId": dimension.Value}
						break
					}
				}
			}
		case "sns":
			message := map[string]any{"AlarmName": f.AlarmName, "AlarmDescription": f.AlarmDescription, "AWSAccountId": source.Account,
				"AlarmArn": f.AlarmArn, "NewStateValue": f.StateValue, "NewStateReason": f.StateReason, "StateChangeTime": stamp,
				"Region": region, "OldStateValue": d.Old, "AlarmActions": nonnull(f.AlarmActions), "OKActions": nonnull(f.OKActions),
				"InsufficientDataActions": nonnull(f.InsufficientDataActions)}
			if m := a.Metric; m != nil {
				dims := []map[string]string{}
				for _, dim := range m.Dimensions {
					dims = append(dims, map[string]string{"name": dim.Name, "value": dim.Value})
				}
				message["AlarmConfigurationUpdatedTimestamp"] = m.AlarmConfigurationUpdatedTimestamp.ISO()
				statisticType, stat := "Statistic", strings.ToUpper(m.Statistic)
				if m.ExtendedStatistic != "" {
					statisticType, stat = "ExtendedStatistic", m.ExtendedStatistic
				}
				message["Trigger"] = map[string]any{"MetricName": m.MetricName, "Namespace": m.Namespace, "StatisticType": statisticType, "Statistic": stat, "Unit": optionalString(m.Unit),
					"Dimensions": dims, "Period": m.Period, "EvaluationPeriods": m.EvaluationPeriods, "DatapointsToAlarm": datapointsToAlarm(m),
					"ComparisonOperator": m.ComparisonOperator, "Threshold": m.Threshold, "TreatMissingData": m.TreatMissingData, "EvaluateLowSampleCountPercentile": optionalString(m.EvaluateLowSampleCountPercentile)}
				if len(m.Metrics) > 0 {
					message["Trigger"] = map[string]any{"Metrics": m.Metrics, "Threshold": m.Threshold, "ComparisonOperator": m.ComparisonOperator}
				}
			} else {
				message["AlarmRule"] = a.Composite.AlarmRule
			}
			body = message
		case "ssm", "ssm-incidents":
			switch {
			case arn.Service == "ssm-incidents":
				action = "ssm-incidents:StartIncident"
			case strings.HasPrefix(arn.Resource, "opsitem:"):
				action = "ssm:CreateOpsItem"
			case strings.HasPrefix(arn.Resource, "automation-definition/"):
				action = "ssm:StartAutomationExecution"
			}
			if action != "" {
				body = map[string]string{"AlarmName": f.AlarmName, "AlarmArn": f.AlarmArn, "NewStateValue": f.StateValue, "NewStateReason": f.StateReason}
			}
		case "lambda":
			config := map[string]any{"description": f.AlarmDescription}
			if m := a.Metric; m != nil {
				metrics := m.Metrics
				if len(metrics) == 0 {
					metrics = []MetricDataQuery{{Id: "m1", MetricStat: &MetricStat{Metric: &Metric{Namespace: m.Namespace, MetricName: m.MetricName, Dimensions: m.Dimensions}, Period: m.Period, Stat: m.Statistic + m.ExtendedStatistic, Unit: m.Unit}, ReturnData: ptr(true)}}
				}
				config["metrics"] = lambdaMetricConfig(metrics)
			} else {
				config["alarmRule"] = a.Composite.AlarmRule
			}
			stamp = lambdaTime(f.StateUpdatedTimestamp)
			state := map[string]any{"value": f.StateValue, "reason": f.StateReason, "timestamp": stamp}
			if f.StateReasonData != "" {
				state["reasonData"] = f.StateReasonData
			}
			previous := map[string]string{"value": d.Old, "reason": d.PreviousReason, "timestamp": lambdaTime(d.PreviousTime)}
			if d.PreviousData != "" {
				previous["reasonData"] = d.PreviousData
			}
			body = map[string]any{"source": "aws.cloudwatch", "alarmArn": f.AlarmArn, "accountId": source.Account, "time": stamp, "region": region,
				"alarmData": map[string]any{"alarmName": f.AlarmName, "state": state, "previousState": previous, "configuration": config}}
		}
		summary := "Action stored without execution: " + target
		if body != nil && s.targets != nil {
			payload, _ := json.Marshal(body)
			message := awslocal.Message{Body: payload, Source: f.AlarmArn, Action: action}
			if arn.Service == "sns" && strings.HasSuffix(arn.Resource, ".fifo") {
				message.GroupID = fmt.Sprintf("%x", sha256.Sum256([]byte(f.AlarmArn)))
				message.DeduplicationID = fmt.Sprintf("%x", sha256.Sum256(payload))
			}
			if err := s.targets.Send(ctx, target, message); err != nil {
				summary = "Failed to execute action " + target + ": " + err.Error()
			} else {
				summary = "Successfully executed action " + target
			}
		}
		_ = s.history(ctx, db, region, a, "Action", summary, map[string]string{"actionState": f.StateValue, "notificationResource": target})
	}
}

// Auto Scaling actions repeat while an alarm stays in ALARM. Other targets
// receive state transitions only.
func (s *Service) scalingActionDue(alarm, target, state string, repeat bool) bool {
	s.scalingActionsMu.Lock()
	defer s.scalingActionsMu.Unlock()
	now := s.now()
	if s.scalingActions == nil {
		s.scalingActions = map[string]time.Time{}
	}
	for key, last := range s.scalingActions {
		if now.Sub(last) >= time.Minute {
			delete(s.scalingActions, key)
		}
	}
	key := alarm + "\x00" + target
	if repeat && !s.scalingActions[key].IsZero() {
		return false
	}
	if state == alarmState {
		s.scalingActions[key] = now
	} else {
		delete(s.scalingActions, key)
	}
	return true
}

func lambdaTime(t *protocol.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05.000-0700")
}

func optionalString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func datapointsToAlarm(m *MetricAlarm) int32 {
	if m.DatapointsToAlarm != nil {
		return *m.DatapointsToAlarm
	}
	return value(m.EvaluationPeriods)
}

func lambdaMetricConfig(metrics []MetricDataQuery) []map[string]any {
	out := make([]map[string]any, 0, len(metrics))
	for _, q := range metrics {
		entry := map[string]any{"id": q.Id, "returnData": q.ReturnData == nil || *q.ReturnData}
		if m := q.MetricStat; m != nil && m.Metric != nil {
			dims := map[string]string{}
			for _, d := range m.Metric.Dimensions {
				dims[d.Name] = d.Value
			}
			stat := map[string]any{"metric": map[string]any{"namespace": m.Metric.Namespace, "name": m.Metric.MetricName, "dimensions": dims}, "period": m.Period, "stat": m.Stat}
			if m.Unit != "" {
				stat["unit"] = m.Unit
			}
			entry["metricStat"] = stat
		} else {
			entry["expression"] = q.Expression
		}
		if q.Label != "" {
			entry["label"] = q.Label
		}
		out = append(out, entry)
	}
	return out
}

func nonnull[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}

func alarmQueryPeriod(queries []MetricDataQuery) int32 {
	var period int32
	for _, q := range queries {
		if q.MetricStat != nil {
			period = max(period, value(q.MetricStat.Period))
		}
		period = max(period, value(q.Period))
	}
	return period
}

func (s *Service) metricAlarmState(ctx context.Context, db *sql.DB, region string, m *MetricAlarm, now time.Time) (string, string, error) {
	n := int(value(m.EvaluationPeriods))
	needed := int(datapointsToAlarm(m))
	p := value(m.Period)
	if len(m.Metrics) > 0 {
		p = alarmQueryPeriod(m.Metrics)
	}
	if p <= 0 {
		return missingState, "", nil
	}
	period := time.Duration(p) * time.Second
	end := now.Truncate(period)
	if p > 60 {
		end = now.Truncate(time.Minute)
	}
	extra := 2
	if p < 60 {
		extra = 3
	}
	start := end.Add(-time.Duration(n+extra) * period)
	var line series
	var band []series
	var counts map[int64]float64
	var err error
	if len(m.Metrics) == 0 {
		line, counts, err = statLine(ctx, db, region, Metric{Namespace: m.Namespace, MetricName: m.MetricName, Dimensions: m.Dimensions}, m.Unit, m.Statistic+m.ExtendedStatistic, p, start, end, s.metricCutoff(p))
	} else {
		var result map[string]operand
		result, err = s.runQueries(ctx, db, region, m.Metrics, start, end)
		if m.ThresholdMetricId != "" {
			target := result[m.ThresholdMetricId]
			band = target.lines
			line = result[target.bandSource].line
			if err == nil && (len(band) != 2 || len(band[0]) == 0) {
				return missingState, "", nil
			}
		}
		for _, q := range m.Metrics {
			if m.ThresholdMetricId == "" && (q.ReturnData == nil || *q.ReturnData) {
				line = result[q.Id].line
				break
			}
		}
	}
	if err != nil {
		return missingState, "", err
	}
	compare := comparisons[m.ComparisonOperator]
	if compare == nil && len(band) != 2 {
		return missingState, "", nil
	}
	var recent []float64
	points := make([]alarmPoint, n+extra)
	endBucket := end.Add(-period)
	for i := range points {
		ts := endBucket.Add(-time.Duration(i) * period).UnixMilli()
		v, ok := line[ts]
		if ok && i < n && m.EvaluateLowSampleCountPercentile == "ignore" {
			if pct, isPct := percentile(m.ExtendedStatistic); isPct && pct > 0 && pct < 100 && counts[ts] < 1000/min(pct, 100-pct) {
				return m.StateValue, "", nil
			}
		}
		if ok && len(recent) < n {
			recent = append(recent, v)
		}
		if len(band) == 2 {
			low, lo := band[0][ts]
			high, hi := band[1][ts]
			lower := v < low && m.ComparisonOperator != "GreaterThanUpperThreshold"
			upper := v > high && m.ComparisonOperator != "LessThanLowerThreshold"
			points[i] = alarmPoint{ok && lo && hi, ok && lo && hi && (lower || upper)}
		} else {
			points[i] = alarmPoint{ok, ok && compare(v, value(m.Threshold))}
		}
	}
	data, _ := json.Marshal(map[string]any{"recentDatapoints": recent, "threshold": m.Threshold})
	return evaluateAlarm(points, n, needed, m.TreatMissingData, m.StateValue), string(data), nil
}

// Tick expires datapoints and evaluates alarms against the injected clock.
func (s *Service) Tick(ctx context.Context) {
	s.tickMu.Lock()
	defer s.tickMu.Unlock()
	now := s.now()
	minute := now.Truncate(time.Minute)
	sweep := minute.After(s.lastSweep)
	if sweep {
		s.lastSweep = minute
	}
	accounts, _ := awslocal.ListAccounts(s.state)
	for _, account := range accounts {
		db, err := s.dbs.For(account)
		if err != nil {
			continue
		}
		if sweep {
			_, _ = db.ExecContext(ctx, `DELETE FROM cw_samples WHERE ts<?`, now.Add(-retention).UnixMilli())
			_, _ = db.ExecContext(ctx, `DELETE FROM cw_entities WHERE ts<?`, now.Add(-retention).UnixMilli())
			_, _ = db.ExecContext(ctx, `DELETE FROM cw_history WHERE ts<?`, now.Add(-30*24*time.Hour).UnixMilli())
		}
		if sweep {
			s.tickStreams(ctx, db, account, now)
		}
		s.tickAlarms(protocol.WithCaller(ctx, protocol.Caller{Account: account}), db, now)
	}
}

func (s *Service) tickAlarms(ctx context.Context, db *sql.DB, now time.Time) {
	all, err := objects[alarmRecord](ctx, db, "", alarmKind)
	if err != nil {
		return
	}
	type key struct{ region, name string }
	byName := map[key]alarmRecord{}
	for _, item := range all {
		byName[key{item.region, item.name}] = item.data
	}
	states := map[key]string{}
	active := map[key]bool{}
	deliveries := map[key]*alarmDelivery{}
	var visit func(key) string
	visit = func(k key) string {
		if state, ok := states[k]; ok {
			return state
		}
		a, ok := byName[k]
		if !ok || active[k] {
			return ""
		}
		active[k] = true
		defer delete(active, k)
		state := a.fields().StateValue
		data := ""
		reason := "Threshold Crossed: alarm evaluation returned "
		if a.Metric != nil {
			next, detail, err := s.metricAlarmState(ctx, db, k.region, a.Metric, now)
			if err == nil {
				state, data = next, detail
			}
		} else if r, err := parseRule(a.Composite.AlarmRule); err == nil {
			if r.eval(func(name string) string { return visit(key{k.region, name}) }) {
				state = alarmState
			} else {
				state = okState
			}
			reason = "Alarm rule evaluated to "
		}
		d, err := s.changeAlarm(ctx, db, k.region, k.name, state, reason+state+".", data, &a)
		if err == nil && d != nil {
			deliveries[k] = d
		}
		states[k] = state
		return state
	}
	for _, item := range all {
		visit(key{item.region, item.name})
	}
	for _, item := range all {
		d := deliveries[key{item.region, item.name}]
		if item.data.Composite != nil {
			s.deliverComposite(ctx, db, item.region, item.name, d)
		} else {
			s.deliver(ctx, db, item.region, d)
		}
	}
}
