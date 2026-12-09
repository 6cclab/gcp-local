package cloudwatch

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

const streamCursorKind = "metric-stream-cursor"

type streamPoint struct {
	Stream     string             `json:"metric_stream_name"`
	Account    string             `json:"account_id"`
	Region     string             `json:"region"`
	Namespace  string             `json:"namespace"`
	Name       string             `json:"metric_name"`
	Dimensions map[string]string  `json:"dimensions"`
	Timestamp  int64              `json:"timestamp"`
	Value      map[string]float64 `json:"value"`
	Unit       string             `json:"unit"`
}

func streamMatches(filters []MetricStreamFilter, namespace, name string) bool {
	return slices.ContainsFunc(filters, func(f MetricStreamFilter) bool {
		return f.Namespace == namespace && (len(f.MetricNames) == 0 || slices.Contains(f.MetricNames, name))
	})
}

func (s *Service) tickStreams(ctx context.Context, db *sql.DB, account string, now time.Time) {
	if s.targets == nil {
		return
	}
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	end := now.Truncate(time.Minute)
	streams, err := objects[GetMetricStreamOutput](ctx, db, "", streamKind)
	if err != nil {
		return
	}
	for _, item := range streams {
		st := item.data
		if !strings.EqualFold(st.State, "running") {
			continue
		}
		start, _, err := getObject[time.Time](ctx, db, item.region, streamCursorKind, item.name)
		if err != nil {
			continue
		}
		if st.LastUpdateDate != nil {
			start = maxTime(start, st.LastUpdateDate.Truncate(time.Minute))
		}
		start = maxTime(start, now.Add(-retention).Truncate(time.Minute))
		if !start.Before(end) {
			continue
		}
		if err := s.sendStreamRange(ctx, db, st, account, item.region, start, end); err == nil {
			_ = putObject(ctx, db, item.region, streamCursorKind, item.name, end)
		}
	}
}

func (s *Service) sendStreamRange(ctx context.Context, db *sql.DB, st GetMetricStreamOutput, account, region string, start, end time.Time) error {
	metrics, err := metricsList(ctx, db, region, "", "", start)
	if err != nil {
		return err
	}
	const maxFirehoseRecord = 1000 * 1024
	var record []byte
	flush := func() error {
		if len(record) == 0 {
			return nil
		}
		err := s.targets.Send(ctx, st.FirehoseArn, awslocal.Message{Body: record, Source: st.Arn, RoleARN: st.RoleArn})
		record = nil
		return err
	}
	for _, metric := range metrics {
		ns, name := metric.Namespace, metric.MetricName
		if len(st.IncludeFilters) > 0 && !streamMatches(st.IncludeFilters, ns, name) || streamMatches(st.ExcludeFilters, ns, name) {
			continue
		}
		samples, err := readMetric(ctx, db, region, metric, "", start, end, 60)
		if err != nil {
			return err
		}
		dims := make(map[string]string, len(metric.Dimensions))
		for _, d := range metric.Dimensions {
			dims[d.Name] = d.Value
		}
		aggregates := buckets(samples, 60, start, true)
		keys := slices.Collect(maps.Keys(aggregates))
		slices.SortFunc(keys, func(a, b bucket) int {
			if a.ts != b.ts {
				return cmp.Compare(a.ts, b.ts)
			}
			return strings.Compare(a.unit, b.unit)
		})
		for _, b := range keys {
			a := aggregates[b]
			stats := map[string]float64{"min": a.Min, "max": a.Max, "sum": a.Sum, "count": a.Count}
			for _, c := range st.StatisticsConfigurations {
				if slices.Contains(c.IncludeMetrics, MetricStreamStatisticsMetric{Namespace: ns, MetricName: name}) {
					for _, stat := range c.AdditionalStatistics {
						if v, ok := extendedStreamStatistic(a, stat); ok {
							stats[stat] = v
						}
					}
				}
			}
			unit := b.unit
			if unit == "" {
				unit = "None"
			}
			p := streamPoint{st.Name, account, region, ns, name, dims, b.ts, stats, unit}
			var body []byte
			if st.OutputFormat == "json" {
				body, err = json.Marshal(p)
				if err != nil {
					return err
				}
				body = append(body, '\n')
			} else {
				body, err = p.otlp(st.Arn, st.OutputFormat == "opentelemetry0.7")
				if err != nil {
					return err
				}
			}
			if len(record)+len(body) > maxFirehoseRecord {
				if err := flush(); err != nil {
					return err
				}
			}
			record = append(record, body...)
		}
	}
	return flush()
}

// The versions share the summary message fields. Legacy data points use
// StringKeyValue labels in field 1, reserved in the 1.0.0 schema.
func (p streamPoint) otlp(arn string, legacy bool) ([]byte, error) {
	text := func(key, value string) *commonpb.KeyValue {
		return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: value}}}
	}
	resource := &resourcepb.Resource{Attributes: []*commonpb.KeyValue{
		text("cloud.provider", "aws"), text("cloud.account.id", p.Account), text("cloud.region", p.Region), text("aws.exporter.arn", arn),
	}}
	start := time.UnixMilli(p.Timestamp)
	point := &metricspb.SummaryDataPoint{StartTimeUnixNano: uint64(start.UnixNano()), TimeUnixNano: uint64(start.Add(time.Minute).UnixNano()),
		Count: uint64(p.Value["count"]), Sum: p.Value["sum"]}
	quantiles := map[float64]float64{0: p.Value["min"], 1: p.Value["max"]}
	for stat, v := range p.Value {
		if q, ok := percentile(stat); ok && q > 0 && q < 100 {
			quantiles[q/100] = v
		}
	}
	for q, v := range quantiles {
		point.QuantileValues = append(point.QuantileValues, &metricspb.SummaryDataPoint_ValueAtQuantile{Quantile: q, Value: v})
	}
	slices.SortFunc(point.QuantileValues, func(a, b *metricspb.SummaryDataPoint_ValueAtQuantile) int {
		return cmp.Compare(a.Quantile, b.Quantile)
	})
	var dimensions []*commonpb.KeyValue
	for k, v := range p.Dimensions {
		dimensions = append(dimensions, text(k, v))
	}
	slices.SortFunc(dimensions, func(a, b *commonpb.KeyValue) int { return strings.Compare(a.Key, b.Key) })
	attrs := []*commonpb.KeyValue{text("Namespace", p.Namespace), text("MetricName", p.Name)}
	if legacy {
		var labels []byte
		for _, attr := range append(attrs, dimensions...) {
			pair := wireBytes(nil, 1, []byte(attr.Key))
			pair = wireBytes(pair, 2, []byte(attr.Value.GetStringValue()))
			labels = wireBytes(labels, 1, pair)
		}
		point.ProtoReflect().SetUnknown(labels)
	} else {
		point.Attributes = append(attrs, &commonpb.KeyValue{Key: "Dimensions", Value: &commonpb.AnyValue{
			Value: &commonpb.AnyValue_KvlistValue{KvlistValue: &commonpb.KeyValueList{Values: dimensions}},
		}})
	}
	metric := &metricspb.Metric{Name: "amazonaws.com/" + p.Namespace + "/" + p.Name, Unit: otlpUnit(p.Unit),
		Data: &metricspb.Metric_Summary{Summary: &metricspb.Summary{DataPoints: []*metricspb.SummaryDataPoint{point}}}}
	payload, err := proto.Marshal(&metricspb.ResourceMetrics{Resource: resource, ScopeMetrics: []*metricspb.ScopeMetrics{{Metrics: []*metricspb.Metric{metric}}}})
	if err != nil {
		return nil, err
	}
	// ExportMetricsServiceRequest.resource_metrics is a repeated field 1.
	return protowire.AppendBytes(nil, wireBytes(nil, 1, payload)), nil
}

func otlpUnit(unit string) string {
	if numerator, denominator, ok := strings.Cut(unit, "/"); ok {
		return otlpUnit(numerator) + "/" + otlpUnit(denominator)
	}
	if translated, ok := map[string]string{"Seconds": "s", "Second": "s", "Microseconds": "us", "Milliseconds": "ms", "Bytes": "By", "Kilobytes": "kBy", "Megabytes": "MBy", "Gigabytes": "GBy", "Terabytes": "TBy", "Bits": "bit", "Kilobits": "kbit", "Megabits": "MBit", "Gigabits": "GBit", "Terabits": "Tbit", "Percent": "%", "Count": "{Count}"}[unit]; ok {
		return translated
	}
	return "1"
}

func wireBytes(dst []byte, field protowire.Number, value []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(dst, field, protowire.BytesType), value)
}
