package monitoring

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/util/annotations"
	"google.golang.org/genproto/googleapis/api/distribution"
	"google.golang.org/genproto/googleapis/api/metric"
	"google.golang.org/genproto/googleapis/api/monitoredres"

	"github.com/6cclab/stackyard/pkg/gcp/logging"
)

const prometheusPath = "/location/global/prometheus/api/v1/"

var promEngine = promql.NewEngine(promql.EngineOpts{
	MaxSamples: 1_000_000, Timeout: 15 * time.Second, LookbackDelta: 5 * time.Minute,
	EnableAtModifier: true, EnableNegativeOffset: true,
	NoStepSubqueryIntervalFn: func(int64) int64 { return time.Minute.Milliseconds() },
})

func prometheusName(metricType string) string {
	if name, ok := strings.CutPrefix(metricType, "prometheus.googleapis.com/"); ok {
		name, _, _ = strings.Cut(name, "/")
		return name
	}
	domain, path, ok := strings.Cut(metricType, "/")
	if !ok {
		return metricType
	}
	clean := func(value string) string {
		return strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' {
				return r
			}
			return '_'
		}, value)
	}
	return clean(domain) + ":" + clean(path)
}

func prometheusLabels(project string, ts *monitoringpb.TimeSeries) labels.Labels {
	m := map[string]string{"project_id": project}
	for k, v := range ts.GetResource().GetLabels() {
		m[k] = v
	}
	m["monitored_resource"] = ts.GetResource().GetType()
	m[labels.MetricName] = prometheusName(ts.GetMetric().GetType())
	for k, v := range ts.GetMetric().GetLabels() {
		if _, exists := m[k]; exists {
			k = "metric_" + k
		}
		m[k] = v
	}
	return labels.FromMap(m)
}

type promPoint struct {
	t int64
	v float64
	h *histogram.FloatHistogram
}

func (p promPoint) T() int64                      { return p.t }
func (p promPoint) F() float64                    { return p.v }
func (p promPoint) H() *histogram.Histogram       { return nil }
func (p promPoint) FH() *histogram.FloatHistogram { return p.h }
func (p promPoint) Type() chunkenc.ValueType {
	if p.h != nil {
		return chunkenc.ValFloatHistogram
	}
	return chunkenc.ValFloat
}
func (p promPoint) Copy() chunks.Sample {
	if p.h != nil {
		p.h = p.h.Copy()
	}
	return p
}

// prometheusHistogram preserves the explicit boundaries of a Monitoring distribution.
// Histogram samples with a GAUGE or DELTA interval describe that interval alone.
func prometheusHistogram(d *distribution.Distribution, kind metric.MetricDescriptor_MetricKind) *histogram.FloatHistogram {
	bounds := bucketBounds(d.GetBucketOptions())
	h := &histogram.FloatHistogram{Schema: histogram.CustomBucketsSchema,
		Count: float64(d.GetCount()), Sum: d.GetMean() * float64(d.GetCount()), CustomValues: bounds}
	if kind != metric.MetricDescriptor_CUMULATIVE {
		h.CounterResetHint = histogram.GaugeType
	}
	if counts := d.GetBucketCounts(); len(counts) == len(bounds)+1 {
		h.PositiveSpans = []histogram.Span{{Length: uint32(len(counts))}}
		for _, count := range counts {
			h.PositiveBuckets = append(h.PositiveBuckets, float64(count))
		}
	}
	if h.Validate() != nil {
		return nil
	}
	return h
}

type promStorage struct {
	service *Service
	project string
}

func (p promStorage) Querier(start, end int64) (storage.Querier, error) {
	projects, err := p.service.scopedProjects(p.project)
	if err != nil {
		return nil, err
	}
	q := &promQuerier{}
	for _, project := range projects {
		series, err := p.service.storedSeries(project, logging.Filter{}, time.UnixMilli(start), time.UnixMilli(end))
		if err != nil {
			return nil, err
		}
		for _, ts := range series {
			var points []chunks.Sample
			var lastMillis int64
			for i := len(ts.Points) - 1; i >= 0; i-- {
				point := ts.Points[i]
				at := point.GetInterval().GetEndTime().AsTime().UnixMilli()
				item := promPoint{t: at}
				if d := point.GetValue().GetDistributionValue(); d != nil {
					item.h = prometheusHistogram(d, ts.MetricKind)
					if item.h == nil {
						continue
					}
				} else if value, ok := numeric(point.GetValue()); ok {
					item.v = value
				} else {
					continue
				}
				if len(points) > 0 && lastMillis == at {
					points[len(points)-1] = item
				} else {
					points = append(points, item)
				}
				lastMillis = at
			}
			if len(points) > 0 {
				q.series = append(q.series, storage.NewListSeries(prometheusLabels(project, ts), points))
			}
		}
	}
	return q, nil
}

type promQuerier struct{ series []storage.Series }

func (*promQuerier) Close() error { return nil }

func (q *promQuerier) Select(_ context.Context, sorted bool, _ *storage.SelectHints, ms ...*labels.Matcher) storage.SeriesSet {
	var out []storage.Series
	for _, series := range q.series {
		matches := true
		for _, matcher := range ms {
			if !matcher.Matches(series.Labels().Get(matcher.Name)) {
				matches = false
				break
			}
		}
		if matches {
			out = append(out, series)
		}
	}
	if sorted {
		slices.SortFunc(out, func(a, b storage.Series) int { return labels.Compare(a.Labels(), b.Labels()) })
	}
	return &promSeriesSet{remaining: out}
}

func (q *promQuerier) LabelValues(ctx context.Context, label string, _ *storage.LabelHints, ms ...*labels.Matcher) ([]string, annotations.Annotations, error) {
	out := []string{}
	for set := q.Select(ctx, false, nil, ms...); set.Next(); {
		l := set.At().Labels()
		if l.Has(label) {
			out = append(out, l.Get(label))
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil, nil
}

func (q *promQuerier) LabelNames(ctx context.Context, _ *storage.LabelHints, ms ...*labels.Matcher) ([]string, annotations.Annotations, error) {
	out := []string{}
	for set := q.Select(ctx, false, nil, ms...); set.Next(); {
		set.At().Labels().Range(func(l labels.Label) { out = append(out, l.Name) })
	}
	slices.Sort(out)
	return slices.Compact(out), nil, nil
}

type promSeriesSet struct {
	remaining []storage.Series
	current   storage.Series
}

func (s *promSeriesSet) Next() bool {
	if len(s.remaining) == 0 {
		return false
	}
	s.current, s.remaining = s.remaining[0], s.remaining[1:]
	return true
}
func (s *promSeriesSet) At() storage.Series              { return s.current }
func (*promSeriesSet) Err() error                        { return nil }
func (*promSeriesSet) Warnings() annotations.Annotations { return nil }

func promTime(value string, fallback time.Time) (time.Time, error) {
	if value == "" {
		return fallback, nil
	}
	if stamp, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return stamp, nil
	}
	seconds, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || math.Abs(seconds) > 8e9 {
		return time.Time{}, fmt.Errorf("invalid timestamp %q", value)
	}
	whole, fraction := math.Modf(seconds)
	return time.Unix(int64(whole), int64(fraction*1e9)), nil
}

func promStep(value string) (time.Duration, error) {
	if seconds, err := strconv.ParseFloat(value, 64); err == nil && seconds > 0 && seconds <= float64(retention/time.Second) {
		return time.Duration(seconds * float64(time.Second)), nil
	}
	return time.ParseDuration(value)
}

func (s *Service) prometheusHTTP(w http.ResponseWriter, r *http.Request, project, method string) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	data, err := s.prometheusRequest(r, project, method)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		enc.Encode(map[string]any{"status": "error", "errorType": "bad_data", "error": err.Error()})
		return
	}
	enc.Encode(map[string]any{"status": "success", "data": data})
}

func (s *Service) prometheusRequest(r *http.Request, project, method string) (any, error) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		return nil, fmt.Errorf("use GET or POST")
	}
	if err := r.ParseForm(); err != nil {
		return nil, err
	}
	ctx := r.Context()
	store := promStorage{s, project}
	now := s.opts.Now()
	if method == "query" || method == "query_range" {
		var query promql.Query
		var err error
		expr := r.Form.Get("query")
		opts := promql.NewPrometheusQueryOpts(false, 0)
		if method == "query" {
			at, err := promTime(r.Form.Get("time"), now)
			if err != nil {
				return nil, err
			}
			query, err = promEngine.NewInstantQuery(ctx, store, opts, expr, at)
			if err != nil {
				return nil, err
			}
		} else {
			start, startErr := promTime(r.Form.Get("start"), time.Time{})
			end, endErr := promTime(r.Form.Get("end"), time.Time{})
			step, stepErr := promStep(r.Form.Get("step"))
			if startErr != nil || endErr != nil || stepErr != nil || start.IsZero() || end.Before(start) || step < time.Millisecond || end.Sub(start)/step > 11000 {
				return nil, fmt.Errorf("invalid start, end or step for range query")
			}
			query, err = promEngine.NewRangeQuery(ctx, store, opts, expr, start, end, step)
			if err != nil {
				return nil, err
			}
		}
		defer query.Close()
		result := query.Exec(ctx)
		if result.Err != nil {
			return nil, result.Err
		}
		return map[string]any{"resultType": result.Value.Type(), "result": result.Value}, nil
	}

	start, err := promTime(r.Form.Get("start"), now.Add(-retention))
	if err != nil {
		return nil, err
	}
	end, err := promTime(r.Form.Get("end"), now)
	if err != nil {
		return nil, err
	}
	if end.Before(start) {
		return nil, fmt.Errorf("end precedes start")
	}
	q, err := store.Querier(start.UnixMilli(), end.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer q.Close()
	var selectors [][]*labels.Matcher
	for _, expr := range r.Form["match[]"] {
		matchers, err := parser.ParseMetricSelector(expr)
		if err != nil {
			return nil, err
		}
		selectors = append(selectors, matchers)
	}
	if len(selectors) == 0 {
		if method == "series" {
			return nil, fmt.Errorf("match[] is required")
		}
		selectors = append(selectors, nil)
	}
	if method == "series" {
		out := []labels.Labels{}
		seen := map[string]bool{}
		for _, matchers := range selectors {
			for set := q.Select(ctx, true, nil, matchers...); set.Next(); {
				l := set.At().Labels()
				if key := l.String(); !seen[key] {
					seen[key] = true
					out = append(out, l)
				}
			}
		}
		return out, nil
	}
	out := []string{}
	for _, matchers := range selectors {
		switch {
		case method == "labels":
			names, _, _ := q.LabelNames(ctx, nil, matchers...)
			out = append(out, names...)
		case strings.HasPrefix(method, "label/") && strings.HasSuffix(method, "/values"):
			label := strings.TrimSuffix(strings.TrimPrefix(method, "label/"), "/values")
			values, _, _ := q.LabelValues(ctx, label, nil, matchers...)
			out = append(out, values...)
		default:
			return nil, fmt.Errorf("unknown Prometheus endpoint %q", method)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func (s *Service) evalPrometheus(o *condOutcome, project string, c *monitoringpb.AlertPolicy_Condition_PrometheusQueryLanguageCondition, now time.Time) error {
	ctx := s.ctx
	store := promStorage{s, project}
	opts := promql.NewPrometheusQueryOpts(false, 0)
	step := c.GetEvaluationInterval().AsDuration()
	if step < time.Second {
		step = 30 * time.Second
	}
	duration := c.GetDuration().AsDuration()
	count := windowPoints(duration, step)
	if duration > 0 {
		count++ // require both ends of the retest window
	}
	if count > 11000 {
		return fmt.Errorf("PromQL condition duration is too long for its evaluation interval")
	}
	now = now.Truncate(step)
	start := now.Add(-time.Duration(count-1) * step)
	query, err := promEngine.NewRangeQuery(ctx, store, opts, c.GetQuery(), start, now, step)
	if err != nil {
		return err
	}
	defer query.Close()
	result := query.Exec(ctx)
	matrix, err := result.Matrix()
	if err != nil {
		return err
	}
	o.closeVanished = true
	for _, entry := range matrix {
		if len(entry.Floats)+len(entry.Histograms) != count {
			continue
		}
		var value float64
		if n := len(entry.Floats); n > 0 && entry.Floats[n-1].T == now.UnixMilli() {
			value = entry.Floats[n-1].F
		} else if n := len(entry.Histograms); n > 0 {
			value = entry.Histograms[n-1].H.Count
		}
		ts := &monitoringpb.TimeSeries{
			Metric:   &metric.Metric{Type: entry.Metric.Get(labels.MetricName), Labels: entry.Metric.Map()},
			Resource: &monitoredres.MonitoredResource{Type: entry.Metric.Get("monitored_resource")},
		}
		o.states[entry.Metric.String()] = keyState{violated, o.cond.DisplayName, ts, value, 0}
	}
	return nil
}
