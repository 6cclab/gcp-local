package monitoring

// Cloud Monitoring's rules for metrics and time series, as pure functions:
// names, which metrics can be written, series identity, and aligning and
// reducing points.

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/genproto/googleapis/api/distribution"
	"google.golang.org/genproto/googleapis/api/metric"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// parseProject reads projects/P (Cloud Monitoring also takes the
// project's number there; gcp-local keeps projects by ID).
func parseProject(name string) (string, error) {
	p := strings.Split(name, "/")
	if len(p) != 2 || p[0] != "projects" || gcplocal.ValidateProjectID(p[1]) != nil {
		if len(p) == 2 && (p[0] == "folders" || p[0] == "organizations") {
			return "", status.Errorf(codes.Unimplemented, "gcp-local monitors projects; %s aren't emulated.", p[0])
		}
		return "", status.Errorf(codes.InvalidArgument, "Invalid name %q: use projects/PROJECT_ID.", name)
	}
	return p[1], nil
}

// parseChild reads projects/P/KIND/ID.
func parseChild(name, kind string) (project, id string, err error) {
	i := strings.Index(name, "/"+kind+"/")
	if i < 0 || i+len(kind)+2 >= len(name) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid name %q: use projects/PROJECT_ID/%s/ID.", name, kind)
	}
	project, err = parseProject(name[:i])
	return project, name[i+len(kind)+2:], err
}

// Metric type prefixes clients can write to.
var writablePrefixes = []string{"custom.googleapis.com/", "workload.googleapis.com/", "external.googleapis.com/", "prometheus.googleapis.com/"}

func writable(metricType string) bool {
	for _, p := range writablePrefixes {
		if strings.HasPrefix(metricType, p) && len(metricType) > len(p) {
			return true
		}
	}
	return false
}

// logMetricPrefix is the type prefix of log-based metrics.
const logMetricPrefix = "logging.googleapis.com/user/"

// samplingPeriod is the shortest time between two points of a series.
const samplingPeriod = 5 * time.Second

// seriesKey identifies a time series: its metric type and labels, and its
// monitored resource's type and labels.
func seriesKey(m *metric.Metric, r *monitoredres.MonitoredResource) string {
	var b strings.Builder
	b.WriteString(m.GetType())
	for _, k := range sortedKeys(m.GetLabels()) {
		fmt.Fprintf(&b, "\x00m:%s=%s", k, m.Labels[k])
	}
	b.WriteString("\x00r:" + r.GetType())
	for _, k := range sortedKeys(r.GetLabels()) {
		fmt.Fprintf(&b, "\x00r:%s=%s", k, r.Labels[k])
	}
	return b.String()
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// seriesMap is a series as a filter sees it: metric.type, metric.label(s).K,
// resource.type, resource.label(s).K and project.
func seriesMap(project string, ts *monitoringpb.TimeSeries) map[string]any {
	labels := func(m map[string]string) map[string]any {
		out := map[string]any{}
		for k, v := range m {
			out[k] = v
		}
		return out
	}
	ml, rl := labels(ts.GetMetric().GetLabels()), labels(ts.GetResource().GetLabels())
	return map[string]any{
		"metric":   map[string]any{"type": ts.GetMetric().GetType(), "labels": ml, "label": ml},
		"resource": map[string]any{"type": ts.GetResource().GetType(), "labels": rl, "label": rl},
		"project":  project,
	}
}

// checkPoint applies Cloud Monitoring's rules to a written point: exactly
// one, of the metric's value type, with an interval fitting its kind,
// after the series' last point and at least samplingPeriod later.
func checkPoint(ts *monitoringpb.TimeSeries, d *metric.MetricDescriptor, lastEnd time.Time) error {
	if len(ts.Points) != 1 {
		return status.Errorf(codes.InvalidArgument, "Each time series must have exactly one point; %s has %d.", ts.GetMetric().GetType(), len(ts.Points))
	}
	p := ts.Points[0]
	end := p.GetInterval().GetEndTime()
	if end == nil || !end.IsValid() {
		return status.Error(codes.InvalidArgument, "A point needs interval.end_time.")
	}
	start := p.GetInterval().GetStartTime()
	if start != nil && !start.IsValid() {
		return status.Error(codes.InvalidArgument, "Invalid interval.start_time.")
	}
	switch d.MetricKind {
	case metric.MetricDescriptor_GAUGE:
		if start != nil && !start.AsTime().Equal(end.AsTime()) {
			return status.Errorf(codes.InvalidArgument, "%s is a GAUGE: a point's start_time, if set, must equal its end_time.", d.Type)
		}
	case metric.MetricDescriptor_CUMULATIVE, metric.MetricDescriptor_DELTA:
		if start == nil || !start.AsTime().Before(end.AsTime()) {
			return status.Errorf(codes.InvalidArgument, "%s is %s: a point needs a start_time before its end_time.", d.Type, d.MetricKind)
		}
		if d.MetricKind == metric.MetricDescriptor_DELTA && start.AsTime().Before(lastEnd) {
			return status.Error(codes.InvalidArgument, "DELTA intervals must not overlap.")
		}
	default:
		return status.Errorf(codes.InvalidArgument, "Custom metrics can be GAUGE, DELTA or CUMULATIVE; %s is %s.", d.Type, d.MetricKind)
	}
	if valueType(p.GetValue()) != d.ValueType {
		return status.Errorf(codes.InvalidArgument, "%s takes %s values; this point is %s.", d.Type, d.ValueType, valueType(p.GetValue()))
	}
	if !lastEnd.IsZero() {
		t := end.AsTime()
		if !t.After(lastEnd) {
			return status.Errorf(codes.InvalidArgument, "Points must be written in order: a point for %s ends at or before the last one written to its series.", d.Type)
		}
		if t.Sub(lastEnd) < samplingPeriod {
			return status.Errorf(codes.InvalidArgument, "Points of a series must be at least %s apart; %s got one %s after the last.", samplingPeriod, d.Type, t.Sub(lastEnd))
		}
	}
	return nil
}

func valueType(v *monitoringpb.TypedValue) metric.MetricDescriptor_ValueType {
	switch v.GetValue().(type) {
	case *monitoringpb.TypedValue_BoolValue:
		return metric.MetricDescriptor_BOOL
	case *monitoringpb.TypedValue_Int64Value:
		return metric.MetricDescriptor_INT64
	case *monitoringpb.TypedValue_DoubleValue:
		return metric.MetricDescriptor_DOUBLE
	case *monitoringpb.TypedValue_StringValue:
		return metric.MetricDescriptor_STRING
	case *monitoringpb.TypedValue_DistributionValue:
		return metric.MetricDescriptor_DISTRIBUTION
	}
	return metric.MetricDescriptor_VALUE_TYPE_UNSPECIFIED
}

func numeric(v *monitoringpb.TypedValue) (float64, bool) {
	switch x := v.GetValue().(type) {
	case *monitoringpb.TypedValue_Int64Value:
		return float64(x.Int64Value), true
	case *monitoringpb.TypedValue_DoubleValue:
		return x.DoubleValue, true
	case *monitoringpb.TypedValue_BoolValue:
		if x.BoolValue {
			return 1, true
		}
		return 0, true
	case *monitoringpb.TypedValue_DistributionValue:
		return float64(x.DistributionValue.Count), true
	}
	return 0, false
}

// ---- Aggregation ----

// aligned is what each aligner makes of a window's points.
var aligners = map[monitoringpb.Aggregation_Aligner]bool{
	monitoringpb.Aggregation_ALIGN_DELTA: true, monitoringpb.Aggregation_ALIGN_RATE: true,
	monitoringpb.Aggregation_ALIGN_MIN: true, monitoringpb.Aggregation_ALIGN_MAX: true,
	monitoringpb.Aggregation_ALIGN_MEAN: true, monitoringpb.Aggregation_ALIGN_COUNT: true,
	monitoringpb.Aggregation_ALIGN_SUM: true, monitoringpb.Aggregation_ALIGN_NEXT_OLDER: true,
}

var reducers = map[monitoringpb.Aggregation_Reducer]bool{
	monitoringpb.Aggregation_REDUCE_SUM: true, monitoringpb.Aggregation_REDUCE_MEAN: true,
	monitoringpb.Aggregation_REDUCE_MIN: true, monitoringpb.Aggregation_REDUCE_MAX: true,
	monitoringpb.Aggregation_REDUCE_COUNT: true,
}

// checkAggregation validates an aggregation, returning its alignment
// period.
func checkAggregation(a *monitoringpb.Aggregation) (time.Duration, error) {
	if a == nil {
		return 0, nil
	}
	if a.PerSeriesAligner != monitoringpb.Aggregation_ALIGN_NONE && !aligners[a.PerSeriesAligner] {
		return 0, status.Errorf(codes.Unimplemented, "gcp-local aligns with DELTA, RATE, MIN, MAX, MEAN, COUNT, SUM and NEXT_OLDER; %s isn't emulated.", a.PerSeriesAligner)
	}
	if a.CrossSeriesReducer != monitoringpb.Aggregation_REDUCE_NONE && !reducers[a.CrossSeriesReducer] {
		return 0, status.Errorf(codes.Unimplemented, "gcp-local reduces with SUM, MEAN, MIN, MAX and COUNT; %s isn't emulated.", a.CrossSeriesReducer)
	}
	if a.CrossSeriesReducer != monitoringpb.Aggregation_REDUCE_NONE && a.PerSeriesAligner == monitoringpb.Aggregation_ALIGN_NONE {
		return 0, status.Error(codes.InvalidArgument, "A cross-series reducer needs a per-series aligner.")
	}
	period := a.GetAlignmentPeriod().AsDuration()
	if a.PerSeriesAligner != monitoringpb.Aggregation_ALIGN_NONE && period <= 0 {
		return 0, status.Error(codes.InvalidArgument, "An aligner needs an alignment_period.")
	}
	return period, nil
}

// align turns each series' points into one point per period, at end,
// end-period, … back to start, newest first. A window with no points has
// no point.
func align(ts *monitoringpb.TimeSeries, a monitoringpb.Aggregation_Aligner, period time.Duration, start, end time.Time) *monitoringpb.TimeSeries {
	// Points come newest first; work oldest first.
	pts := append([]*monitoringpb.Point{}, ts.Points...)
	sort.Slice(pts, func(i, j int) bool { return pts[i].Interval.EndTime.AsTime().Before(pts[j].Interval.EndTime.AsTime()) })
	out := &monitoringpb.TimeSeries{Metric: ts.Metric, Resource: ts.Resource, MetricKind: ts.MetricKind, ValueType: ts.ValueType, Unit: ts.Unit}
	isDist := ts.ValueType == metric.MetricDescriptor_DISTRIBUTION
	switch a {
	case monitoringpb.Aggregation_ALIGN_DELTA, monitoringpb.Aggregation_ALIGN_SUM, monitoringpb.Aggregation_ALIGN_COUNT:
		out.MetricKind = metric.MetricDescriptor_DELTA
	case monitoringpb.Aggregation_ALIGN_RATE:
		out.MetricKind, out.ValueType = metric.MetricDescriptor_GAUGE, metric.MetricDescriptor_DOUBLE
	default:
		out.MetricKind = metric.MetricDescriptor_GAUGE
	}
	if a == monitoringpb.Aggregation_ALIGN_COUNT {
		out.ValueType = metric.MetricDescriptor_INT64
	}
	if a == monitoringpb.Aggregation_ALIGN_MEAN && !isDist {
		out.ValueType = metric.MetricDescriptor_DOUBLE
	}
	for t := end; !t.Before(start); t = t.Add(-period) {
		from := t.Add(-period)
		var in []*monitoringpb.Point
		var before *monitoringpb.Point // the last point before the window
		for _, p := range pts {
			pt := p.Interval.EndTime.AsTime()
			switch {
			case !pt.After(from):
				before = p
			case !pt.After(t):
				in = append(in, p)
			}
		}
		var v *monitoringpb.TypedValue
		switch a {
		case monitoringpb.Aggregation_ALIGN_NEXT_OLDER:
			if len(in) > 0 {
				v = in[len(in)-1].Value
			} else if before != nil {
				v = before.Value
			}
		default:
			if len(in) == 0 {
				continue
			}
			v = alignWindow(a, ts.MetricKind, isDist, in, before, period)
		}
		if v == nil {
			continue
		}
		iv := &monitoringpb.TimeInterval{EndTime: timestamppb.New(t)}
		if out.MetricKind == metric.MetricDescriptor_DELTA {
			iv.StartTime = timestamppb.New(from)
		}
		out.Points = append(out.Points, &monitoringpb.Point{Interval: iv, Value: v})
	}
	return out
}

// alignWindow is one window's value.
func alignWindow(a monitoringpb.Aggregation_Aligner, kind metric.MetricDescriptor_MetricKind, isDist bool, in []*monitoringpb.Point, before *monitoringpb.Point, period time.Duration) *monitoringpb.TypedValue {
	if isDist {
		switch a {
		case monitoringpb.Aggregation_ALIGN_COUNT:
			return intValue(int64(len(in)))
		case monitoringpb.Aggregation_ALIGN_DELTA, monitoringpb.Aggregation_ALIGN_SUM:
			var ds []*distribution.Distribution
			for _, p := range in {
				ds = append(ds, p.Value.GetDistributionValue())
			}
			return &monitoringpb.TypedValue{Value: &monitoringpb.TypedValue_DistributionValue{DistributionValue: mergeDistributions(ds)}}
		case monitoringpb.Aggregation_ALIGN_MEAN:
			var sum, n float64
			for _, p := range in {
				d := p.Value.GetDistributionValue()
				sum += d.Mean * float64(d.Count)
				n += float64(d.Count)
			}
			if n == 0 {
				return nil
			}
			return doubleValue(sum / n)
		}
		return nil
	}
	vals := make([]float64, 0, len(in))
	for _, p := range in {
		if v, ok := numeric(p.Value); ok {
			vals = append(vals, v)
		}
	}
	if len(vals) == 0 {
		return nil
	}
	isInt := valueType(in[0].Value) == metric.MetricDescriptor_INT64
	numberValue := func(f float64) *monitoringpb.TypedValue {
		if isInt {
			return intValue(int64(f))
		}
		return doubleValue(f)
	}
	delta := func() float64 {
		switch kind {
		case metric.MetricDescriptor_DELTA:
			var s float64
			for _, v := range vals {
				s += v
			}
			return s
		case metric.MetricDescriptor_CUMULATIVE:
			// From the last point before the window, or from the counter's
			// start when the window holds the series' first points.
			first, _ := numeric(before.GetValue())
			d := vals[len(vals)-1] - first
			if d < 0 { // a reset: the counter started again
				d = vals[len(vals)-1]
			}
			return d
		}
		return vals[len(vals)-1] - vals[0]
	}
	switch a {
	case monitoringpb.Aggregation_ALIGN_DELTA:
		return numberValue(delta())
	case monitoringpb.Aggregation_ALIGN_RATE:
		return doubleValue(delta() / period.Seconds())
	case monitoringpb.Aggregation_ALIGN_MIN, monitoringpb.Aggregation_ALIGN_MAX:
		m := vals[0]
		for _, v := range vals[1:] {
			if (a == monitoringpb.Aggregation_ALIGN_MIN) == (v < m) {
				m = v
			}
		}
		return numberValue(m)
	case monitoringpb.Aggregation_ALIGN_MEAN:
		var s float64
		for _, v := range vals {
			s += v
		}
		return doubleValue(s / float64(len(vals)))
	case monitoringpb.Aggregation_ALIGN_SUM:
		var s float64
		for _, v := range vals {
			s += v
		}
		return numberValue(s)
	case monitoringpb.Aggregation_ALIGN_COUNT:
		return intValue(int64(len(vals)))
	}
	return nil
}

func intValue(v int64) *monitoringpb.TypedValue {
	return &monitoringpb.TypedValue{Value: &monitoringpb.TypedValue_Int64Value{Int64Value: v}}
}

func doubleValue(v float64) *monitoringpb.TypedValue {
	return &monitoringpb.TypedValue{Value: &monitoringpb.TypedValue_DoubleValue{DoubleValue: v}}
}

// reduce combines aligned series that share the group-by fields' values,
// point by point. The result keeps the resource type and the grouped
// labels.
func reduce(in []*monitoringpb.TimeSeries, r monitoringpb.Aggregation_Reducer, groupBy []string) []*monitoringpb.TimeSeries {
	type group struct {
		ts     *monitoringpb.TimeSeries
		values map[int64][]float64
		ivs    map[int64]*monitoringpb.TimeInterval
		isInt  bool
	}
	groups := map[string]*group{}
	var order []string
	for _, ts := range in {
		m := &metric.Metric{Type: ts.Metric.GetType(), Labels: map[string]string{}}
		res := &monitoredres.MonitoredResource{Type: ts.Resource.GetType(), Labels: map[string]string{}}
		for _, f := range groupBy {
			switch {
			case strings.HasPrefix(f, "metric.label."), strings.HasPrefix(f, "metric.labels."):
				k := f[strings.LastIndex(f, ".")+1:]
				m.Labels[k] = ts.Metric.GetLabels()[k]
			case strings.HasPrefix(f, "resource.label."), strings.HasPrefix(f, "resource.labels."):
				k := f[strings.LastIndex(f, ".")+1:]
				res.Labels[k] = ts.Resource.GetLabels()[k]
			}
		}
		key := seriesKey(m, res)
		g := groups[key]
		if g == nil {
			g = &group{ts: &monitoringpb.TimeSeries{Metric: m, Resource: res, MetricKind: ts.MetricKind, ValueType: ts.ValueType, Unit: ts.Unit},
				values: map[int64][]float64{}, ivs: map[int64]*monitoringpb.TimeInterval{}, isInt: ts.ValueType == metric.MetricDescriptor_INT64}
			groups[key] = g
			order = append(order, key)
		}
		for _, p := range ts.Points {
			v, ok := numeric(p.Value)
			if !ok {
				continue
			}
			t := p.Interval.EndTime.AsTime().UnixNano()
			g.values[t] = append(g.values[t], v)
			g.ivs[t] = p.Interval
		}
	}
	var out []*monitoringpb.TimeSeries
	for _, key := range order {
		g := groups[key]
		times := make([]int64, 0, len(g.values))
		for t := range g.values {
			times = append(times, t)
		}
		sort.Slice(times, func(i, j int) bool { return times[i] > times[j] }) // newest first
		switch r {
		case monitoringpb.Aggregation_REDUCE_MEAN:
			g.ts.ValueType = metric.MetricDescriptor_DOUBLE
		case monitoringpb.Aggregation_REDUCE_COUNT:
			g.ts.ValueType = metric.MetricDescriptor_INT64
		}
		for _, t := range times {
			vs := g.values[t]
			var v float64
			switch r {
			case monitoringpb.Aggregation_REDUCE_SUM, monitoringpb.Aggregation_REDUCE_MEAN:
				for _, x := range vs {
					v += x
				}
				if r == monitoringpb.Aggregation_REDUCE_MEAN {
					v /= float64(len(vs))
				}
			case monitoringpb.Aggregation_REDUCE_MIN:
				v = math.Inf(1)
				for _, x := range vs {
					v = math.Min(v, x)
				}
			case monitoringpb.Aggregation_REDUCE_MAX:
				v = math.Inf(-1)
				for _, x := range vs {
					v = math.Max(v, x)
				}
			case monitoringpb.Aggregation_REDUCE_COUNT:
				v = float64(len(vs))
			}
			tv := doubleValue(v)
			if g.ts.ValueType == metric.MetricDescriptor_INT64 {
				tv = intValue(int64(v))
			}
			g.ts.Points = append(g.ts.Points, &monitoringpb.Point{Interval: g.ivs[t], Value: tv})
		}
		out = append(out, g.ts)
	}
	return out
}

// mergeDistributions adds distributions with the same buckets.
func mergeDistributions(ds []*distribution.Distribution) *distribution.Distribution {
	out := &distribution.Distribution{}
	var sum, sumSq float64
	for _, d := range ds {
		if d == nil || d.Count == 0 {
			continue
		}
		if out.BucketOptions == nil {
			out.BucketOptions = d.BucketOptions
		}
		out.Count += d.Count
		sum += d.Mean * float64(d.Count)
		sumSq += d.SumOfSquaredDeviation + float64(d.Count)*d.Mean*d.Mean
		for i, c := range d.BucketCounts {
			for len(out.BucketCounts) <= i {
				out.BucketCounts = append(out.BucketCounts, 0)
			}
			out.BucketCounts[i] += c
		}
	}
	if out.Count > 0 {
		out.Mean = sum / float64(out.Count)
		out.SumOfSquaredDeviation = sumSq - float64(out.Count)*out.Mean*out.Mean
	}
	return out
}

// newDistribution builds a distribution of values in a metric's buckets.
func newDistribution(values []float64, opts *distribution.Distribution_BucketOptions) *distribution.Distribution {
	d := &distribution.Distribution{BucketOptions: opts, Count: int64(len(values))}
	if len(values) == 0 {
		return d
	}
	var sum float64
	for _, v := range values {
		sum += v
	}
	d.Mean = sum / float64(len(values))
	for _, v := range values {
		d.SumOfSquaredDeviation += (v - d.Mean) * (v - d.Mean)
	}
	bounds := bucketBounds(opts)
	d.BucketCounts = make([]int64, len(bounds)+1)
	for _, v := range values {
		// Bucket i holds bounds[i-1] <= v < bounds[i].
		d.BucketCounts[sort.Search(len(bounds), func(i int) bool { return bounds[i] > v })]++
	}
	return d
}

// bucketBounds are the finite buckets' upper bounds: bucket 0 is below the
// first, the last above the last.
func bucketBounds(o *distribution.Distribution_BucketOptions) []float64 {
	var b []float64
	switch {
	case o.GetLinearBuckets() != nil:
		l := o.GetLinearBuckets()
		for i := int32(0); i <= l.NumFiniteBuckets; i++ {
			b = append(b, l.Offset+float64(i)*l.Width)
		}
	case o.GetExponentialBuckets() != nil:
		e := o.GetExponentialBuckets()
		for i := int32(0); i <= e.NumFiniteBuckets; i++ {
			b = append(b, e.Scale*math.Pow(e.GrowthFactor, float64(i)))
		}
	case o.GetExplicitBuckets() != nil:
		b = append(b, o.GetExplicitBuckets().Bounds...)
	}
	return b
}
