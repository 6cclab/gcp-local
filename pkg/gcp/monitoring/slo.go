package monitoring

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/genproto/googleapis/api/distribution"
	"google.golang.org/genproto/googleapis/api/metric"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/logging"
)

var sloSelector = regexp.MustCompile(`^\s*select_slo_(health|compliance|budget_fraction|burn_rate)\s*\(\s*"([^"]+)"\s*(?:,\s*"([^"]+)"\s*)?\)\s*$`)

func parseSeriesFilter(raw string) (logging.Filter, error) {
	if strings.HasPrefix(strings.TrimSpace(raw), "select_slo_") {
		if !sloSelector.MatchString(raw) {
			return logging.Filter{}, status.Error(codes.InvalidArgument, "Invalid SLO time series selector.")
		}
		return logging.Filter{}, nil
	}
	return logging.ParseFilter(raw)
}

type sliCounts struct{ good, total float64 }

type sliRead func(string, time.Time, time.Time) ([]*monitoringpb.TimeSeries, error)

func metricUnits(series []*monitoringpb.TimeSeries, start time.Time, cut *monitoringpb.Range) sliCounts {
	var result sliCounts
	for _, ts := range series {
		var previous *monitoringpb.Point
		for i := len(ts.Points) - 1; i >= 0; i-- {
			point := ts.Points[i]
			base := previous
			previous = point
			iv := point.GetInterval()
			if !iv.GetEndTime().AsTime().After(start) {
				continue
			}
			if ts.MetricKind != metric.MetricDescriptor_CUMULATIVE || base.GetInterval().GetStartTime().AsTime() != iv.GetStartTime().AsTime() {
				base = nil
			}
			if cut == nil {
				value, ok := numeric(point.GetValue())
				if ok {
					old, _ := numeric(base.GetValue())
					result.total += max(0, value-old)
				}
				continue
			}
			current := distributionUnits(point.GetValue().GetDistributionValue(), cut)
			old := distributionUnits(base.GetValue().GetDistributionValue(), cut)
			result.good += max(0, current.good-old.good)
			result.total += max(0, current.total-old.total)
		}
	}
	return result
}

func distributionUnits(d *distribution.Distribution, r *monitoringpb.Range) sliCounts {
	if d == nil {
		return sliCounts{}
	}
	out := sliCounts{total: float64(d.Count)}
	if len(d.BucketCounts) == 0 {
		if inSLIRange(d.Mean, r) {
			out.good = out.total
		}
		return out
	}
	bounds := bucketBounds(d.BucketOptions)
	for i, count := range d.BucketCounts {
		lo, hi := math.Inf(-1), math.Inf(1)
		if i > 0 && i-1 < len(bounds) {
			lo = bounds[i-1]
		}
		if i < len(bounds) {
			hi = bounds[i]
		}
		switch {
		case lo >= r.Min && hi <= r.Max:
			out.good += float64(count)
		case hi <= r.Min || lo >= r.Max:
		case math.IsInf(lo, 0) || math.IsInf(hi, 0):
			if inSLIRange(d.Mean, r) {
				out.good += float64(count)
			}
		default:
			out.good += float64(count) * (min(hi, r.Max) - max(lo, r.Min)) / (hi - lo)
		}
	}
	return out
}

func inSLIRange(value float64, r *monitoringpb.Range) bool {
	return r != nil && value >= r.Min && value <= r.Max
}

func requestSLI(r *monitoringpb.RequestBasedSli, read sliRead, start, end time.Time) (sliCounts, error) {
	if ratio := r.GetGoodTotalRatio(); ratio != nil {
		filters := []string{ratio.GoodServiceFilter, ratio.BadServiceFilter, ratio.TotalServiceFilter}
		counts := make([]float64, len(filters))
		for i, filter := range filters {
			if filter == "" {
				continue
			}
			series, err := read(filter, start, end)
			if err != nil {
				return sliCounts{}, err
			}
			counts[i] = metricUnits(series, start, nil).total
		}
		if filters[0] == "" {
			counts[0] = counts[2] - counts[1]
		}
		if filters[2] == "" {
			counts[2] = counts[0] + counts[1]
		}
		return sliCounts{good: max(0, min(counts[0], counts[2])), total: counts[2]}, nil
	}
	if cut := r.GetDistributionCut(); cut.GetRange() != nil {
		series, err := read(cut.DistributionFilter, start, end)
		return metricUnits(series, start, cut.Range), err
	}
	return sliCounts{}, status.Error(codes.InvalidArgument, "The SLO needs a request-based SLI definition.")
}

func windowsSLI(w *monitoringpb.WindowsBasedSli, read sliRead, start, end time.Time) (sliCounts, error) {
	window := w.GetWindowPeriod().AsDuration()
	if window < time.Minute {
		return sliCounts{}, status.Error(codes.InvalidArgument, "An SLI window must be at least one minute.")
	}
	filter := w.GetGoodBadMetricFilter()
	bounds := w.GetMetricMeanInRange()
	mean := bounds != nil
	if bounds == nil {
		bounds = w.GetMetricSumInRange()
	}
	threshold := w.GetGoodTotalRatioThreshold()
	if threshold != nil {
		var result sliCounts
		for at := end.Truncate(window); at.After(start); at = at.Add(-window) {
			count, err := requestSLI(threshold.GetPerformance(), read, maxTime(start, at.Add(-window)), at)
			if err != nil {
				return sliCounts{}, err
			}
			if count.total > 0 {
				result.total++
				if count.good/count.total >= threshold.GetThreshold() {
					result.good++
				}
			}
		}
		return result, nil
	}
	if bounds != nil {
		filter = bounds.GetTimeSeries()
	}
	if filter == "" {
		return sliCounts{}, status.Error(codes.InvalidArgument, "The SLO needs a windows-based SLI definition.")
	}
	series, err := read(filter, start, end)
	if err != nil {
		return sliCounts{}, err
	}
	type windowValue struct {
		sum  float64
		n    int
		good bool
	}
	values := map[time.Time]windowValue{}
	for _, ts := range series {
		for _, point := range ts.Points {
			at := point.GetInterval().GetEndTime().AsTime()
			if !at.After(start) || at.After(end) {
				continue
			}
			bucket := at.Add(-time.Nanosecond).Truncate(window).Add(window)
			if bucket.After(end) {
				continue
			}
			value, ok := numeric(point.GetValue())
			if !ok {
				continue
			}
			entry := values[bucket]
			entry.sum += value
			entry.n++
			entry.good = entry.good || point.GetValue().GetBoolValue()
			values[bucket] = entry
		}
	}
	result := sliCounts{total: float64(len(values))}
	for _, entry := range values {
		if bounds != nil {
			value := entry.sum
			if mean {
				value /= float64(entry.n)
			}
			entry.good = inSLIRange(value, bounds.Range)
		}
		if entry.good {
			result.good++
		}
	}
	return result, nil
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func sloPeriodStart(o *monitoringpb.ServiceLevelObjective, end time.Time) time.Time {
	at := end.UTC()
	switch o.GetCalendarPeriod().String() {
	case "DAY":
		return at.Truncate(24 * time.Hour)
	case "WEEK":
		return at.Truncate(24*time.Hour).AddDate(0, 0, -(int(at.Weekday())+6)%7)
	case "MONTH":
		return time.Date(at.Year(), at.Month(), 1, 0, 0, 0, 0, time.UTC)
	case "QUARTER":
		return time.Date(at.Year(), (at.Month()-1)/3*3+1, 1, 0, 0, 0, 0, time.UTC)
	case "YEAR":
		return time.Date(at.Year(), 1, 1, 0, 0, 0, 0, time.UTC)
	default:
		return end.Add(-o.GetRollingPeriod().AsDuration())
	}
}

func sloCalendarEnd(o *monitoringpb.ServiceLevelObjective, start time.Time) time.Time {
	switch o.GetCalendarPeriod().String() {
	case "DAY":
		return start.AddDate(0, 0, 1)
	case "WEEK":
		return start.AddDate(0, 0, 7)
	case "MONTH":
		return start.AddDate(0, 1, 0)
	case "QUARTER":
		return start.AddDate(0, 3, 0)
	case "YEAR":
		return start.AddDate(1, 0, 0)
	default:
		return start
	}
}

func basicRunSLI(run *monitoringpb.Service_CloudRun, basic *monitoringpb.BasicSli) (*monitoringpb.RequestBasedSli, error) {
	if run == nil {
		return nil, status.Error(codes.Unimplemented, "Basic SLIs are available for Cloud Run services.")
	}
	if len(basic.GetMethod()) > 0 {
		return nil, status.Error(codes.InvalidArgument, "Cloud Run basic SLIs do not support breaking down by method.")
	}
	base := fmt.Sprintf("resource.type=\"cloud_run_revision\" AND resource.labels.service_name=%q", run.ServiceName)
	if run.Location != "" {
		base += fmt.Sprintf(" AND resource.labels.location=%q", run.Location)
	}
	for _, filter := range []struct {
		label  string
		values []string
	}{
		{"resource.labels.location", basic.GetLocation()}, {"resource.labels.revision_name", basic.GetVersion()},
	} {
		if len(filter.values) != 0 {
			quoted := make([]string, len(filter.values))
			for i, value := range filter.values {
				quoted[i] = strconv.Quote(value)
			}
			base += " AND " + filter.label + "=one_of(" + strings.Join(quoted, ",") + ")"
		}
	}
	if latency := basic.GetLatency(); latency != nil {
		filter := base + ` AND metric.type="run.googleapis.com/request_latencies"`
		return &monitoringpb.RequestBasedSli{Method: &monitoringpb.RequestBasedSli_DistributionCut{
			DistributionCut: &monitoringpb.DistributionCut{DistributionFilter: filter, Range: &monitoringpb.Range{Min: 0, Max: float64(latency.GetThreshold().AsDuration()) / float64(time.Millisecond)}},
		}}, nil
	}
	filter := base + ` AND metric.type="run.googleapis.com/request_count" AND metric.labels.response_code_class!="4xx"`
	return &monitoringpb.RequestBasedSli{Method: &monitoringpb.RequestBasedSli_GoodTotalRatio{
		GoodTotalRatio: &monitoringpb.TimeSeriesRatio{TotalServiceFilter: filter, BadServiceFilter: filter + ` AND metric.labels.response_code_class="5xx"`},
	}}, nil
}

func (s *Service) querySLO(project string, selector []string, aggs []*monitoringpb.Aggregation, start, end time.Time) ([]*monitoringpb.TimeSeries, error) {
	mode, name, lookback := selector[1], selector[2], selector[3]
	period := defaultPeriod
	for _, aggregation := range aggs {
		if aggregation.GetAlignmentPeriod().AsDuration() > 0 {
			period = aggregation.GetAlignmentPeriod().AsDuration()
			break
		}
	}
	burnWindow := period
	if mode == "burn_rate" && lookback == "" {
		return nil, status.Error(codes.InvalidArgument, "A burn-rate selector requires a lookback period.")
	}
	if lookback != "" {
		var err error
		burnWindow, err = promStep(lookback)
		if mode != "burn_rate" || err != nil || burnWindow <= 0 {
			return nil, status.Error(codes.InvalidArgument, "Invalid SLO burn-rate lookback period.")
		}
	}
	s.mu.Lock()
	source, objective, err := s.getSLOLocked(name)
	var service monitoringpb.Service
	if err == nil && objective.GetServiceLevelIndicator().GetBasicSli() != nil {
		parent, _, _ := strings.Cut(name, "/serviceLevelObjectives/")
		_, err = s.getLocked(source, kindService, parent, &service)
	}
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	projects, err := s.scopedProjects(project)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(projects, source) {
		return nil, notFound("SLO", name)
	}
	indicator := objective.GetServiceLevelIndicator()
	request := indicator.GetRequestBased()
	if basic := indicator.GetBasicSli(); basic != nil {
		request, err = basicRunSLI(service.GetCloudRun(), basic)
		if err != nil {
			return nil, err
		}
	}

	cache := map[string][]*monitoringpb.TimeSeries{}
	earliest := minTime(start.Add(-max(period, burnWindow)), sloPeriodStart(objective, start))
	earliest = maxTime(earliest, end.Add(-retention))
	read := func(raw string, from, to time.Time) ([]*monitoringpb.TimeSeries, error) {
		all, ok := cache[raw]
		if !ok {
			filter, err := logging.ParseFilter(raw)
			if err != nil {
				return nil, err
			}
			all, err = s.query(source, raw, filter, nil, earliest.Add(-defaultPeriod), end)
			if err != nil {
				return nil, err
			}
			cache[raw] = all
		}
		series := make([]*monitoringpb.TimeSeries, 0, len(all))
		for _, ts := range all {
			first := sort.Search(len(ts.Points), func(i int) bool {
				return !ts.Points[i].GetInterval().GetEndTime().AsTime().After(to)
			})
			last := first + sort.Search(len(ts.Points)-first, func(i int) bool {
				return !ts.Points[first+i].GetInterval().GetEndTime().AsTime().After(from)
			})
			// Include the previous point for cumulative delta computation.
			if last < len(ts.Points) && ts.MetricKind == metric.MetricDescriptor_CUMULATIVE {
				last++
			}
			if first < last {
				series = append(series, &monitoringpb.TimeSeries{MetricKind: ts.MetricKind, Points: ts.Points[first:last]})
			}
		}
		return series, nil
	}

	ts := &monitoringpb.TimeSeries{
		Metric:     &metric.Metric{Type: "monitoring.googleapis.com/slo/" + mode, Labels: map[string]string{"slo_name": name}},
		Resource:   &monitoredres.MonitoredResource{Type: "global", Labels: map[string]string{"project_id": source}},
		MetricKind: metric.MetricDescriptor_GAUGE, ValueType: metric.MetricDescriptor_DOUBLE,
	}
	for at, n := end, 0; !at.Before(start) && n < 100000; at, n = at.Add(-period), n+1 {
		from := at.Add(-period)
		switch mode {
		case "compliance", "budget_fraction":
			from = sloPeriodStart(objective, at)
		case "burn_rate":
			from = at.Add(-burnWindow)
		}
		var units sliCounts
		if windows := indicator.GetWindowsBased(); windows != nil {
			units, err = windowsSLI(windows, read, from, at)
		} else {
			units, err = requestSLI(request, read, from, at)
		}
		if err != nil {
			return nil, err
		}
		if units.total <= 0 {
			continue
		}
		value := units.good / units.total
		if mode == "burn_rate" || mode == "budget_fraction" {
			value = (1 - value) / (1 - objective.Goal)
			if mode == "budget_fraction" {
				if periodEnd := sloCalendarEnd(objective, from); periodEnd.After(from) {
					value *= at.Sub(from).Seconds() / periodEnd.Sub(from).Seconds()
				}
				value = 1 - value
			}
		}
		ts.Points = append(ts.Points, &monitoringpb.Point{Interval: &monitoringpb.TimeInterval{EndTime: timestamppb.New(at)}, Value: doubleValue(value)})
	}
	return []*monitoringpb.TimeSeries{ts}, nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
