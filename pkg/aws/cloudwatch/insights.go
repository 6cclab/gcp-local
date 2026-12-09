package cloudwatch

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type insightDefinition struct {
	Schema struct {
		Name    string
		Version int
	}
	LogGroupNames []string
	LogFormat     string
	Fields        map[string]string
	AggregateOn   string
	Contribution  struct {
		Keys    []string
		ValueOf string
		Filters []insightFilter
	}
}

type insightFilter struct {
	Match                                      string
	In, NotIn, StartsWith                      []string
	GreaterThan, LessThan, EqualTo, NotEqualTo *float64
	IsPresent                                  *bool
}

type insightReportInput struct {
	RuleName            string
	StartTime, EndTime  *protocol.Time
	Period              int32
	MaxContributorCount *int32
	Metrics             []string
	OrderBy             string
}

type insightPoint struct {
	Timestamp                                                                            *protocol.Time
	UniqueContributors, MaxContributorValue, SampleCount, Sum, Minimum, Maximum, Average *float64
}

type contributorPoint struct {
	Timestamp        *protocol.Time
	ApproximateValue float64
}

type insightContributor struct {
	Keys                      []string
	ApproximateAggregateValue float64
	Datapoints                []contributorPoint
}

type insightReport struct {
	KeyLabels              []string
	AggregationStatistic   string
	AggregateValue         float64
	ApproximateUniqueCount int64
	Contributors           []insightContributor
	MetricDatapoints       []insightPoint
}

var insightMetrics = []string{"UniqueContributors", "MaxContributorValue", "SampleCount", "Sum", "Minimum", "Maximum", "Average"}

func parseInsightDefinition(body string) (insightDefinition, error) {
	var d insightDefinition
	err := json.Unmarshal([]byte(body), &d)
	if err != nil || d.Schema.Name != "CloudWatchLogRule" || d.Schema.Version != 1 ||
		!slices.Contains([]string{"JSON", "CLF"}, d.LogFormat) || len(d.LogGroupNames) == 0 ||
		len(d.Contribution.Keys) == 0 || len(d.Contribution.Keys) > 4 || len(d.Contribution.Filters) > 4 ||
		!slices.Contains([]string{"Count", "Sum"}, d.AggregateOn) {
		return d, protocol.Invalid("Invalid RuleDefinition.")
	}
	for _, f := range d.Contribution.Filters {
		operators := 0
		for _, configured := range []bool{f.In != nil, f.NotIn != nil, f.StartsWith != nil, f.GreaterThan != nil, f.LessThan != nil, f.EqualTo != nil, f.NotEqualTo != nil, f.IsPresent != nil} {
			if configured {
				operators++
			}
		}
		if f.Match == "" || operators != 1 {
			return d, protocol.Invalid("Each filter must specify Match and one operator.")
		}
	}
	return d, nil
}

var clfField = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|\[[^\]]*\]|[^\s]+`)
var insightPathPart = regexp.MustCompile(`[^.\[\]]+`)

func (d insightDefinition) logFields(message string) func(string) any {
	if d.LogFormat == "CLF" {
		values := clfField.FindAllString(message, -1)
		return func(field string) any {
			for index, label := range d.Fields {
				if label == field {
					field = index
					break
				}
			}
			i, err := strconv.Atoi(field)
			if err != nil || i < 1 || i > len(values) {
				return nil
			}
			return strings.Trim(values[i-1], `"[]`)
		}
	}
	var doc map[string]any
	if json.Unmarshal([]byte(message), &doc) != nil {
		doc = nil
	}
	return func(field string) any {
		if !strings.HasPrefix(field, "$.") {
			return nil
		}
		var v any = doc
		for _, part := range insightPathPart.FindAllString(field[2:], -1) {
			switch node := v.(type) {
			case map[string]any:
				v = node[part]
			case []any:
				i, err := strconv.Atoi(part)
				if err != nil || i < 0 || i >= len(node) {
					return nil
				}
				v = node[i]
			default:
				return nil
			}
		}
		return v
	}
}

func insightString(v any) (string, bool) {
	switch v := v.(type) {
	case string:
		return v, true
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64), true
	case bool:
		return strconv.FormatBool(v), true
	default:
		return "", false
	}
}

func insightNumber(v any) (float64, bool) {
	if num, ok := v.(float64); ok {
		return num, true
	}
	if str, ok := v.(string); ok {
		num, err := strconv.ParseFloat(str, 64)
		return num, err == nil && !math.IsInf(num, 0) && !math.IsNaN(num)
	}
	return 0, false
}

func (f insightFilter) matches(v any) bool {
	if f.IsPresent != nil {
		return (v != nil) == *f.IsPresent
	}
	if v == nil {
		return false
	}
	text, textOK := insightString(v)
	switch {
	case f.In != nil:
		return textOK && slices.Contains(f.In, text)
	case f.NotIn != nil:
		return textOK && !slices.Contains(f.NotIn, text)
	case f.StartsWith != nil:
		return textOK && slices.ContainsFunc(f.StartsWith, func(pre string) bool { return strings.HasPrefix(text, pre) })
	}
	n, ok := insightNumber(v)
	if !ok {
		return false
	}
	switch {
	case f.GreaterThan != nil:
		return n > *f.GreaterThan
	case f.LessThan != nil:
		return n < *f.LessThan
	case f.EqualTo != nil:
		return n == *f.EqualTo
	case f.NotEqualTo != nil:
		return n != *f.NotEqualTo
	}
	return false
}

type insightBucket struct {
	contributors                map[string]float64
	count, sum, lowest, highest float64
}

func (b *insightBucket) add(key string, v float64) {
	if b.count == 0 {
		b.lowest, b.highest = v, v
	}
	b.count++
	b.sum += v
	b.lowest, b.highest = min(b.lowest, v), max(b.highest, v)
	b.contributors[key] += v
}

func insightReportFor(d insightDefinition, in *insightReportInput, events []awslocal.LogEvent) insightReport {
	out := insightReport{KeyLabels: d.Contribution.Keys, AggregationStatistic: strings.ToUpper(d.AggregateOn)}
	buckets := map[int64]*insightBucket{}
	contributors := map[string]*insightContributor{}
	for _, event := range events {
		if event.Timestamp.Before(in.StartTime.Time) || !event.Timestamp.Before(in.EndTime.Time) || !slices.ContainsFunc(d.LogGroupNames, func(name string) bool {
			prefix, wildcard := strings.CutSuffix(name, "*")
			return name == event.Group || wildcard && strings.HasPrefix(event.Group, prefix)
		}) {
			continue
		}
		fields := d.logFields(event.Message)
		if slices.ContainsFunc(d.Contribution.Filters, func(f insightFilter) bool { return !f.matches(fields(f.Match)) }) {
			continue
		}
		keys := make([]string, 0, len(d.Contribution.Keys))
		for _, field := range d.Contribution.Keys {
			v, ok := insightString(fields(field))
			if !ok {
				break
			}
			keys = append(keys, v)
		}
		if len(keys) != len(d.Contribution.Keys) {
			continue
		}
		v := 1.0
		if d.AggregateOn == "Sum" && d.Contribution.ValueOf != "" {
			var ok bool
			v, ok = insightNumber(fields(d.Contribution.ValueOf))
			if !ok {
				continue
			}
		}
		encoded, _ := json.Marshal(keys)
		key := string(encoded)
		if contributors[key] == nil {
			contributors[key] = &insightContributor{Keys: keys}
		}
		contributors[key].ApproximateAggregateValue += v
		out.AggregateValue += v
		ts := event.Timestamp.Truncate(time.Duration(in.Period) * time.Second).UnixMilli()
		if buckets[ts] == nil {
			buckets[ts] = &insightBucket{contributors: map[string]float64{}}
		}
		buckets[ts].add(key, v)
	}
	times := make([]int64, 0, len(buckets))
	for ts := range buckets {
		times = append(times, ts)
	}
	slices.Sort(times)
	maxima := map[string]float64{}
	for _, ts := range times {
		b := buckets[ts]
		t := protocol.TimePtr(time.UnixMilli(ts))
		top := math.Inf(-1)
		for key, v := range b.contributors {
			c := contributors[key]
			if len(c.Datapoints) == 0 || v > maxima[key] {
				maxima[key] = v
			}
			c.Datapoints = append(c.Datapoints, contributorPoint{t, v})
			top = max(top, v)
		}
		p := insightPoint{Timestamp: t}
		for _, metric := range in.Metrics {
			switch metric {
			case "UniqueContributors":
				p.UniqueContributors = ptr(float64(len(b.contributors)))
			case "MaxContributorValue":
				p.MaxContributorValue = ptr(top)
			case "SampleCount":
				p.SampleCount = ptr(b.count)
			case "Sum":
				p.Sum = ptr(b.sum)
			case "Minimum":
				p.Minimum = ptr(b.lowest)
			case "Maximum":
				p.Maximum = ptr(b.highest)
			case "Average":
				p.Average = ptr(b.sum / b.count)
			}
		}
		out.MetricDatapoints = append(out.MetricDatapoints, p)
	}
	out.ApproximateUniqueCount = int64(len(contributors))
	ranked := make([]string, 0, len(contributors))
	for key := range contributors {
		ranked = append(ranked, key)
	}
	slices.SortFunc(ranked, func(a, b string) int {
		x, y := contributors[a].ApproximateAggregateValue, contributors[b].ApproximateAggregateValue
		if in.OrderBy == "Maximum" {
			x, y = maxima[a], maxima[b]
		}
		if x > y {
			return -1
		}
		if x < y {
			return 1
		}
		return strings.Compare(a, b)
	})
	limit := 10
	if in.MaxContributorCount != nil {
		limit = int(*in.MaxContributorCount)
	}
	for _, key := range ranked[:min(limit, len(ranked))] {
		out.Contributors = append(out.Contributors, *contributors[key])
	}
	return out
}

func (s *Service) SetLogEventReader(reader awslocal.LogEventReader) { s.logs = reader }

func (s *Service) getInsightRuleReport(ctx context.Context, in *insightReportInput) (*insightReport, error) {
	db, region, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	return s.insightReport(ctx, db, protocol.CallerFrom(ctx).Account, region, in)
}

func (s *Service) insightReport(ctx context.Context, db *sql.DB, account, region string, in *insightReportInput) (*insightReport, error) {
	if err := timeRange(in.StartTime, in.EndTime); err != nil {
		return nil, err
	}
	if in.Period < 1 || in.MaxContributorCount != nil && (*in.MaxContributorCount < 1 || *in.MaxContributorCount > 100) ||
		in.OrderBy != "" && in.OrderBy != "Sum" && in.OrderBy != "Maximum" {
		return nil, protocol.Invalid("Invalid Period, OrderBy or MaxContributorCount.")
	}
	for _, metric := range in.Metrics {
		if !slices.Contains(insightMetrics, metric) {
			return nil, protocol.Invalid("Invalid metric %s.", metric)
		}
	}
	rule, found, err := getObject[InsightRule](ctx, db, region, ruleKind, in.RuleName)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, protocol.Errorf(404, "ResourceNotFoundException", "Insight rule %s does not exist.", in.RuleName)
	}
	def, err := parseInsightDefinition(rule.Definition)
	if err != nil {
		return nil, err
	}
	var events []awslocal.LogEvent
	if strings.EqualFold(rule.State, "enabled") && s.logs != nil {
		err = s.logs.ReadLogEvents(ctx, account, region, in.StartTime.Time, in.EndTime.Time, func(event awslocal.LogEvent) { events = append(events, event) })
		if err != nil {
			return nil, err
		}
	}
	report := insightReportFor(def, in, events)
	return &report, nil
}

func (s *Service) insightLine(ctx context.Context, db *sql.DB, region, rule, metric string, p int32, start, end time.Time) (series, error) {
	in := &insightReportInput{RuleName: rule, Period: p, StartTime: protocol.TimePtr(start), EndTime: protocol.TimePtr(end), Metrics: []string{metric}}
	if err := protocol.Authorize(ctx, "GetInsightRuleReport", in); err != nil {
		return nil, err
	}
	report, err := s.insightReport(ctx, db, protocol.CallerFrom(ctx).Account, region, in)
	if err != nil {
		return nil, err
	}
	out := series{}
	for _, point := range report.MetricDatapoints {
		values := map[string]*float64{"UniqueContributors": point.UniqueContributors, "MaxContributorValue": point.MaxContributorValue, "SampleCount": point.SampleCount, "Sum": point.Sum, "Minimum": point.Minimum, "Maximum": point.Maximum, "Average": point.Average}
		out[point.Timestamp.UnixMilli()] = value(values[metric])
	}
	return out, nil
}
