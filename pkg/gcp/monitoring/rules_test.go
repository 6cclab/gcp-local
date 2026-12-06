package monitoring

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/genproto/googleapis/api/distribution"
	"google.golang.org/genproto/googleapis/api/metric"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var t0 = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

func point(end time.Time, v float64, start ...time.Time) *monitoringpb.Point {
	iv := &monitoringpb.TimeInterval{EndTime: timestamppb.New(end)}
	if len(start) > 0 {
		iv.StartTime = timestamppb.New(start[0])
	}
	return &monitoringpb.Point{Interval: iv, Value: doubleValue(v)}
}

func TestCheckPoint(t *testing.T) {
	gauge := &metric.MetricDescriptor{Type: "custom.googleapis.com/q", MetricKind: metric.MetricDescriptor_GAUGE, ValueType: metric.MetricDescriptor_DOUBLE}
	cum := &metric.MetricDescriptor{Type: "custom.googleapis.com/c", MetricKind: metric.MetricDescriptor_CUMULATIVE, ValueType: metric.MetricDescriptor_DOUBLE}
	series := func(p ...*monitoringpb.Point) *monitoringpb.TimeSeries { return &monitoringpb.TimeSeries{Points: p} }
	for _, c := range []struct {
		name string
		ts   *monitoringpb.TimeSeries
		d    *metric.MetricDescriptor
		last time.Time
		ok   bool
	}{
		{"gauge", series(point(t0, 1)), gauge, time.Time{}, true},
		{"gauge with equal start", series(point(t0, 1, t0)), gauge, time.Time{}, true},
		{"gauge with earlier start", series(point(t0, 1, t0.Add(-time.Second))), gauge, time.Time{}, false},
		{"two points", series(point(t0, 1), point(t0.Add(time.Minute), 2)), gauge, time.Time{}, false},
		{"no points", series(), gauge, time.Time{}, false},
		{"cumulative", series(point(t0, 1, t0.Add(-time.Minute))), cum, time.Time{}, true},
		{"cumulative without start", series(point(t0, 1)), cum, time.Time{}, false},
		{"wrong type", series(&monitoringpb.Point{Interval: &monitoringpb.TimeInterval{EndTime: timestamppb.New(t0)}, Value: intValue(1)}), gauge, time.Time{}, false},
		{"out of order", series(point(t0, 1)), gauge, t0, false},
		{"too soon", series(point(t0, 1)), gauge, t0.Add(-4 * time.Second), false},
		{"5s later", series(point(t0, 1)), gauge, t0.Add(-5 * time.Second), true},
		{"delta", series(point(t0, 1, t0.Add(-time.Minute))), &metric.MetricDescriptor{MetricKind: metric.MetricDescriptor_DELTA, ValueType: metric.MetricDescriptor_DOUBLE}, time.Time{}, true},
		{"overlapping delta", series(point(t0, 1, t0.Add(-time.Minute))), &metric.MetricDescriptor{MetricKind: metric.MetricDescriptor_DELTA, ValueType: metric.MetricDescriptor_DOUBLE}, t0.Add(-30 * time.Second), false},
	} {
		err := checkPoint(c.ts, c.d, c.last)
		if (err == nil) != c.ok || (err != nil && status.Code(err) != codes.InvalidArgument) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func values(ts *monitoringpb.TimeSeries) string {
	var out []string
	for _, p := range ts.Points {
		v, _ := numeric(p.Value)
		out = append(out, fmt.Sprintf("%s=%.6g", p.Interval.EndTime.AsTime().Format("15:04"), v))
	}
	return strings.Join(out, " ")
}

func TestAlign(t *testing.T) {
	m := time.Minute
	gauge := &monitoringpb.TimeSeries{MetricKind: metric.MetricDescriptor_GAUGE, ValueType: metric.MetricDescriptor_DOUBLE,
		Points: []*monitoringpb.Point{point(t0.Add(150*time.Second), 9), point(t0.Add(90*time.Second), 3), point(t0.Add(70*time.Second), 5), point(t0.Add(10*time.Second), 1)}}
	start, end := t0, t0.Add(3*m)
	for a, want := range map[monitoringpb.Aggregation_Aligner]string{
		monitoringpb.Aggregation_ALIGN_MEAN:  "12:03=9 12:02=4 12:01=1",
		monitoringpb.Aggregation_ALIGN_MAX:   "12:03=9 12:02=5 12:01=1",
		monitoringpb.Aggregation_ALIGN_MIN:   "12:03=9 12:02=3 12:01=1",
		monitoringpb.Aggregation_ALIGN_SUM:   "12:03=9 12:02=8 12:01=1",
		monitoringpb.Aggregation_ALIGN_COUNT: "12:03=1 12:02=2 12:01=1",
		// The window ending at 12:00 has no point, and none before it.
		monitoringpb.Aggregation_ALIGN_NEXT_OLDER: "12:03=9 12:02=3 12:01=1",
	} {
		if got := values(align(gauge, a, m, start, end)); got != want {
			t.Errorf("%s: %s, want %s", a, got, want)
		}
	}
	// A counter's delta and rate per window, across a reset.
	cum := &monitoringpb.TimeSeries{MetricKind: metric.MetricDescriptor_CUMULATIVE, ValueType: metric.MetricDescriptor_DOUBLE,
		Points: []*monitoringpb.Point{point(t0.Add(170*time.Second), 4, t0.Add(160*time.Second)), point(t0.Add(110*time.Second), 70, t0), point(t0.Add(50*time.Second), 10, t0)}}
	if got := values(align(cum, monitoringpb.Aggregation_ALIGN_DELTA, m, start, end)); got != "12:03=4 12:02=60 12:01=10" {
		t.Errorf("delta: %s", got)
	}
	if got := values(align(cum, monitoringpb.Aggregation_ALIGN_RATE, m, start, end)); got != "12:03=0.0666667 12:02=1 12:01=0.166667" {
		t.Errorf("rate: %s", got)
	}
	d := align(cum, monitoringpb.Aggregation_ALIGN_DELTA, m, start, end)
	if d.MetricKind != metric.MetricDescriptor_DELTA || !d.Points[0].Interval.StartTime.AsTime().Equal(t0.Add(2*m)) {
		t.Errorf("delta points: %v", d.Points[0])
	}
}

func TestReduce(t *testing.T) {
	series := func(zone, instance string, v float64) *monitoringpb.TimeSeries {
		return &monitoringpb.TimeSeries{Metric: &metric.Metric{Type: "custom.googleapis.com/q", Labels: map[string]string{"instance": instance}},
			Resource:  &monitoredres.MonitoredResource{Type: "global", Labels: map[string]string{"zone": zone}},
			ValueType: metric.MetricDescriptor_DOUBLE, Points: []*monitoringpb.Point{point(t0, v)}}
	}
	in := []*monitoringpb.TimeSeries{series("a", "1", 1), series("a", "2", 3), series("b", "3", 10)}
	got := reduce(in, monitoringpb.Aggregation_REDUCE_SUM, []string{"resource.label.zone"})
	if len(got) != 2 || values(got[0]) != "12:00=4" || values(got[1]) != "12:00=10" || got[0].Resource.Labels["zone"] != "a" || len(got[0].Metric.Labels) != 0 {
		t.Errorf("sum by zone: %v", got)
	}
	if got := reduce(in, monitoringpb.Aggregation_REDUCE_MEAN, nil); len(got) != 1 || values(got[0]) != "12:00=4.66667" {
		t.Errorf("mean of all: %v", got)
	}
	if got := reduce(in, monitoringpb.Aggregation_REDUCE_COUNT, []string{"metric.labels.instance"}); len(got) != 3 || got[0].ValueType != metric.MetricDescriptor_INT64 {
		t.Errorf("count by instance: %v", got)
	}
}

func TestCheckAggregation(t *testing.T) {
	for _, c := range []struct {
		a    *monitoringpb.Aggregation
		code codes.Code
	}{
		{nil, codes.OK},
		{&monitoringpb.Aggregation{PerSeriesAligner: monitoringpb.Aggregation_ALIGN_RATE, AlignmentPeriod: durationpb.New(time.Minute)}, codes.OK},
		{&monitoringpb.Aggregation{PerSeriesAligner: monitoringpb.Aggregation_ALIGN_RATE}, codes.InvalidArgument},
		{&monitoringpb.Aggregation{CrossSeriesReducer: monitoringpb.Aggregation_REDUCE_SUM}, codes.InvalidArgument},
		{&monitoringpb.Aggregation{PerSeriesAligner: monitoringpb.Aggregation_ALIGN_PERCENTILE_99, AlignmentPeriod: durationpb.New(time.Minute)}, codes.Unimplemented},
	} {
		if _, err := checkAggregation(c.a); status.Code(err) != c.code {
			t.Errorf("%v: %v", c.a, err)
		}
	}
}

func TestDistribution(t *testing.T) {
	opts := &distribution.Distribution_BucketOptions{Options: &distribution.Distribution_BucketOptions_LinearBuckets{
		LinearBuckets: &distribution.Distribution_BucketOptions_Linear{NumFiniteBuckets: 2, Width: 1, Offset: 0}}}
	// Bounds 0, 1, 2: buckets (-inf,0) [0,1) [1,2) [2,inf).
	d := newDistribution([]float64{-1, 0.5, 1, 1.5, 7}, opts)
	if fmt.Sprint(d.BucketCounts) != "[1 1 2 1]" || d.Count != 5 || d.Mean != 1.8 {
		t.Errorf("distribution: %v", d)
	}
	m := mergeDistributions([]*distribution.Distribution{d, newDistribution([]float64{0.25}, opts)})
	if fmt.Sprint(m.BucketCounts) != "[1 2 2 1]" || m.Count != 6 || fmt.Sprintf("%.4f", m.Mean) != "1.5417" {
		t.Errorf("merged: %v", m)
	}
	whole := newDistribution([]float64{-1, 0.5, 1, 1.5, 7, 0.25}, opts)
	if fmt.Sprintf("%.6f", m.SumOfSquaredDeviation) != fmt.Sprintf("%.6f", whole.SumOfSquaredDeviation) {
		t.Errorf("merged deviation %g, want %g", m.SumOfSquaredDeviation, whole.SumOfSquaredDeviation)
	}
}
