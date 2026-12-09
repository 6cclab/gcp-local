package logs

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

func (s *Service) SetMetricSink(sink awslocal.MetricSink) { s.metricSink = sink }

// filterMetrics makes the datapoints for accepted events and remembers which
// filters need a default when the ingestion minute ends.
func filterMetrics(ctx context.Context, tx *sql.Tx, region, group string, filters []row[metricFilterRec], events []inputEvent, now time.Time) ([]awslocal.Metric, error) {
	var metrics []awslocal.Metric
	minute := now.Truncate(time.Minute).UnixMilli()
	for _, f := range filters {
		pattern, err := ParsePattern(f.V.Pattern)
		if err != nil {
			continue
		}
		for _, tr := range f.V.Transformations {
			matched := false
			for _, event := range events {
				if !pattern.Match(event.Message) {
					continue
				}
				matched = true
				if metric, ok := transformMetric(tr, event); ok {
					metrics = append(metrics, metric)
				}
			}
			if tr.DefaultValue == nil || len(tr.Dimensions) > 0 {
				continue
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO logs_metric_minutes VALUES (?,?,?,?,?,?,?,?,?)
				ON CONFLICT DO UPDATE SET matched=MAX(matched, excluded.matched), value=excluded.value`,
				region, group, f.Name, tr.MetricNamespace, tr.MetricName, tr.Unit, minute, *tr.DefaultValue, matched)
			if err != nil {
				return nil, err
			}
		}
	}
	return metrics, nil
}

func transformMetric(tr metricTransformation, e inputEvent) (awslocal.Metric, bool) {
	m := awslocal.Metric{Namespace: tr.MetricNamespace, Name: tr.MetricName, Unit: tr.Unit, Timestamp: time.UnixMilli(e.Timestamp)}
	var root any
	if strings.HasPrefix(tr.MetricValue, "$") || len(tr.Dimensions) > 0 {
		if json.Unmarshal([]byte(e.Message), &root) != nil {
			return m, false
		}
	}
	raw := tr.MetricValue
	if strings.HasPrefix(raw, "$") {
		raw, _ = metricField(root, raw)
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return m, false
	}
	m.Value = v
	if len(tr.Dimensions) > 0 {
		m.Dimensions = make(map[string]string, len(tr.Dimensions))
		for k, selector := range tr.Dimensions {
			v, ok := metricField(root, selector)
			if !ok {
				return m, false
			}
			m.Dimensions[k] = v
		}
	}
	return m, true
}

func (s *Service) flushMetricDefaults(ctx context.Context, db *sql.DB, account string, now time.Time) error {
	cutoff := now.Truncate(time.Minute).UnixMilli()
	rows, err := db.QueryContext(ctx, `SELECT rowid, region, namespace, name, unit, minute, value FROM logs_metric_minutes
		WHERE minute < ? AND matched = 0 ORDER BY minute`, cutoff)
	if err != nil {
		return err
	}
	type batch struct {
		ids     []int64
		metrics []awslocal.Metric
	}
	byRegion := map[string]*batch{}
	for rows.Next() {
		var region string
		var id, minute int64
		var metric awslocal.Metric
		if err := rows.Scan(&id, &region, &metric.Namespace, &metric.Name, &metric.Unit, &minute, &metric.Value); err != nil {
			rows.Close()
			return err
		}
		metric.Timestamp = time.UnixMilli(minute)
		if byRegion[region] == nil {
			byRegion[region] = &batch{}
		}
		b := byRegion[region]
		b.ids = append(b.ids, id)
		b.metrics = append(b.metrics, metric)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for region, b := range byRegion {
		if err := s.metricSink.EmitMetrics(ctx, account, region, b.metrics...); err != nil {
			return err
		}
		ids, err := json.Marshal(b.ids)
		if err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM logs_metric_minutes WHERE rowid IN (SELECT value FROM json_each(?))`, string(ids)); err != nil {
			return err
		}
	}
	_, err = db.ExecContext(ctx, `DELETE FROM logs_metric_minutes WHERE minute < ? AND matched <> 0`, cutoff)
	return err
}

func metricField(root any, selector string) (string, bool) {
	if !strings.HasPrefix(selector, "$") {
		return "", false
	}
	path, err := parseSelector(selector)
	if err != nil {
		return "", false
	}
	fields := resolve(root, path)
	if len(fields) != 1 {
		return "", false
	}
	switch v := fields[0].(type) {
	case string:
		return v, v != ""
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	case bool:
		return strconv.FormatBool(v), true
	default:
		return "", false
	}
}
