package monitoring

import (
	"database/sql"
	"maps"
	"strings"
	"time"

	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/genproto/googleapis/api/distribution"
	"google.golang.org/genproto/googleapis/api/label"
	"google.golang.org/genproto/googleapis/api/metric"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

type serviceMetric struct {
	kind         metric.MetricDescriptor_MetricKind
	valueType    metric.MetricDescriptor_ValueType
	unit         string
	resourceType string
	labels       string
}

const delta = metric.MetricDescriptor_DELTA
const gaugeMetric = metric.MetricDescriptor_GAUGE
const integerMetric = metric.MetricDescriptor_INT64
const distributionMetric = metric.MetricDescriptor_DISTRIBUTION

var serviceMetrics = map[string]serviceMetric{
	"run.googleapis.com/request_count":                              {delta, integerMetric, "1", "cloud_run_revision", "response_code response_code_class route"},
	"run.googleapis.com/request_latencies":                          {delta, distributionMetric, "ms", "cloud_run_revision", "response_code response_code_class route"},
	"run.googleapis.com/container/instance_count":                   {gaugeMetric, integerMetric, "1", "cloud_run_revision", "state"},
	"cloudfunctions.googleapis.com/function/execution_count":        {delta, integerMetric, "1", "cloud_function", "memory status trigger_type"},
	"cloudfunctions.googleapis.com/function/execution_times":        {delta, distributionMetric, "ns", "cloud_function", "memory status trigger_type"},
	"pubsub.googleapis.com/topic/send_message_operation_count":      {delta, integerMetric, "1", "pubsub_topic", "response_code"},
	"pubsub.googleapis.com/subscription/num_undelivered_messages":   {gaugeMetric, integerMetric, "1", "pubsub_subscription", ""},
	"pubsub.googleapis.com/subscription/oldest_unacked_message_age": {gaugeMetric, integerMetric, "s", "pubsub_subscription", ""},
	"cloudtasks.googleapis.com/queue/depth":                         {gaugeMetric, integerMetric, "1", "cloud_tasks_queue", ""},
	"storage.googleapis.com/api/request_count":                      {delta, integerMetric, "1", "gcs_bucket", "method response_code"},
	"loadbalancing.googleapis.com/https/request_count":              {delta, integerMetric, "1", "https_lb_rule", "protocol response_code response_code_class load_balancing_scheme proxy_continent cache_result client_country"},
}

func serviceMetricDescriptor(project, name string, spec serviceMetric) *metric.MetricDescriptor {
	d := &metric.MetricDescriptor{Name: descriptorName(project, name), Type: name, MetricKind: spec.kind,
		ValueType: spec.valueType, Unit: spec.unit, MonitoredResourceTypes: []string{spec.resourceType}}
	for _, key := range strings.Fields(spec.labels) {
		valueType := label.LabelDescriptor_STRING
		if spec.resourceType == "https_lb_rule" && (key == "response_code" || key == "response_code_class") {
			valueType = label.LabelDescriptor_INT64
		}
		d.Labels = append(d.Labels, &label.LabelDescriptor{Key: key, ValueType: valueType})
	}
	return d
}

func (s *Service) Record(samples ...gcplocal.ServiceMetric) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opts.Now()
	for _, observed := range samples {
		spec, ok := serviceMetrics[observed.Type]
		if !ok || s.ctx.Err() != nil {
			continue
		}
		db, err := s.db(observed.Project)
		if err != nil {
			continue
		}
		s.purgeLocked(observed.Project, db)
		s.recordLocked(db, observed, spec, now)
	}
}

func (s *Service) recordLocked(db *sql.DB, observed gcplocal.ServiceMetric, spec serviceMetric, now time.Time) {
	resourceLabels := map[string]string{}
	maps.Copy(resourceLabels, observed.ResourceLabels)
	resourceLabels["project_id"] = observed.Project
	ts := &monitoringpb.TimeSeries{
		Metric:     &metric.Metric{Type: observed.Type, Labels: observed.Labels},
		Resource:   &monitoredres.MonitoredResource{Type: observed.ResourceType, Labels: resourceLabels},
		MetricKind: spec.kind, Unit: spec.unit,
	}
	key := seriesKey(ts.Metric, ts.Resource)
	value := intValue(int64(observed.Value))
	if spec.valueType == distributionMetric {
		bucket := &distribution.Distribution_BucketOptions{Options: &distribution.Distribution_BucketOptions_ExponentialBuckets{
			ExponentialBuckets: &distribution.Distribution_BucketOptions_Exponential{NumFiniteBuckets: 100, GrowthFactor: 1.3, Scale: 1},
		}}
		value = &monitoringpb.TypedValue{Value: &monitoringpb.TypedValue_DistributionValue{
			DistributionValue: newDistribution([]float64{observed.Value}, bucket),
		}}
	}
	var lastEnd, id int64
	err := db.QueryRow(`SELECT id,last_end FROM monitoring_series WHERE key=?`, key).Scan(&id, &lastEnd)
	if err != nil && err != sql.ErrNoRows {
		return
	}
	stamp := now.UnixNano()
	point := &monitoringpb.Point{Value: value, Interval: &monitoringpb.TimeInterval{EndTime: timestamppb.New(now)}}
	if id != 0 && stamp <= lastEnd {
		var raw []byte
		if err := db.QueryRow(`SELECT point FROM monitoring_points WHERE series=? AND end_ts=?`, id, lastEnd).Scan(&raw); err != nil {
			return
		}
		var old monitoringpb.Point
		if proto.Unmarshal(raw, &old) != nil {
			return
		}
		if spec.kind == delta {
			if spec.valueType == distributionMetric {
				value.Value = &monitoringpb.TypedValue_DistributionValue{DistributionValue: mergeDistributions(
					[]*distribution.Distribution{old.Value.GetDistributionValue(), value.GetDistributionValue()})}
			} else {
				value = intValue(old.Value.GetInt64Value() + value.GetInt64Value())
			}
		}
		old.Value = value
		raw, _ = proto.Marshal(&old)
		_, _ = db.Exec(`UPDATE monitoring_points SET point=? WHERE series=? AND end_ts=?`, raw, id, lastEnd)
		return
	}
	if spec.kind == delta {
		begin := now.Add(-time.Nanosecond)
		if id != 0 {
			begin = maxTime(now.Add(-time.Minute), time.Unix(0, lastEnd))
		}
		point.Interval.StartTime = timestamppb.New(begin)
	}
	ts.Points = []*monitoringpb.Point{point}
	_ = s.writePointLocked(observed.Project, db, key, ts, true)
}

// AddSampler registers a snapshot source read before uptime and alert evaluation.
func (s *Service) AddSampler(sample func() []gcplocal.ServiceMetric) {
	s.tickMu.Lock()
	defer s.tickMu.Unlock()
	s.samplers = append(s.samplers, sample)
}
