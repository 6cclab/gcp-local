package monitoring

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	monitoring "cloud.google.com/go/monitoring/apiv3/v2"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	dashboard "cloud.google.com/go/monitoring/dashboard/apiv1"
	"cloud.google.com/go/monitoring/dashboard/apiv1/dashboardpb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/genproto/googleapis/api/label"
	"google.golang.org/genproto/googleapis/api/metric"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	ltype "google.golang.org/genproto/googleapis/logging/type"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"gcp-local/pkg/gcp/logging"
)

const project = "my-project"

var parent = "projects/" + project

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) step(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type env struct {
	t        *testing.T
	ctx      context.Context
	clock    *clock
	svc      *Service
	logs     *logging.Service
	url      string
	metrics  *monitoring.MetricClient
	alerts   *monitoring.AlertPolicyClient
	channels *monitoring.NotificationChannelClient
	groups   *monitoring.GroupClient
	uptime   *monitoring.UptimeCheckClient
	slos     *monitoring.ServiceMonitoringClient
	snoozes  *monitoring.SnoozeClient
	boards   *dashboard.DashboardsClient // REST, as Terraform calls it
}

func newEnv(t *testing.T) *env { return newEnvWith(t, nil) }

// newEnvWith is newEnv with changes to the service's options. The service
// doesn't evaluate on its own: tests step the clock and call Tick.
func newEnvWith(t *testing.T, change func(*Options)) *env {
	dir := t.TempDir()
	e := &env{t: t, ctx: context.Background(), clock: &clock{t: t0}}
	var err error
	if e.logs, err = logging.Open(dir, logging.Options{Now: e.clock.now}); err != nil {
		t.Fatal(err)
	}
	svcOpts := Options{Logs: e.logs, Entries: e.logs, LogWriter: e.logs, Now: e.clock.now, EvalEvery: -1}
	if change != nil {
		change(&svcOpts)
	}
	if e.svc, err = Open(dir, svcOpts); err != nil {
		t.Fatal(err)
	}
	h, err := e.svc.Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	e.url = srv.URL
	opts := []option.ClientOption{option.WithEndpoint(srv.Listener.Addr().String()), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))}
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	e.metrics, err = monitoring.NewMetricClient(e.ctx, opts...)
	must(err)
	e.alerts, err = monitoring.NewAlertPolicyClient(e.ctx, opts...)
	must(err)
	e.channels, err = monitoring.NewNotificationChannelClient(e.ctx, opts...)
	must(err)
	e.groups, err = monitoring.NewGroupClient(e.ctx, opts...)
	must(err)
	e.uptime, err = monitoring.NewUptimeCheckClient(e.ctx, opts...)
	must(err)
	e.slos, err = monitoring.NewServiceMonitoringClient(e.ctx, opts...)
	must(err)
	e.snoozes, err = monitoring.NewSnoozeClient(e.ctx, opts...)
	must(err)
	e.boards, err = dashboard.NewDashboardsRESTClient(e.ctx, option.WithEndpoint(srv.URL), option.WithoutAuthentication())
	must(err)
	t.Cleanup(func() {
		e.metrics.Close()
		e.alerts.Close()
		e.channels.Close()
		e.groups.Close()
		e.uptime.Close()
		e.slos.Close()
		e.snoozes.Close()
		e.boards.Close()
		srv.Close()
		e.svc.Close()
		e.logs.Close()
	})
	return e
}

func global() *monitoredres.MonitoredResource {
	return &monitoredres.MonitoredResource{Type: "global", Labels: map[string]string{"project_id": project}}
}

func node(id string) *monitoredres.MonitoredResource {
	return &monitoredres.MonitoredResource{Type: "generic_node", Labels: map[string]string{"project_id": project, "location": "europe-west1", "namespace": "ns", "node_id": id}}
}

// gauge is one gauge point of a series.
func gauge(mt string, labels map[string]string, res *monitoredres.MonitoredResource, at time.Time, v float64) *monitoringpb.TimeSeries {
	return &monitoringpb.TimeSeries{Metric: &metric.Metric{Type: mt, Labels: labels}, Resource: res, Points: []*monitoringpb.Point{point(at, v)}}
}

func (e *env) write(series ...*monitoringpb.TimeSeries) error {
	return e.metrics.CreateTimeSeries(e.ctx, &monitoringpb.CreateTimeSeriesRequest{Name: parent, TimeSeries: series})
}

func (e *env) list(filter string, start, end time.Time, agg *monitoringpb.Aggregation) []*monitoringpb.TimeSeries {
	e.t.Helper()
	it := e.metrics.ListTimeSeries(e.ctx, &monitoringpb.ListTimeSeriesRequest{Name: parent, Filter: filter,
		Interval: &monitoringpb.TimeInterval{StartTime: timestamppb.New(start), EndTime: timestamppb.New(end)}, Aggregation: agg})
	var out []*monitoringpb.TimeSeries
	for {
		ts, err := it.Next()
		if err == iterator.Done {
			return out
		}
		if err != nil {
			e.t.Fatal(err)
		}
		out = append(out, ts)
	}
}

// show renders series as "labels: v@HH:MM:SS v@…", one per line, sorted.
func show(series []*monitoringpb.TimeSeries) string {
	var lines []string
	for _, ts := range series {
		var keys []string
		for k, v := range ts.GetMetric().GetLabels() {
			keys = append(keys, k+"="+v)
		}
		for k, v := range ts.GetResource().GetLabels() {
			if k != "project_id" {
				keys = append(keys, k+"="+v)
			}
		}
		sort.Strings(keys)
		var pts []string
		for _, p := range ts.Points {
			v, _ := numeric(p.Value)
			pts = append(pts, fmt.Sprintf("%.6g@%s", v, p.Interval.EndTime.AsTime().Format("15:04:05")))
		}
		lines = append(lines, strings.Join(keys, ",")+": "+strings.Join(pts, " "))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func wantCode(t *testing.T, err error, code codes.Code, contains string) {
	t.Helper()
	if status.Code(err) != code || !strings.Contains(status.Convert(err).Message(), contains) {
		t.Fatalf("got %v, want %s containing %q", err, code, contains)
	}
}

func TestTimeSeries(t *testing.T) {
	e := newEnv(t)
	const mt = "custom.googleapis.com/queue_depth"
	// The first write makes the descriptor, with the labels it used.
	if err := e.write(gauge(mt, map[string]string{"queue": "a"}, node("n1"), t0, 3)); err != nil {
		t.Fatal(err)
	}
	d, err := e.metrics.GetMetricDescriptor(e.ctx, &monitoringpb.GetMetricDescriptorRequest{Name: parent + "/metricDescriptors/" + mt})
	if err != nil {
		t.Fatal(err)
	}
	if d.MetricKind != metric.MetricDescriptor_GAUGE || d.ValueType != metric.MetricDescriptor_DOUBLE || len(d.Labels) != 1 || d.Labels[0].Key != "queue" {
		t.Fatalf("auto descriptor: %v", d)
	}
	for i, v := range []float64{5, 7, 2} {
		at := t0.Add(time.Duration(i+1) * time.Minute)
		if err := e.write(gauge(mt, map[string]string{"queue": "a"}, node("n1"), at, v), gauge(mt, map[string]string{"queue": "b"}, node("n2"), at, 10*v)); err != nil {
			t.Fatal(err)
		}
	}
	filter := `metric.type = "` + mt + `"`
	got := show(e.list(filter, t0, t0.Add(3*time.Minute), nil))
	want := "location=europe-west1,namespace=ns,node_id=n1,queue=a: 2@12:03:00 7@12:02:00 5@12:01:00 3@12:00:00\n" +
		"location=europe-west1,namespace=ns,node_id=n2,queue=b: 20@12:03:00 70@12:02:00 50@12:01:00"
	if got != want {
		t.Fatalf("raw:\n%s\nwant:\n%s", got, want)
	}
	// Filters on labels, and the time range.
	if got := show(e.list(filter+` AND metric.labels.queue = "b"`, t0.Add(2*time.Minute), t0.Add(3*time.Minute), nil)); got != "location=europe-west1,namespace=ns,node_id=n2,queue=b: 20@12:03:00 70@12:02:00" {
		t.Fatalf("filtered: %s", got)
	}
	if got := show(e.list(filter+` AND resource.labels.node_id = starts_with("n1")`, t0, t0.Add(3*time.Minute), nil)); !strings.HasPrefix(got, "location=europe-west1,namespace=ns,node_id=n1") || strings.Contains(got, "\n") {
		t.Fatalf("resource filter: %s", got)
	}
	// Aligned to 2-minute maxima, then summed across series.
	agg := &monitoringpb.Aggregation{AlignmentPeriod: durationpb.New(2 * time.Minute), PerSeriesAligner: monitoringpb.Aggregation_ALIGN_MAX,
		CrossSeriesReducer: monitoringpb.Aggregation_REDUCE_SUM}
	if got := show(e.list(filter, t0, t0.Add(3*time.Minute), agg)); got != ": 77@12:03:00 55@12:01:00" {
		t.Fatalf("aggregated: %q", got)
	}
	agg.GroupByFields = []string{"metric.labels.queue"}
	if got := show(e.list(filter, t0, t0.Add(3*time.Minute), agg)); got != "queue=a: 7@12:03:00 5@12:01:00\nqueue=b: 70@12:03:00 50@12:01:00" {
		t.Fatalf("grouped: %q", got)
	}

	// Bad writes fail; the good series in the same request is still written.
	at := t0.Add(4 * time.Minute)
	err = e.write(gauge(mt, map[string]string{"queue": "a"}, node("n1"), t0.Add(2*time.Minute), 1), gauge(mt, map[string]string{"queue": "b"}, node("n2"), at, 1))
	wantCode(t, err, codes.InvalidArgument, "1 of 2 time series weren't written. The first: Points must be written in order")
	if got := e.list(filter+` AND metric.labels.queue = "b"`, at, at, nil); len(got) != 1 {
		t.Fatalf("the valid series wasn't written: %v", got)
	}
	wantCode(t, e.write(gauge("compute.googleapis.com/instance/cpu", nil, global(), at, 1)), codes.InvalidArgument, "Only custom metrics can be written")
	wantCode(t, e.write(gauge(mt, nil, nil, at, 1)), codes.InvalidArgument, "needs a monitored resource")
	wantCode(t, e.write(gauge(mt, nil, global(), at, 1), gauge(mt, nil, global(), at, 2)), codes.InvalidArgument, "appears twice in one request")
	_, err = e.metrics.ListTimeSeries(e.ctx, &monitoringpb.ListTimeSeriesRequest{Name: parent, Filter: `resource.type = "global"`,
		Interval: &monitoringpb.TimeInterval{EndTime: timestamppb.New(at)}}).Next()
	wantCode(t, err, codes.InvalidArgument, "must name a metric type")

	// Points past six weeks are purged, at most hourly.
	e.clock.step(retention + time.Hour)
	later := e.clock.now()
	if err := e.write(gauge(mt, map[string]string{"queue": "a"}, node("n1"), later, 9)); err != nil {
		t.Fatal(err)
	}
	if got := show(e.list(filter, t0, later, nil)); got != "location=europe-west1,namespace=ns,node_id=n1,queue=a: 9@"+later.Format("15:04:05") {
		t.Fatalf("after retention: %s", got)
	}

	// Deleting the descriptor deletes its series.
	if err := e.metrics.DeleteMetricDescriptor(e.ctx, &monitoringpb.DeleteMetricDescriptorRequest{Name: d.Name}); err != nil {
		t.Fatal(err)
	}
	if got := e.list(filter, t0, later, nil); len(got) != 0 {
		t.Fatalf("series left after delete: %v", got)
	}
	// The metric starts over: a point before the deleted series' last one
	// is accepted.
	if err := e.write(gauge(mt, map[string]string{"queue": "a"}, node("n1"), later.Add(-time.Hour), 1)); err != nil {
		t.Fatalf("writing to a re-created metric: %v", err)
	}
}

func TestMetricDescriptors(t *testing.T) {
	e := newEnv(t)
	const mt = "custom.googleapis.com/orders"
	d, err := e.metrics.CreateMetricDescriptor(e.ctx, &monitoringpb.CreateMetricDescriptorRequest{Name: parent, MetricDescriptor: &metric.MetricDescriptor{
		Type: mt, MetricKind: metric.MetricDescriptor_CUMULATIVE, ValueType: metric.MetricDescriptor_INT64, Unit: "1",
		Labels: []*label.LabelDescriptor{{Key: "region"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if d.Name != parent+"/metricDescriptors/"+mt {
		t.Fatalf("name %s", d.Name)
	}
	// A declared descriptor fixes its labels and kind.
	cum := func(labels map[string]string, start, end time.Time, v int64) *monitoringpb.TimeSeries {
		return &monitoringpb.TimeSeries{Metric: &metric.Metric{Type: mt, Labels: labels}, Resource: global(),
			Points: []*monitoringpb.Point{{Interval: &monitoringpb.TimeInterval{StartTime: timestamppb.New(start), EndTime: timestamppb.New(end)}, Value: intValue(v)}}}
	}
	wantCode(t, e.write(cum(map[string]string{"zone": "x"}, t0, t0.Add(time.Minute), 1)), codes.InvalidArgument, `has no label "zone"`)
	for i, v := range []int64{10, 25, 40} {
		if err := e.write(cum(map[string]string{"region": "eu"}, t0, t0.Add(time.Duration(i+1)*time.Minute), v)); err != nil {
			t.Fatal(err)
		}
	}
	// A cumulative counter, aligned to a rate per second over each minute.
	agg := &monitoringpb.Aggregation{AlignmentPeriod: durationpb.New(time.Minute), PerSeriesAligner: monitoringpb.Aggregation_ALIGN_RATE}
	if got := show(e.list(`metric.type = "`+mt+`"`, t0.Add(time.Minute), t0.Add(3*time.Minute), agg)); got != "region=eu: 0.25@12:03:00 0.25@12:02:00 0.166667@12:01:00" {
		t.Fatalf("rate: %s", got)
	}
	wantCode(t, ignore(e.metrics.CreateMetricDescriptor(e.ctx, &monitoringpb.CreateMetricDescriptorRequest{Name: parent, MetricDescriptor: &metric.MetricDescriptor{
		Type: "compute.googleapis.com/x", MetricKind: metric.MetricDescriptor_GAUGE, ValueType: metric.MetricDescriptor_INT64}})), codes.InvalidArgument, "Metric types you create start with")
	wantCode(t, ignore(e.metrics.CreateMetricDescriptor(e.ctx, &monitoringpb.CreateMetricDescriptorRequest{Name: parent, MetricDescriptor: &metric.MetricDescriptor{
		Type: "custom.googleapis.com/d", MetricKind: metric.MetricDescriptor_DELTA, ValueType: metric.MetricDescriptor_INT64}})), codes.InvalidArgument, "GAUGE or CUMULATIVE")

	// Listing filters by type.
	if _, err := e.metrics.CreateMetricDescriptor(e.ctx, &monitoringpb.CreateMetricDescriptorRequest{Name: parent, MetricDescriptor: &metric.MetricDescriptor{
		Type: "custom.googleapis.com/other", MetricKind: metric.MetricDescriptor_GAUGE, ValueType: metric.MetricDescriptor_DOUBLE}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.metrics.CreateMetricDescriptor(e.ctx, &monitoringpb.CreateMetricDescriptorRequest{Name: parent, MetricDescriptor: &metric.MetricDescriptor{
		Type: "custom.googleapis.com/latency", MetricKind: metric.MetricDescriptor_GAUGE, ValueType: metric.MetricDescriptor_DOUBLE}}); err != nil {
		t.Fatal(err)
	}
	it := e.metrics.ListMetricDescriptors(e.ctx, &monitoringpb.ListMetricDescriptorsRequest{Name: parent, Filter: `metric.type = starts_with("custom.googleapis.com/o")`})
	var types []string
	for {
		d, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		types = append(types, d.Type)
	}
	if strings.Join(types, ",") != "custom.googleapis.com/orders,custom.googleapis.com/other" {
		t.Fatalf("listed %v", types)
	}
	r, err := e.metrics.GetMonitoredResourceDescriptor(e.ctx, &monitoringpb.GetMonitoredResourceDescriptorRequest{Name: parent + "/monitoredResourceDescriptors/gce_instance"})
	if err != nil || r.Type != "gce_instance" || len(r.Labels) != 3 {
		t.Fatalf("resource descriptor %v, %v", r, err)
	}
}

func ignore[T any](_ T, err error) error { return err }

func TestLogBasedMetrics(t *testing.T) {
	e := newEnv(t)
	if _, err := e.logs.CreateLogMetric(e.ctx, &loggingpb.CreateLogMetricRequest{Parent: parent, Metric: &loggingpb.LogMetric{
		Name: "errors", Filter: "severity>=ERROR", LabelExtractors: map[string]string{"code": "EXTRACT(jsonPayload.code)"}}}); err != nil {
		t.Fatal(err)
	}
	write := func(at time.Time, sev string, code string) {
		p, _ := structpb.NewStruct(map[string]any{"code": code})
		_, err := e.logs.WriteLogEntries(e.ctx, &loggingpb.WriteLogEntriesRequest{LogName: parent + "/logs/app", Resource: global(),
			Entries: []*loggingpb.LogEntry{{Timestamp: timestamppb.New(at), Severity: severity(sev), Payload: &loggingpb.LogEntry_JsonPayload{JsonPayload: p}}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	write(t0.Add(10*time.Second), "ERROR", "500")
	write(t0.Add(20*time.Second), "ERROR", "500")
	write(t0.Add(30*time.Second), "INFO", "200") // not counted
	write(t0.Add(70*time.Second), "ERROR", "503")
	write(t0.Add(80*time.Second), "ERROR", "500")

	const mt = logMetricPrefix + "errors"
	d, err := e.metrics.GetMetricDescriptor(e.ctx, &monitoringpb.GetMetricDescriptorRequest{Name: parent + "/metricDescriptors/" + mt})
	if err != nil {
		t.Fatal(err)
	}
	if d.MetricKind != metric.MetricDescriptor_DELTA || d.ValueType != metric.MetricDescriptor_INT64 || !hasLabel(d, "code") {
		t.Fatalf("descriptor %v", d)
	}
	got := show(e.list(`metric.type = "`+mt+`"`, t0, t0.Add(2*time.Minute), nil))
	if got != "code=500: 1@12:02:00 2@12:01:00\ncode=503: 1@12:02:00" {
		t.Fatalf("log metric series:\n%s", got)
	}
	agg := &monitoringpb.Aggregation{AlignmentPeriod: durationpb.New(2 * time.Minute), PerSeriesAligner: monitoringpb.Aggregation_ALIGN_SUM, CrossSeriesReducer: monitoringpb.Aggregation_REDUCE_SUM}
	if got := show(e.list(`metric.type = "`+mt+`"`, t0, t0.Add(2*time.Minute), agg)); got != ": 4@12:02:00" {
		t.Fatalf("summed: %q", got)
	}
	if got := e.list(`metric.type = "`+mt+`" AND metric.labels.code = "404"`, t0, t0.Add(2*time.Minute), nil); len(got) != 0 {
		t.Fatalf("label filter matched %v", got)
	}
}

func severity(s string) ltype.LogSeverity {
	return ltype.LogSeverity(ltype.LogSeverity_value[s])
}

func TestAlertPoliciesAndChannels(t *testing.T) {
	e := newEnv(t)
	ch, err := e.channels.CreateNotificationChannel(e.ctx, &monitoringpb.CreateNotificationChannelRequest{Name: parent, NotificationChannel: &monitoringpb.NotificationChannel{
		Type: "email", DisplayName: "On call", Labels: map[string]string{"email_address": "oncall@example.com"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ch.Name, parent+"/notificationChannels/") || !ch.Enabled.GetValue() || ch.CreationRecord == nil {
		t.Fatalf("channel %v", ch)
	}
	wantCode(t, ignore(e.channels.CreateNotificationChannel(e.ctx, &monitoringpb.CreateNotificationChannelRequest{Name: parent, NotificationChannel: &monitoringpb.NotificationChannel{
		Type: "email", Labels: map[string]string{}}})), codes.InvalidArgument, "needs the label email_address")
	wantCode(t, ignore(e.channels.CreateNotificationChannel(e.ctx, &monitoringpb.CreateNotificationChannelRequest{Name: parent, NotificationChannel: &monitoringpb.NotificationChannel{
		Type: "carrier_pigeon"}})), codes.InvalidArgument, "doesn't know the notification channel type \"carrier_pigeon\". It knows email, sms")

	// Verification: gcp-local hands over the code it "sent".
	code, err := e.channels.GetNotificationChannelVerificationCode(e.ctx, &monitoringpb.GetNotificationChannelVerificationCodeRequest{Name: ch.Name})
	if err != nil {
		t.Fatal(err)
	}
	wantCode(t, ignore(e.channels.VerifyNotificationChannel(e.ctx, &monitoringpb.VerifyNotificationChannelRequest{Name: ch.Name, Code: "G-123"})), codes.InvalidArgument, "verification code is wrong")
	v, err := e.channels.VerifyNotificationChannel(e.ctx, &monitoringpb.VerifyNotificationChannelRequest{Name: ch.Name, Code: code.Code})
	if err != nil || v.VerificationStatus != monitoringpb.NotificationChannel_VERIFIED {
		t.Fatalf("verify: %v, %v", v, err)
	}
	// A new address must be verified again.
	u, err := e.channels.UpdateNotificationChannel(e.ctx, &monitoringpb.UpdateNotificationChannelRequest{NotificationChannel: &monitoringpb.NotificationChannel{
		Name: ch.Name, Labels: map[string]string{"email_address": "new@example.com"}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}})
	if err != nil || u.VerificationStatus != monitoringpb.NotificationChannel_UNVERIFIED || u.DisplayName != "On call" || len(u.MutationRecords) != 2 {
		t.Fatalf("update: %v, %v", u, err)
	}

	threshold := func(name string) *monitoringpb.AlertPolicy_Condition {
		return &monitoringpb.AlertPolicy_Condition{DisplayName: name, Condition: &monitoringpb.AlertPolicy_Condition_ConditionThreshold{ConditionThreshold: &monitoringpb.AlertPolicy_Condition_MetricThreshold{
			Filter: `metric.type = "custom.googleapis.com/q" AND resource.type = "global"`, Comparison: monitoringpb.ComparisonType_COMPARISON_GT, ThresholdValue: 10, Duration: durationpb.New(time.Minute)}}}
	}
	p, err := e.alerts.CreateAlertPolicy(e.ctx, &monitoringpb.CreateAlertPolicyRequest{Name: parent, AlertPolicy: &monitoringpb.AlertPolicy{
		DisplayName: "Queue too deep", Combiner: monitoringpb.AlertPolicy_OR, Conditions: []*monitoringpb.AlertPolicy_Condition{threshold("depth")},
		NotificationChannels: []string{ch.Name}, UserLabels: map[string]string{"team": "orders"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(p.Name, parent+"/alertPolicies/") || !strings.HasPrefix(p.Conditions[0].Name, p.Name+"/conditions/") || !p.Enabled.GetValue() || p.CreationRecord == nil {
		t.Fatalf("policy %v", p)
	}
	for _, c := range []struct {
		p    *monitoringpb.AlertPolicy
		want string
	}{
		{&monitoringpb.AlertPolicy{Conditions: []*monitoringpb.AlertPolicy_Condition{threshold("x")}}, "needs a display_name"},
		{&monitoringpb.AlertPolicy{DisplayName: "x"}, "at least one condition"},
		{&monitoringpb.AlertPolicy{DisplayName: "x", Conditions: []*monitoringpb.AlertPolicy_Condition{threshold("a"), threshold("b")}}, "needs a combiner"},
		{&monitoringpb.AlertPolicy{DisplayName: "x", Conditions: []*monitoringpb.AlertPolicy_Condition{threshold("a")}, NotificationChannels: []string{parent + "/notificationChannels/1"}}, "doesn't exist"},
		{&monitoringpb.AlertPolicy{DisplayName: "x", Conditions: []*monitoringpb.AlertPolicy_Condition{{DisplayName: "log", Condition: &monitoringpb.AlertPolicy_Condition_ConditionMatchedLog{
			ConditionMatchedLog: &monitoringpb.AlertPolicy_Condition_LogMatch{Filter: "severity>=ERROR"}}}}}, "notification_rate_limit"},
	} {
		wantCode(t, ignore(e.alerts.CreateAlertPolicy(e.ctx, &monitoringpb.CreateAlertPolicyRequest{Name: parent, AlertPolicy: c.p})), codes.InvalidArgument, c.want)
	}
	// An update mask changes only what it names; the condition keeps its name.
	upd, err := e.alerts.UpdateAlertPolicy(e.ctx, &monitoringpb.UpdateAlertPolicyRequest{AlertPolicy: &monitoringpb.AlertPolicy{Name: p.Name, DisplayName: "Queue very deep"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
	if err != nil || upd.DisplayName != "Queue very deep" || upd.Conditions[0].Name != p.Conditions[0].Name || upd.UserLabels["team"] != "orders" {
		t.Fatalf("update: %v, %v", upd, err)
	}
	if got := len(listPolicies(t, e, `user_labels.team = "orders"`)); got != 1 {
		t.Fatalf("filter on labels found %d", got)
	}
	if got := len(listPolicies(t, e, `display_name = "Nope"`)); got != 0 {
		t.Fatalf("filter on name found %d", got)
	}

	// A channel in use isn't deleted unless forced; forcing takes it off
	// the policy.
	wantCode(t, e.channels.DeleteNotificationChannel(e.ctx, &monitoringpb.DeleteNotificationChannelRequest{Name: ch.Name}), codes.FailedPrecondition, "uses this channel")
	if err := e.channels.DeleteNotificationChannel(e.ctx, &monitoringpb.DeleteNotificationChannelRequest{Name: ch.Name, Force: true}); err != nil {
		t.Fatal(err)
	}
	after, err := e.alerts.GetAlertPolicy(e.ctx, &monitoringpb.GetAlertPolicyRequest{Name: p.Name})
	if err != nil || len(after.NotificationChannels) != 0 {
		t.Fatalf("after force delete: %v, %v", after, err)
	}
	if err := e.alerts.DeleteAlertPolicy(e.ctx, &monitoringpb.DeleteAlertPolicyRequest{Name: p.Name}); err != nil {
		t.Fatal(err)
	}
	wantCode(t, ignore(e.alerts.GetAlertPolicy(e.ctx, &monitoringpb.GetAlertPolicyRequest{Name: p.Name})), codes.NotFound, "not found")
}

func listPolicies(t *testing.T, e *env, filter string) []*monitoringpb.AlertPolicy {
	t.Helper()
	it := e.alerts.ListAlertPolicies(e.ctx, &monitoringpb.ListAlertPoliciesRequest{Name: parent, Filter: filter})
	var out []*monitoringpb.AlertPolicy
	for {
		p, err := it.Next()
		if err == iterator.Done {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
}

func TestGroups(t *testing.T) {
	e := newEnv(t)
	top, err := e.groups.CreateGroup(e.ctx, &monitoringpb.CreateGroupRequest{Name: parent, Group: &monitoringpb.Group{DisplayName: "Nodes", Filter: `resource.type = "generic_node"`}})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := e.groups.CreateGroup(e.ctx, &monitoringpb.CreateGroupRequest{Name: parent, Group: &monitoringpb.Group{DisplayName: "n1", ParentName: top.Name, Filter: `resource.labels.node_id = "n1"`}})
	if err != nil {
		t.Fatal(err)
	}
	wantCode(t, ignore(e.groups.CreateGroup(e.ctx, &monitoringpb.CreateGroupRequest{Name: parent, Group: &monitoringpb.Group{ParentName: parent + "/groups/1"}})), codes.InvalidArgument, "doesn't exist")
	// Members are the resources of written series the filter matches.
	for _, r := range []*monitoredres.MonitoredResource{node("n1"), node("n2"), global()} {
		if err := e.write(gauge("custom.googleapis.com/up", nil, r, t0, 1)); err != nil {
			t.Fatal(err)
		}
	}
	it := e.groups.ListGroupMembers(e.ctx, &monitoringpb.ListGroupMembersRequest{Name: top.Name})
	var ids []string
	for {
		m, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, m.Labels["node_id"])
	}
	if strings.Join(ids, ",") != "n1,n2" {
		t.Fatalf("members %v", ids)
	}
	wantCode(t, e.groups.DeleteGroup(e.ctx, &monitoringpb.DeleteGroupRequest{Name: top.Name}), codes.FailedPrecondition, "has subgroups")
	if err := e.groups.DeleteGroup(e.ctx, &monitoringpb.DeleteGroupRequest{Name: top.Name, Recursive: true}); err != nil {
		t.Fatal(err)
	}
	wantCode(t, ignore(e.groups.GetGroup(e.ctx, &monitoringpb.GetGroupRequest{Name: sub.Name})), codes.NotFound, "not found")
}

func TestUptimeChecks(t *testing.T) {
	e := newEnv(t)
	c, err := e.uptime.CreateUptimeCheckConfig(e.ctx, &monitoringpb.CreateUptimeCheckConfigRequest{Parent: parent, UptimeCheckConfig: &monitoringpb.UptimeCheckConfig{
		DisplayName: "Shop home page", Timeout: durationpb.New(10 * time.Second),
		Resource:         &monitoringpb.UptimeCheckConfig_MonitoredResource{MonitoredResource: &monitoredres.MonitoredResource{Type: "uptime_url", Labels: map[string]string{"host": "shop.example.com"}}},
		CheckRequestType: &monitoringpb.UptimeCheckConfig_HttpCheck_{HttpCheck: &monitoringpb.UptimeCheckConfig_HttpCheck{UseSsl: true}}}})
	if err != nil {
		t.Fatal(err)
	}
	h := c.GetHttpCheck()
	if !strings.HasPrefix(c.Name, parent+"/uptimeCheckConfigs/shop-home-page-") || c.Period.AsDuration() != time.Minute || h.Path != "/" || h.Port != 443 ||
		h.RequestMethod != monitoringpb.UptimeCheckConfig_HttpCheck_GET || c.CheckerType != monitoringpb.UptimeCheckConfig_STATIC_IP_CHECKERS {
		t.Fatalf("defaults: %v", c)
	}
	bad := proto.Clone(c).(*monitoringpb.UptimeCheckConfig)
	bad.Period = durationpb.New(2 * time.Minute)
	wantCode(t, ignore(e.uptime.CreateUptimeCheckConfig(e.ctx, &monitoringpb.CreateUptimeCheckConfigRequest{Parent: parent, UptimeCheckConfig: bad})), codes.InvalidArgument, "period must be 60s, 300s, 600s or 900s")
	// What's checked can't change.
	u, err := e.uptime.UpdateUptimeCheckConfig(e.ctx, &monitoringpb.UpdateUptimeCheckConfigRequest{UptimeCheckConfig: &monitoringpb.UptimeCheckConfig{Name: c.Name, DisplayName: "Shop",
		Resource: &monitoringpb.UptimeCheckConfig_MonitoredResource{MonitoredResource: &monitoredres.MonitoredResource{Type: "uptime_url", Labels: map[string]string{"host": "evil.example.com"}}}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
	if err != nil || u.DisplayName != "Shop" || u.GetMonitoredResource().Labels["host"] != "shop.example.com" {
		t.Fatalf("update: %v, %v", u, err)
	}
	replaced := proto.Clone(u).(*monitoringpb.UptimeCheckConfig)
	replaced.DisplayName = "Shop (replaced)"
	replaced.GetMonitoredResource().Labels["host"] = "evil.example.com"
	r, err := e.uptime.UpdateUptimeCheckConfig(e.ctx, &monitoringpb.UpdateUptimeCheckConfigRequest{UptimeCheckConfig: replaced})
	if err != nil || r.DisplayName != "Shop (replaced)" || r.GetMonitoredResource().Labels["host"] != "shop.example.com" {
		t.Fatalf("replace: %v, %v", r, err)
	}
	if err := e.uptime.DeleteUptimeCheckConfig(e.ctx, &monitoringpb.DeleteUptimeCheckConfigRequest{Name: c.Name}); err != nil {
		t.Fatal(err)
	}
}

func TestServicesAndSLOs(t *testing.T) {
	e := newEnv(t)
	svc, err := e.slos.CreateService(e.ctx, &monitoringpb.CreateServiceRequest{Parent: parent, ServiceId: "checkout", Service: &monitoringpb.Service{DisplayName: "Checkout",
		Identifier: &monitoringpb.Service_Custom_{Custom: &monitoringpb.Service_Custom{}}}})
	if err != nil || svc.Name != parent+"/services/checkout" {
		t.Fatalf("service %v, %v", svc, err)
	}
	wantCode(t, ignore(e.slos.CreateService(e.ctx, &monitoringpb.CreateServiceRequest{Parent: parent, ServiceId: "checkout", Service: &monitoringpb.Service{}})), codes.AlreadyExists, "already exists")
	sli := &monitoringpb.ServiceLevelIndicator{Type: &monitoringpb.ServiceLevelIndicator_RequestBased{RequestBased: &monitoringpb.RequestBasedSli{
		Method: &monitoringpb.RequestBasedSli_GoodTotalRatio{GoodTotalRatio: &monitoringpb.TimeSeriesRatio{GoodServiceFilter: `metric.type = "custom.googleapis.com/good"`, TotalServiceFilter: `metric.type = "custom.googleapis.com/total"`}}}}}
	o, err := e.slos.CreateServiceLevelObjective(e.ctx, &monitoringpb.CreateServiceLevelObjectiveRequest{Parent: svc.Name, ServiceLevelObjectiveId: "availability",
		ServiceLevelObjective: &monitoringpb.ServiceLevelObjective{Goal: 0.99, Period: &monitoringpb.ServiceLevelObjective_RollingPeriod{RollingPeriod: durationpb.New(28 * 24 * time.Hour)}, ServiceLevelIndicator: sli}})
	if err != nil || o.Name != svc.Name+"/serviceLevelObjectives/availability" {
		t.Fatalf("slo %v, %v", o, err)
	}
	wantCode(t, ignore(e.slos.CreateServiceLevelObjective(e.ctx, &monitoringpb.CreateServiceLevelObjectiveRequest{Parent: svc.Name,
		ServiceLevelObjective: &monitoringpb.ServiceLevelObjective{Goal: 1, Period: o.Period, ServiceLevelIndicator: sli}})), codes.InvalidArgument, "at most 0.9999")
	// Deleting the service deletes its SLOs.
	if err := e.slos.DeleteService(e.ctx, &monitoringpb.DeleteServiceRequest{Name: svc.Name}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.slos.CreateService(e.ctx, &monitoringpb.CreateServiceRequest{Parent: parent, ServiceId: "checkout", Service: &monitoringpb.Service{}}); err != nil {
		t.Fatal(err)
	}
	wantCode(t, ignore(e.slos.GetServiceLevelObjective(e.ctx, &monitoringpb.GetServiceLevelObjectiveRequest{Name: o.Name})), codes.NotFound, "not found")
}

func TestSnoozes(t *testing.T) {
	e := newEnv(t)
	p, err := e.alerts.CreateAlertPolicy(e.ctx, &monitoringpb.CreateAlertPolicyRequest{Name: parent, AlertPolicy: &monitoringpb.AlertPolicy{DisplayName: "p",
		Conditions: []*monitoringpb.AlertPolicy_Condition{{DisplayName: "absent", Condition: &monitoringpb.AlertPolicy_Condition_ConditionAbsent{ConditionAbsent: &monitoringpb.AlertPolicy_Condition_MetricAbsence{
			Filter: `metric.type = "custom.googleapis.com/up"`, Duration: durationpb.New(5 * time.Minute)}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	z, err := e.snoozes.CreateSnooze(e.ctx, &monitoringpb.CreateSnoozeRequest{Parent: parent, Snooze: &monitoringpb.Snooze{DisplayName: "Maintenance",
		Criteria: &monitoringpb.Snooze_Criteria{Policies: []string{p.Name}}, Interval: &monitoringpb.TimeInterval{EndTime: timestamppb.New(t0.Add(time.Hour))}}})
	if err != nil {
		t.Fatal(err)
	}
	if !z.Interval.StartTime.AsTime().Equal(t0) {
		t.Fatalf("start defaults to now: %v", z.Interval)
	}
	wantCode(t, ignore(e.snoozes.CreateSnooze(e.ctx, &monitoringpb.CreateSnoozeRequest{Parent: parent, Snooze: &monitoringpb.Snooze{DisplayName: "x",
		Criteria: &monitoringpb.Snooze_Criteria{Policies: []string{p.Name}}, Interval: &monitoringpb.TimeInterval{EndTime: timestamppb.New(t0.Add(-time.Hour))}}})), codes.InvalidArgument, "must end after it starts")
	u, err := e.snoozes.UpdateSnooze(e.ctx, &monitoringpb.UpdateSnoozeRequest{Snooze: &monitoringpb.Snooze{Name: z.Name, DisplayName: "Longer"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
	if err != nil || u.DisplayName != "Longer" || len(u.Criteria.Policies) != 1 {
		t.Fatalf("update: %v, %v", u, err)
	}
}

func TestDashboards(t *testing.T) {
	e := newEnv(t)
	d, err := e.boards.CreateDashboard(e.ctx, &dashboardpb.CreateDashboardRequest{Parent: parent, Dashboard: &dashboardpb.Dashboard{DisplayName: "Orders",
		Layout: &dashboardpb.Dashboard_GridLayout{GridLayout: &dashboardpb.GridLayout{Columns: 2}}}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(d.Name, parent+"/dashboards/") || d.Etag == "" || d.GetGridLayout().Columns != 2 {
		t.Fatalf("dashboard %v", d)
	}
	stale := d.Etag
	d.DisplayName = "Orders v2"
	d2, err := e.boards.UpdateDashboard(e.ctx, &dashboardpb.UpdateDashboardRequest{Dashboard: d})
	if err != nil || d2.Etag == stale || d2.DisplayName != "Orders v2" {
		t.Fatalf("update: %v, %v", d2, err)
	}
	d.Etag = stale
	wantCode(t, ignore(e.boards.UpdateDashboard(e.ctx, &dashboardpb.UpdateDashboardRequest{Dashboard: d})), codes.Aborted, "changed since you read it")
	if err := e.boards.DeleteDashboard(e.ctx, &dashboardpb.DeleteDashboardRequest{Name: d.Name}); err != nil {
		t.Fatal(err)
	}
	wantCode(t, ignore(e.boards.GetDashboard(e.ctx, &dashboardpb.GetDashboardRequest{Name: d.Name})), codes.NotFound, "not found")
}

// TestREST checks the v3 REST mapping Terraform uses, with the JSON it
// sends.
func TestREST(t *testing.T) {
	e := newEnv(t)
	do := func(method, path, body string) (int, string) {
		req, _ := http.NewRequest(method, e.url+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	code, body := do("POST", "/v3/projects/my-project/notificationChannels", `{"type":"email","displayName":"x","labels":{"email_address":"a@example.com"}}`)
	if code != 200 || !strings.Contains(body, `"name":"projects/my-project/notificationChannels/`) {
		t.Fatalf("create channel: %d %s", code, body)
	}
	code, body = do("POST", "/v3/projects/my-project/timeSeries", `{"timeSeries":[{"metric":{"type":"custom.googleapis.com/r"},"resource":{"type":"global"},"points":[{"interval":{"endTime":"2026-12-03T12:00:00Z"},"value":{"int64Value":"4"}}]}]}`)
	if code != 200 {
		t.Fatalf("write: %d %s", code, body)
	}
	code, body = do("GET", `/v3/projects/my-project/timeSeries?filter=metric.type%3D%22custom.googleapis.com%2Fr%22&interval.endTime=2026-12-03T12:00:00Z`, "")
	if code != 200 || !strings.Contains(body, `"int64Value":"4"`) {
		t.Fatalf("list: %d %s", code, body)
	}
	code, body = do("GET", "/v1/projects/my-project/dashboards", "")
	if code != 200 {
		t.Fatalf("dashboards: %d %s", code, body)
	}
}
