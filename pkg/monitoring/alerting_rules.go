package monitoring

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/genproto/googleapis/api/metric"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The rules alert policies are judged by, as pure functions: the loop in
// alerting.go reads the series and applies them.

// sample is one aligned point.
type sample struct {
	At    time.Time
	Value float64
}

// verdict is what a condition says about one series at one moment.
type verdict int

const (
	noData   verdict = iota // the series has no point in the window
	pending                 // some of the window's points are missing: no change
	healthy                 // a point in the window doesn't violate the condition
	violated                // every point in the window violates it
)

// defaultPeriod aligns a condition that names no aligner.
const defaultPeriod = time.Minute

// compareValue applies a condition's comparison: the series' value on the
// left, the threshold on the right.
func compareValue(c monitoringpb.ComparisonType, v, threshold float64) bool {
	switch c {
	case monitoringpb.ComparisonType_COMPARISON_GT:
		return v > threshold
	case monitoringpb.ComparisonType_COMPARISON_GE:
		return v >= threshold
	case monitoringpb.ComparisonType_COMPARISON_LT:
		return v < threshold
	case monitoringpb.ComparisonType_COMPARISON_LE:
		return v <= threshold
	case monitoringpb.ComparisonType_COMPARISON_EQ:
		return v == threshold
	case monitoringpb.ComparisonType_COMPARISON_NE:
		return v != threshold
	}
	return false
}

func comparisonWord(c monitoringpb.ComparisonType) string {
	switch c {
	case monitoringpb.ComparisonType_COMPARISON_GT:
		return "above"
	case monitoringpb.ComparisonType_COMPARISON_GE:
		return "at or above"
	case monitoringpb.ComparisonType_COMPARISON_LT:
		return "below"
	case monitoringpb.ComparisonType_COMPARISON_LE:
		return "at or below"
	case monitoringpb.ComparisonType_COMPARISON_EQ:
		return "equal to"
	}
	return "different from"
}

// windowPoints is how many aligned points a condition's duration spans: a
// duration of 0 judges the latest point, one of 5 minutes at a 1 minute
// period judges 5.
func windowPoints(duration, period time.Duration) int {
	if period <= 0 || duration <= 0 {
		return 1
	}
	return int(math.Ceil(float64(duration) / float64(period)))
}

// judge decides whether a series violates a condition at now: its newest
// `need` aligned points (at now, now-period, and so on) must all violate it.
// A window with missing points can't be judged, unless the condition says
// what missing data means.
func judge(pts []sample, now time.Time, period time.Duration, need int, bad func(float64) bool, missing monitoringpb.AlertPolicy_Condition_EvaluationMissingData) verdict {
	byTime := map[int64]float64{}
	for _, p := range pts {
		byTime[p.At.UnixNano()] = p.Value
	}
	present, bads := 0, 0
	for i := 0; i < need; i++ {
		if v, ok := byTime[now.Add(-time.Duration(i)*period).UnixNano()]; ok {
			present++
			if bad(v) {
				bads++
			}
		}
	}
	gaps := need - present
	switch {
	case present == 0:
		switch missing {
		case monitoringpb.AlertPolicy_Condition_EVALUATION_MISSING_DATA_ACTIVE:
			return violated
		case monitoringpb.AlertPolicy_Condition_EVALUATION_MISSING_DATA_INACTIVE:
			return healthy
		}
		return noData
	case bads < present:
		return healthy
	case gaps == 0:
		return violated
	}
	switch missing {
	case monitoringpb.AlertPolicy_Condition_EVALUATION_MISSING_DATA_ACTIVE:
		return violated
	case monitoringpb.AlertPolicy_Condition_EVALUATION_MISSING_DATA_INACTIVE:
		return healthy
	}
	return pending
}

// triggered applies a condition's trigger to the number of series that
// violate it, out of the series that have data. The default is any one.
func triggered(bad, total int, t *monitoringpb.AlertPolicy_Condition_Trigger) bool {
	if bad == 0 {
		return false
	}
	switch x := t.GetType().(type) {
	case *monitoringpb.AlertPolicy_Condition_Trigger_Count:
		return bad >= int(x.Count)
	case *monitoringpb.AlertPolicy_Condition_Trigger_Percent:
		return total > 0 && 100*float64(bad)/float64(total) >= x.Percent
	}
	return true
}

// labelKey identifies a series by its labels alone, so a numerator and its
// denominator, which are different metrics, pair up.
func labelKey(ts *monitoringpb.TimeSeries) string {
	var parts []string
	for _, k := range sortedKeys(ts.GetMetric().GetLabels()) {
		parts = append(parts, "metric."+k+"="+ts.Metric.Labels[k])
	}
	for _, k := range sortedKeys(ts.GetResource().GetLabels()) {
		parts = append(parts, "resource."+k+"="+ts.Resource.Labels[k])
	}
	return strings.Join(parts, ",")
}

// divide is the ratio of two aligned series, point by point where both have
// one and the denominator isn't zero.
func divide(num, den *monitoringpb.TimeSeries) *monitoringpb.TimeSeries {
	dens := map[int64]float64{}
	for _, p := range den.Points {
		if v, ok := numeric(p.Value); ok {
			dens[p.Interval.EndTime.AsTime().UnixNano()] = v
		}
	}
	out := &monitoringpb.TimeSeries{Metric: num.Metric, Resource: num.Resource, MetricKind: metric.MetricDescriptor_GAUGE, ValueType: metric.MetricDescriptor_DOUBLE}
	for _, p := range num.Points {
		n, ok := numeric(p.Value)
		d, found := dens[p.Interval.EndTime.AsTime().UnixNano()]
		if !ok || !found || d == 0 {
			continue
		}
		out.Points = append(out.Points, &monitoringpb.Point{
			Interval: &monitoringpb.TimeInterval{EndTime: timestamppb.New(p.Interval.EndTime.AsTime())}, Value: doubleValue(n / d)})
	}
	return out
}

// toSamples reads a series' numeric points.
func toSamples(ts *monitoringpb.TimeSeries) []sample {
	var out []sample
	for _, p := range ts.Points {
		if v, ok := numeric(p.Value); ok {
			out = append(out, sample{p.Interval.EndTime.AsTime(), v})
		}
	}
	return out
}

// conditionAggregations are the aggregations a condition is read with: its
// own, or a one-minute carry-forward of the latest point when it names no
// aligner (alert policies judge aligned points).
func conditionAggregations(aggs []*monitoringpb.Aggregation) ([]*monitoringpb.Aggregation, time.Duration) {
	if len(aggs) == 0 || aggs[0].PerSeriesAligner == monitoringpb.Aggregation_ALIGN_NONE {
		return []*monitoringpb.Aggregation{{PerSeriesAligner: monitoringpb.Aggregation_ALIGN_NEXT_OLDER, AlignmentPeriod: durationpb.New(defaultPeriod)}}, defaultPeriod
	}
	return aggs, aggs[0].AlignmentPeriod.AsDuration()
}

// autoCloseAfter is how long an incident stays open without data: the
// policy's auto_close, or Cloud Monitoring's seven days.
func autoCloseAfter(p *monitoringpb.AlertPolicy) time.Duration {
	if d := p.GetAlertStrategy().GetAutoClose().AsDuration(); d > 0 {
		return d
	}
	return 7 * 24 * time.Hour
}

// notifyOn says whether a notification is wanted when an incident opens or
// closes. Without notification_prompts, both are; a log match incident is
// only ever announced when it opens.
func notifyOn(p *monitoringpb.AlertPolicy, closing, logMatch bool) bool {
	if logMatch {
		return !closing
	}
	prompts := p.GetAlertStrategy().GetNotificationPrompts()
	if len(prompts) == 0 {
		return true
	}
	want := monitoringpb.AlertPolicy_AlertStrategy_OPENED
	if closing {
		want = monitoringpb.AlertPolicy_AlertStrategy_CLOSED
	}
	for _, x := range prompts {
		if x == want {
			return true
		}
	}
	return false
}

// rateLimited is whether a repeat notification for a log match incident
// must wait: one is sent at most once per period.
func rateLimited(last, now time.Time, period time.Duration) bool {
	return !last.IsZero() && now.Sub(last) < period
}

// describe summarises why a threshold condition is violated.
func describe(display string, ts *monitoringpb.TimeSeries, cmp monitoringpb.ComparisonType, threshold, value float64) string {
	return fmt.Sprintf("%s is %s the threshold of %s with a value of %s. (%s)", display, comparisonWord(cmp),
		num(threshold), num(value), seriesLabel(ts))
}

func num(v float64) string { return fmt.Sprintf("%.3g", v) }

// seriesLabel names a series: its metric type and resource, with labels.
func seriesLabel(ts *monitoringpb.TimeSeries) string {
	var parts []string
	if t := ts.GetMetric().GetType(); t != "" {
		parts = append(parts, t)
	}
	var labels []string
	for _, k := range sortedKeys(ts.GetResource().GetLabels()) {
		if k != "project_id" {
			labels = append(labels, k+"="+ts.Resource.Labels[k])
		}
	}
	for _, k := range sortedKeys(ts.GetMetric().GetLabels()) {
		labels = append(labels, k+"="+ts.Metric.Labels[k])
	}
	sort.Strings(labels)
	if len(labels) > 0 {
		parts = append(parts, strings.Join(labels, " "))
	}
	return strings.Join(parts, " ")
}
