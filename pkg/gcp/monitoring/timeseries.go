package monitoring

import (
	"context"
	"database/sql"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/genproto/googleapis/api/label"
	"google.golang.org/genproto/googleapis/api/metric"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/logging"
)

// ---- Metric descriptors ----

func descriptorName(project, metricType string) string {
	return "projects/" + project + "/metricDescriptors/" + metricType
}

// logDescriptorsLocked are the descriptors of a project's log-based
// metrics.
func (s *Service) logDescriptors(project string) []*metric.MetricDescriptor {
	if s.opts.Logs == nil {
		return nil
	}
	resp, err := s.opts.Logs.ListLogMetrics(context.Background(), &loggingpb.ListLogMetricsRequest{Parent: "projects/" + project})
	if err != nil {
		return nil
	}
	var out []*metric.MetricDescriptor
	for _, m := range resp.Metrics {
		if d := m.GetMetricDescriptor(); d != nil {
			d = proto.Clone(d).(*metric.MetricDescriptor)
			d.Name = descriptorName(project, d.Type)
			for k := range m.LabelExtractors {
				if !hasLabel(d, k) {
					d.Labels = append(d.Labels, &label.LabelDescriptor{Key: k, ValueType: label.LabelDescriptor_STRING})
				}
			}
			out = append(out, d)
		}
	}
	return out
}

func hasLabel(d *metric.MetricDescriptor, key string) bool {
	for _, l := range d.Labels {
		if l.Key == key {
			return true
		}
	}
	return false
}

func (s *Service) CreateMetricDescriptor(_ context.Context, r *monitoringpb.CreateMetricDescriptorRequest) (*metric.MetricDescriptor, error) {
	project, err := parseProject(r.Name)
	if err != nil {
		return nil, err
	}
	d := proto.Clone(r.GetMetricDescriptor()).(*metric.MetricDescriptor)
	if d == nil || !writable(d.Type) {
		return nil, status.Errorf(codes.InvalidArgument, "Metric types you create start with %s; %q doesn't.", strings.Join(writablePrefixes, ", "), d.GetType())
	}
	switch d.MetricKind {
	case metric.MetricDescriptor_GAUGE, metric.MetricDescriptor_CUMULATIVE, metric.MetricDescriptor_DELTA:
	default:
		return nil, status.Errorf(codes.InvalidArgument, "A custom metric must be GAUGE, DELTA or CUMULATIVE, not %s.", d.MetricKind)
	}
	if d.ValueType == metric.MetricDescriptor_VALUE_TYPE_UNSPECIFIED {
		return nil, status.Error(codes.InvalidArgument, "A metric descriptor needs a value_type.")
	}
	d.Name = descriptorName(project, d.Type)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.putLocked(project, kindDescriptor, d.Type, d); err != nil {
		return nil, err
	}
	return d, s.deleteLocked(project, kindAuto, d.Type)
}

func (s *Service) GetMetricDescriptor(_ context.Context, r *monitoringpb.GetMetricDescriptorRequest) (*metric.MetricDescriptor, error) {
	project, metricType, err := parseChild(r.Name, "metricDescriptors")
	if err != nil {
		return nil, err
	}
	if spec, ok := serviceMetrics[metricType]; ok {
		return serviceMetricDescriptor(project, metricType, spec), nil
	}
	if strings.HasPrefix(metricType, logMetricPrefix) {
		for _, d := range s.logDescriptors(project) {
			if d.Type == metricType {
				return d, nil
			}
		}
	} else {
		s.mu.Lock()
		defer s.mu.Unlock()
		d := &metric.MetricDescriptor{}
		if ok, err := s.getLocked(project, kindDescriptor, metricType, d); ok || err != nil {
			return d, err
		}
	}
	return nil, status.Errorf(codes.NotFound, "Metric %s not found.", metricType)
}

func (s *Service) ListMetricDescriptors(_ context.Context, r *monitoringpb.ListMetricDescriptorsRequest) (*monitoringpb.ListMetricDescriptorsResponse, error) {
	project, err := parseProject(r.Name)
	if err != nil {
		return nil, err
	}
	f, err := logging.ParseFilter(r.Filter)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	s.mu.Lock()
	all, err := listLocked(s, project, kindDescriptor, "", func() *metric.MetricDescriptor { return &metric.MetricDescriptor{} })
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	all = append(all, s.logDescriptors(project)...)
	for typ, spec := range serviceMetrics {
		all = append(all, serviceMetricDescriptor(project, typ, spec))
	}
	resp := &monitoringpb.ListMetricDescriptorsResponse{}
	seen := map[string]bool{}
	for _, d := range all {
		if seen[d.Type] {
			continue
		}
		seen[d.Type] = true
		if spec, ok := serviceMetrics[d.Type]; ok {
			d = serviceMetricDescriptor(project, d.Type, spec)
		}
		if f.Match(map[string]any{"metric": map[string]any{"type": d.Type}, "project": project}) {
			resp.MetricDescriptors = append(resp.MetricDescriptors, d)
		}
	}
	sort.Slice(resp.MetricDescriptors, func(i, j int) bool { return resp.MetricDescriptors[i].Type < resp.MetricDescriptors[j].Type })
	return resp, nil
}

// DeleteMetricDescriptor removes a custom metric and its time series.
func (s *Service) DeleteMetricDescriptor(_ context.Context, r *monitoringpb.DeleteMetricDescriptorRequest) (*emptypb.Empty, error) {
	project, metricType, err := parseChild(r.Name, "metricDescriptors")
	if err != nil {
		return nil, err
	}
	if !writable(metricType) {
		return nil, status.Errorf(codes.InvalidArgument, "Only custom metrics can be deleted; %s isn't one.", metricType)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ok, err := s.getLocked(project, kindDescriptor, metricType, &metric.MetricDescriptor{}); !ok || err != nil {
		if err == nil {
			err = status.Errorf(codes.NotFound, "Metric %s not found.", metricType)
		}
		return nil, err
	}
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`DELETE FROM monitoring_points WHERE series IN (SELECT id FROM monitoring_series WHERE type = ?)`, metricType); err != nil {
		return nil, err
	}
	if _, err := db.Exec(`DELETE FROM monitoring_series WHERE type = ?`, metricType); err != nil {
		return nil, err
	}
	s.deleteLocked(project, kindAuto, metricType)
	return &emptypb.Empty{}, s.deleteLocked(project, kindDescriptor, metricType)
}

// monitoredResources are the resource types listed: global, and those
// gcp-local's services and common clients write against.
var monitoredResources = []struct {
	typ, name string
	labels    []string
}{
	{"global", "Global", []string{"project_id"}},
	{"generic_node", "Generic Node", []string{"project_id", "location", "namespace", "node_id"}},
	{"generic_task", "Generic Task", []string{"project_id", "location", "namespace", "job", "task_id"}},
	{"gce_instance", "VM Instance", []string{"project_id", "instance_id", "zone"}},
	{"k8s_container", "Kubernetes Container", []string{"project_id", "location", "cluster_name", "namespace_name", "pod_name", "container_name"}},
	{"cloud_run_revision", "Cloud Run Revision", []string{"project_id", "service_name", "revision_name", "location", "configuration_name"}},
	{"cloud_run_job", "Cloud Run Job", []string{"project_id", "job_name", "location"}},
	{"cloud_function", "Cloud Function", []string{"project_id", "function_name", "region"}},
	{"uptime_url", "Uptime Check URL", []string{"project_id", "host"}},
	{"servicedirectory_service", "Service Directory Service", []string{"project_id", "location", "namespace_name", "service_name"}},
	{"pubsub_topic", "Pub/Sub Topic", []string{"project_id", "topic_id"}},
	{"pubsub_subscription", "Pub/Sub Subscription", []string{"project_id", "subscription_id"}},
	{"cloud_tasks_queue", "Cloud Tasks Queue", []string{"project_id", "location", "queue_id"}},
	{"gcs_bucket", "Cloud Storage Bucket", []string{"project_id", "location", "bucket_name"}},
	{"https_lb_rule", "HTTP(S) Load Balancer Rule", []string{"project_id", "forwarding_rule_name", "url_map_name", "target_proxy_name"}},
}

func resourceDescriptor(project string, i int) *monitoredres.MonitoredResourceDescriptor {
	r := monitoredResources[i]
	d := &monitoredres.MonitoredResourceDescriptor{Name: "projects/" + project + "/monitoredResourceDescriptors/" + r.typ, Type: r.typ, DisplayName: r.name}
	for _, l := range r.labels {
		d.Labels = append(d.Labels, &label.LabelDescriptor{Key: l, ValueType: label.LabelDescriptor_STRING})
	}
	return d
}

func (s *Service) ListMonitoredResourceDescriptors(_ context.Context, r *monitoringpb.ListMonitoredResourceDescriptorsRequest) (*monitoringpb.ListMonitoredResourceDescriptorsResponse, error) {
	project, err := parseProject(r.Name)
	if err != nil {
		return nil, err
	}
	resp := &monitoringpb.ListMonitoredResourceDescriptorsResponse{}
	for i := range monitoredResources {
		resp.ResourceDescriptors = append(resp.ResourceDescriptors, resourceDescriptor(project, i))
	}
	return resp, nil
}

func (s *Service) GetMonitoredResourceDescriptor(_ context.Context, r *monitoringpb.GetMonitoredResourceDescriptorRequest) (*monitoredres.MonitoredResourceDescriptor, error) {
	project, typ, err := parseChild(r.Name, "monitoredResourceDescriptors")
	if err != nil {
		return nil, err
	}
	for i, m := range monitoredResources {
		if m.typ == typ {
			return resourceDescriptor(project, i), nil
		}
	}
	return nil, status.Errorf(codes.NotFound, "Monitored resource type %s isn't known to gcp-local.", typ)
}

// ---- Writing ----

// CreateTimeSeries writes one point to each series. Valid series are
// written even when others fail, as in Cloud Monitoring; the error says
// how many failed and why the first did.
func (s *Service) CreateTimeSeries(_ context.Context, r *monitoringpb.CreateTimeSeriesRequest) (*emptypb.Empty, error) {
	project, err := parseProject(r.Name)
	if err != nil {
		return nil, err
	}
	if len(r.TimeSeries) == 0 || len(r.TimeSeries) > 200 {
		return nil, status.Errorf(codes.InvalidArgument, "Write 1 to 200 time series per request, not %d.", len(r.TimeSeries))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	s.purgeLocked(project, db)
	var errs []error
	seen := map[string]bool{}
	for _, ts := range r.TimeSeries {
		key := seriesKey(ts.GetMetric(), ts.GetResource())
		if seen[key] {
			errs = append(errs, status.Errorf(codes.InvalidArgument, "%s appears twice in one request.", ts.GetMetric().GetType()))
			continue
		}
		seen[key] = true
		if mt := ts.GetMetric().GetType(); !writable(mt) {
			errs = append(errs, status.Errorf(codes.InvalidArgument, "Only custom metrics can be written (types starting with custom.googleapis.com/ and the like); %q isn't one.", mt))
			continue
		}
		if err := s.writeLocked(project, db, key, ts); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return nil, status.Errorf(codes.InvalidArgument, "%d of %d time series weren't written. The first: %s", len(errs), len(r.TimeSeries), status.Convert(errs[0]).Message())
	}
	return &emptypb.Empty{}, nil
}

func (s *Service) writeLocked(project string, db *sql.DB, key string, ts *monitoringpb.TimeSeries) error {
	return s.writePointLocked(project, db, key, ts, false)
}

func (s *Service) writePointLocked(project string, db *sql.DB, key string, ts *monitoringpb.TimeSeries, internal bool) error {
	mt := ts.GetMetric().GetType()
	if ts.GetResource().GetType() == "" {
		return status.Errorf(codes.InvalidArgument, "%s needs a monitored resource, like global.", mt)
	}
	d := &metric.MetricDescriptor{}
	ok, err := s.getLocked(project, kindDescriptor, mt, d)
	if err != nil {
		return err
	}
	auto := false
	if !ok {
		// Cloud Monitoring makes the descriptor from the first write.
		kind := ts.MetricKind
		if kind == metric.MetricDescriptor_METRIC_KIND_UNSPECIFIED {
			kind = metric.MetricDescriptor_GAUGE
		}
		var vt metric.MetricDescriptor_ValueType
		if len(ts.Points) > 0 {
			vt = valueType(ts.Points[0].GetValue())
		}
		d = &metric.MetricDescriptor{Name: descriptorName(project, mt), Type: mt, MetricKind: kind, ValueType: vt, Unit: ts.Unit}
		auto = true
	} else {
		var a emptypb.Empty
		auto, _ = s.getLocked(project, kindAuto, mt, &a)
	}
	if spec, ok := serviceMetrics[mt]; internal && ok {
		d, auto = serviceMetricDescriptor(project, mt, spec), false
	}
	if ts.MetricKind != metric.MetricDescriptor_METRIC_KIND_UNSPECIFIED && ts.MetricKind != d.MetricKind {
		return status.Errorf(codes.InvalidArgument, "%s is %s; this series says %s.", mt, d.MetricKind, ts.MetricKind)
	}
	for k := range ts.GetMetric().GetLabels() {
		if hasLabel(d, k) {
			continue
		}
		if !auto {
			return status.Errorf(codes.InvalidArgument, "%s has no label %q; its descriptor names the labels it takes.", mt, k)
		}
		d.Labels = append(d.Labels, &label.LabelDescriptor{Key: k, ValueType: label.LabelDescriptor_STRING})
		sort.Slice(d.Labels, func(i, j int) bool { return d.Labels[i].Key < d.Labels[j].Key })
	}
	var id, lastEnd int64
	err = db.QueryRow(`SELECT id, last_end FROM monitoring_series WHERE key = ?`, key).Scan(&id, &lastEnd)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	var last time.Time
	if err == nil {
		last = time.Unix(0, lastEnd)
	}
	if !internal {
		if err := checkPoint(ts, d, last); err != nil {
			return err
		}
	}
	if auto {
		if err := s.putLocked(project, kindDescriptor, mt, d); err != nil {
			return err
		}
		if err := s.putLocked(project, kindAuto, mt, &emptypb.Empty{}); err != nil {
			return err
		}
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	end := ts.Points[0].Interval.EndTime.AsTime().UnixNano()
	if id == 0 {
		header := &monitoringpb.TimeSeries{Metric: ts.Metric, Resource: ts.Resource, MetricKind: d.MetricKind, ValueType: d.ValueType, Unit: d.Unit}
		raw, _ := proto.Marshal(header)
		res, err := tx.Exec(`INSERT INTO monitoring_series (key, type, series, last_end) VALUES (?, ?, ?, ?)`, key, mt, raw, end)
		if err != nil {
			return err
		}
		id, _ = res.LastInsertId()
	} else if _, err := tx.Exec(`UPDATE monitoring_series SET last_end = ? WHERE id = ?`, end, id); err != nil {
		return err
	}
	raw, _ := proto.Marshal(ts.Points[0])
	if _, err = tx.Exec(`INSERT INTO monitoring_points (series, end_ts, point) VALUES (?, ?, ?)`, id, end, raw); err != nil {
		return err
	}
	return tx.Commit()
}

// purgeLocked removes points past their retention, at most hourly.
func (s *Service) purgeLocked(project string, db *sql.DB) {
	now := s.opts.Now()
	if last, ok := s.purged[project]; ok && now.Sub(last) < time.Hour {
		return
	}
	s.purged[project] = now
	db.Exec(`DELETE FROM monitoring_points WHERE end_ts < ?`, now.Add(-retention).UnixNano())
}

// ---- Reading ----

func (s *Service) ListTimeSeries(_ context.Context, r *monitoringpb.ListTimeSeriesRequest) (*monitoringpb.ListTimeSeriesResponse, error) {
	project, err := parseProject(r.Name)
	if err != nil {
		return nil, err
	}
	if !strings.Contains(r.Filter, "metric.type") && !strings.HasPrefix(strings.TrimSpace(r.Filter), "select_slo_") {
		return nil, status.Error(codes.InvalidArgument, `The filter must name a metric type, like metric.type = "custom.googleapis.com/my_metric".`)
	}
	f, err := parseSeriesFilter(r.Filter)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, status0(err))
	}
	if r.GetInterval().GetEndTime() == nil {
		return nil, status.Error(codes.InvalidArgument, "The request needs interval.end_time.")
	}
	end := r.Interval.EndTime.AsTime()
	start := end
	if r.Interval.StartTime != nil {
		start = r.Interval.StartTime.AsTime()
	}
	if start.After(end) {
		return nil, status.Error(codes.InvalidArgument, "interval.start_time is after interval.end_time.")
	}
	if _, err := checkAggregation(r.Aggregation); err != nil {
		return nil, err
	}
	series, err := s.query(project, r.Filter, f, []*monitoringpb.Aggregation{r.Aggregation}, start, end)
	if err != nil {
		return nil, err
	}
	resp := &monitoringpb.ListTimeSeriesResponse{}
	for _, ts := range series {
		if len(ts.Points) == 0 {
			continue
		}
		if r.View == monitoringpb.ListTimeSeriesRequest_HEADERS {
			ts.Points = nil
		}
		resp.TimeSeries = append(resp.TimeSeries, ts)
	}
	size := int(r.PageSize)
	if size <= 0 || size > 100000 {
		size = 100000
	}
	offset := 0
	if r.PageToken != "" {
		if offset, err = strconv.Atoi(r.PageToken); err != nil || offset < 0 || offset > len(resp.TimeSeries) {
			return nil, status.Error(codes.InvalidArgument, "Invalid page token.")
		}
	}
	all := resp.TimeSeries
	resp.TimeSeries = all[offset:min(offset+size, len(all))]
	if offset+size < len(all) {
		resp.NextPageToken = strconv.Itoa(offset + size)
	}
	return resp, nil
}

// query reads the series a filter matches in [start, end], written or
// computed from logs, then applies each aggregation in turn.
func (s *Service) query(project, raw string, f logging.Filter, aggs []*monitoringpb.Aggregation, start, end time.Time) ([]*monitoringpb.TimeSeries, error) {
	if selector := sloSelector.FindStringSubmatch(raw); selector != nil {
		return s.querySLO(project, selector, aggs, start, end)
	}
	projects, err := s.scopedProjects(project)
	if err != nil {
		return nil, err
	}
	var series []*monitoringpb.TimeSeries
	for _, source := range projects {
		written, err := s.storedSeries(source, f, start, end)
		if err != nil {
			return nil, err
		}
		series = append(series, written...)
		if strings.Contains(raw, logMetricPrefix) {
			logSeries, err := s.logSeries(source, raw, f, start, end)
			if err != nil {
				return nil, err
			}
			series = append(series, logSeries...)
		}
	}
	for _, a := range aggs {
		if a == nil || a.PerSeriesAligner == monitoringpb.Aggregation_ALIGN_NONE {
			continue
		}
		period := a.AlignmentPeriod.AsDuration()
		for i, ts := range series {
			series[i] = align(ts, a.PerSeriesAligner, period, start, end)
		}
		if a.CrossSeriesReducer != monitoringpb.Aggregation_REDUCE_NONE {
			series = reduce(series, a.CrossSeriesReducer, a.GroupByFields)
		}
	}
	return series, nil
}

// storedSeries reads the written series a filter matches, with their
// points in [start, end], newest first.
func (s *Service) storedSeries(project string, f logging.Filter, start, end time.Time) ([]*monitoringpb.TimeSeries, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT id, series FROM monitoring_series ORDER BY key`)
	if err != nil {
		return nil, err
	}
	type found struct {
		id int64
		ts *monitoringpb.TimeSeries
	}
	var matched []found
	for rows.Next() {
		var id int64
		var raw []byte
		rows.Scan(&id, &raw)
		ts := &monitoringpb.TimeSeries{}
		if proto.Unmarshal(raw, ts) == nil && f.Match(seriesMap(project, ts)) {
			matched = append(matched, found{id, ts})
		}
	}
	rows.Close()
	var out []*monitoringpb.TimeSeries
	for _, m := range matched {
		pts, err := db.Query(`SELECT point FROM monitoring_points WHERE series = ? AND end_ts >= ? AND end_ts <= ? ORDER BY end_ts DESC`,
			m.id, start.UnixNano(), end.UnixNano())
		if err != nil {
			return nil, err
		}
		for pts.Next() {
			var raw []byte
			pts.Scan(&raw)
			p := &monitoringpb.Point{}
			if proto.Unmarshal(raw, p) == nil {
				m.ts.Points = append(m.ts.Points, p)
			}
		}
		pts.Close()
		out = append(out, m.ts)
	}
	return out, nil
}

// logSeries computes log-based metrics' series from Cloud Logging: a DELTA
// point per minute, for each resource and set of extracted labels, of the
// entries counted (or their values' distribution).
func (s *Service) logSeries(project, raw string, f logging.Filter, start, end time.Time) ([]*monitoringpb.TimeSeries, error) {
	if s.opts.Logs == nil {
		return nil, nil
	}
	list, err := s.opts.Logs.ListLogMetrics(context.Background(), &loggingpb.ListLogMetricsRequest{Parent: "projects/" + project})
	if err != nil {
		return nil, err
	}
	var out []*monitoringpb.TimeSeries
	for _, lm := range list.Metrics {
		mt := logMetricPrefix + lm.Name
		// Reading a metric scans the logs, so skip those the filter can't
		// name: it names the type, or matches it with a function
		// (starts_with and the like). Each series is filtered below.
		if !strings.Contains(raw, mt) && !strings.Contains(raw, "(") {
			continue
		}
		from := start.Truncate(time.Minute).Add(-time.Minute)
		m, samples, err := s.opts.Logs.MetricSamples(project, lm.Name, from, end)
		if err != nil {
			return nil, err
		}
		isDist := m.GetMetricDescriptor().GetValueType() == metric.MetricDescriptor_DISTRIBUTION
		type bucket struct {
			ts     *monitoringpb.TimeSeries
			values map[int64][]float64
		}
		groups := map[string]*bucket{}
		var order []string
		for _, smp := range samples {
			met := &metric.Metric{Type: mt, Labels: smp.Labels}
			res := smp.Resource
			if res == nil {
				res = &monitoredres.MonitoredResource{Type: "global", Labels: map[string]string{"project_id": project}}
			}
			key := seriesKey(met, res)
			g := groups[key]
			if g == nil {
				vt := metric.MetricDescriptor_INT64
				if isDist {
					vt = metric.MetricDescriptor_DISTRIBUTION
				}
				g = &bucket{ts: &monitoringpb.TimeSeries{Metric: met, Resource: res, MetricKind: metric.MetricDescriptor_DELTA, ValueType: vt, Unit: m.GetMetricDescriptor().GetUnit()},
					values: map[int64][]float64{}}
				groups[key] = g
				order = append(order, key)
			}
			minute := smp.Time.Truncate(time.Minute).Add(time.Minute).UnixNano() // the point ends at the minute's end
			g.values[minute] = append(g.values[minute], smp.Value)
		}
		for _, key := range order {
			g := groups[key]
			if !f.Match(seriesMap(project, g.ts)) {
				continue
			}
			minutes := make([]int64, 0, len(g.values))
			for t := range g.values {
				minutes = append(minutes, t)
			}
			sort.Slice(minutes, func(i, j int) bool { return minutes[i] > minutes[j] })
			for _, t := range minutes {
				pe := time.Unix(0, t)
				if pe.Before(start) || pe.After(end.Add(time.Minute)) {
					continue
				}
				v := intValue(int64(len(g.values[t])))
				if isDist {
					v = &monitoringpb.TypedValue{Value: &monitoringpb.TypedValue_DistributionValue{DistributionValue: newDistribution(g.values[t], m.BucketOptions)}}
				}
				g.ts.Points = append(g.ts.Points, &monitoringpb.Point{
					Interval: &monitoringpb.TimeInterval{StartTime: timestamppb.New(pe.Add(-time.Minute)), EndTime: timestamppb.New(pe)}, Value: v})
			}
			out = append(out, g.ts)
		}
	}
	return out, nil
}

func (s *Service) QueryTimeSeries(context.Context, *monitoringpb.QueryTimeSeriesRequest) (*monitoringpb.QueryTimeSeriesResponse, error) {
	return nil, status.Error(codes.Unimplemented, "gcp-local doesn't run Monitoring Query Language (MQL) queries. Use ListTimeSeries with a filter and an aggregation.")
}
