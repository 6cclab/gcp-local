package cloudwatch

import (
	"context"
	"database/sql"
	"go/ast"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const trainingWindow = 14 * 24 * time.Hour
const trainingMinimum = 5

type moments struct {
	n        int
	mean, m2 float64
}

func (m *moments) add(v float64) {
	m.n++
	delta := v - m.mean
	m.mean += delta / float64(m.n)
	m.m2 += delta * (v - m.mean)
}

func (m *moments) remove(v float64) {
	if m.n <= 1 {
		*m = moments{}
		return
	}
	m.n--
	delta := v - m.mean
	m.mean -= delta / float64(m.n)
	m.m2 -= delta * (v - m.mean)
}

func trainingExcluded(t time.Time, config *AnomalyDetectorConfiguration) bool {
	return config != nil && slices.ContainsFunc(config.ExcludedTimeRanges, func(r Range) bool {
		return r.StartTime != nil && r.EndTime != nil && !t.Before(r.StartTime.Time) && t.Before(r.EndTime.Time)
	})
}

// anomalyBands predicts each point from earlier observations only. An hourly
// profile is used when that hour has enough observations, with a global fallback.
func anomalyBands(history, observed series, deviations float64, config *AnomalyDetectorConfiguration) (lower, upper series) {
	lower, upper = series{}, series{}
	var total moments
	var hourly [24]moments
	zone := time.UTC
	if config != nil && config.MetricTimezone != "" {
		if z, err := time.LoadLocation(config.MetricTimezone); err == nil {
			zone = z
		}
	}
	times := sortedTimes(history)
	start, end := 0, 0
	update := func(ts int64, remove bool) {
		t := time.UnixMilli(ts)
		v := history[ts]
		if math.IsNaN(v) || math.IsInf(v, 0) || trainingExcluded(t, config) {
			return
		}
		m := &hourly[t.In(zone).Hour()]
		if remove {
			total.remove(v)
			m.remove(v)
		} else {
			total.add(v)
			m.add(v)
		}
	}
	for _, ts := range sortedTimes(observed) {
		for end < len(times) && times[end] < ts {
			update(times[end], false)
			end++
		}
		for start < end && times[start] < ts-trainingWindow.Milliseconds() {
			update(times[start], true)
			start++
		}
		if total.n < trainingMinimum {
			continue
		}
		m := hourly[time.UnixMilli(ts).In(zone).Hour()]
		if m.n < trainingMinimum {
			m = total
		}
		width := deviations * math.Sqrt(max(0, m.m2/float64(m.n)))
		lower[ts], upper[ts] = m.mean-width, m.mean+width
	}
	return lower, upper
}

func queryDependencies(queries map[string]metricQuery, id string) []MetricDataQuery {
	seen := map[string]bool{}
	var inputs []MetricDataQuery
	var visit func(string)
	visit = func(id string) {
		q, ok := queries[id]
		if !ok || seen[id] {
			return
		}
		seen[id] = true
		inputs = append(inputs, q.query)
		if q.statement == nil {
			return
		}
		ast.Inspect(q.statement, func(n ast.Node) bool {
			if ref, ok := n.(*ast.Ident); ok {
				visit(ref.Name)
			}
			if call, ok := n.(*ast.CallExpr); ok && call.Fun.(*ast.Ident).Name == "METRICS" {
				for key, input := range queries {
					if input.query.MetricStat != nil {
						visit(key)
					}
				}
			}
			return true
		})
	}
	visit(id)
	if len(inputs) > 1 {
		slices.SortFunc(inputs[1:], func(a, b MetricDataQuery) int { return strings.Compare(a.Id, b.Id) })
	}
	return inputs
}

func detectorQueryID(inputs []MetricDataQuery) string {
	queries := append([]MetricDataQuery(nil), inputs...)
	for i := range queries {
		queries[i].Label = ""
		queries[i].ReturnData = nil
		if m := queries[i].MetricStat; m != nil {
			stat, metric := *m, *m.Metric
			metric.Dimensions = append([]Dimension(nil), metric.Dimensions...)
			slices.SortFunc(metric.Dimensions, func(a, b Dimension) int { return strings.Compare(a.Name, b.Name) })
			stat.Metric = &metric
			queries[i].MetricStat = &stat
		}
	}
	slices.SortFunc(queries, func(a, b MetricDataQuery) int { return strings.Compare(a.Id, b.Id) })
	return detectorID("", "", "", nil, nil, &MetricMathAnomalyDetector{MetricDataQueries: queries})
}

func (s *Service) bandQuery(ctx context.Context, db *sql.DB, region string, queries map[string]metricQuery, id string, line series, deviations float64, start, end time.Time) (operand, error) {
	inputs := queryDependencies(queries, id)
	if len(inputs) == 0 {
		return operand{}, protocol.Invalid("Invalid anomaly detection metric %s.", id)
	}
	detectors, err := objects[AnomalyDetector](ctx, db, region, detectorKind)
	if err != nil {
		return operand{}, err
	}
	var config *AnomalyDetectorConfiguration
	mathID := detectorQueryID(inputs)
	for _, item := range detectors {
		d := item.data
		if d.MetricMathAnomalyDetector != nil {
			if detectorQueryID(d.MetricMathAnomalyDetector.MetricDataQueries) == mathID {
				config = d.Configuration
				break
			}
			continue
		}
		if m := inputs[0].MetricStat; m != nil {
			ns, name, stat, dims, account := d.Namespace, d.MetricName, d.Stat, d.Dimensions, ""
			if sm := d.SingleMetricAnomalyDetector; sm != nil {
				ns, name, stat, dims, account = sm.Namespace, sm.MetricName, sm.Stat, sm.Dimensions, sm.AccountId
			}
			if ns == m.Metric.Namespace && name == m.Metric.MetricName && stat == m.Stat && dimsKey(dims) == dimsKey(m.Metric.Dimensions) && (account == "" || account == inputs[0].AccountId || account == protocol.CallerFrom(ctx).Account) {
				config = d.Configuration
				break
			}
		}
	}
	from := maxTime(start.Add(-trainingWindow), s.now().Add(-retention))
	history, err := s.runMetricQueries(ctx, db, region, inputs, from, end, false)
	if err != nil {
		return operand{}, err
	}
	lower, upper := anomalyBands(history[id].line, line, deviations, config)
	return operand{lines: []series{lower, upper}, bandSource: id}, nil
}

func (s *Service) detectorTrained(ctx context.Context, db *sql.DB, region string, d AnomalyDetector) (bool, error) {
	end := s.now().Truncate(time.Minute)
	start := end.Add(-trainingWindow)
	var line series
	var err error
	if d.MetricMathAnomalyDetector != nil {
		queries := d.MetricMathAnomalyDetector.MetricDataQueries
		vals, e := s.runMetricQueries(ctx, db, region, queries, start, end, false)
		if e != nil {
			return false, e
		}
		for _, q := range queries {
			if q.ReturnData == nil || *q.ReturnData {
				line = vals[q.Id].line
				break
			}
		}
	} else {
		ns, name, stat, dims := d.Namespace, d.MetricName, d.Stat, d.Dimensions
		if m := d.SingleMetricAnomalyDetector; m != nil {
			ns, name, stat, dims = m.Namespace, m.MetricName, m.Stat, m.Dimensions
		}
		line, _, err = statLine(ctx, db, region, Metric{Namespace: ns, MetricName: name, Dimensions: dims}, "", stat, 60, start, end, start)
	}
	count := 0
	for ts, v := range line {
		if !math.IsNaN(v) && !math.IsInf(v, 0) && !trainingExcluded(time.UnixMilli(ts), d.Configuration) {
			count++
		}
	}
	return count >= trainingMinimum, err
}
