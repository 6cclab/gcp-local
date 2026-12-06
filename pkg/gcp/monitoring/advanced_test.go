package monitoring

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	monitoringclient "cloud.google.com/go/monitoring/apiv3/v2"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	metricsscope "cloud.google.com/go/monitoring/metricsscope/apiv1"
	scopepb "cloud.google.com/go/monitoring/metricsscope/apiv1/metricsscopepb"
	"google.golang.org/api/option"
	"google.golang.org/genproto/googleapis/api/distribution"
	"google.golang.org/genproto/googleapis/api/metric"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestSLIUnits(t *testing.T) {
	t.Run("distribution cut through a bucket", func(t *testing.T) {
		buckets := &distribution.Distribution_BucketOptions{Options: &distribution.Distribution_BucketOptions_ExplicitBuckets{
			ExplicitBuckets: &distribution.Distribution_BucketOptions_Explicit{Bounds: []float64{0, 10, 20}},
		}}
		dist := newDistribution([]float64{1, 2, 12, 13}, buckets)
		got := distributionUnits(dist, &monitoringpb.Range{Min: 0, Max: 15})
		if got != (sliCounts{good: 3, total: 4}) {
			t.Fatalf("cut: %+v", got)
		}
	})
	t.Run("cumulative difference and reset", func(t *testing.T) {
		p1 := point(t0, 10, t0.Add(-time.Minute))
		p2 := point(t0.Add(time.Minute), 14, t0.Add(-time.Minute))
		p3 := point(t0.Add(2*time.Minute), 3, t0.Add(time.Minute))
		ts := &monitoringpb.TimeSeries{MetricKind: metric.MetricDescriptor_CUMULATIVE, Points: []*monitoringpb.Point{p3, p2, p1}}
		if counts := metricUnits([]*monitoringpb.TimeSeries{ts}, t0, nil); counts.total != 7 {
			t.Fatalf("cumulative total: %+v", counts)
		}
	})
	t.Run("boolean windows", func(t *testing.T) {
		p := func(at time.Time, b bool) *monitoringpb.Point {
			return &monitoringpb.Point{Interval: &monitoringpb.TimeInterval{EndTime: timestamppb.New(at)},
				Value: &monitoringpb.TypedValue{Value: &monitoringpb.TypedValue_BoolValue{BoolValue: b}}}
		}
		reader := func(string, time.Time, time.Time) ([]*monitoringpb.TimeSeries, error) {
			return []*monitoringpb.TimeSeries{{Points: []*monitoringpb.Point{
				p(t0.Add(time.Minute), true), p(t0.Add(2*time.Minute), false),
			}}}, nil
		}
		w := &monitoringpb.WindowsBasedSli{WindowPeriod: durationpb.New(time.Minute),
			WindowCriterion: &monitoringpb.WindowsBasedSli_GoodBadMetricFilter{GoodBadMetricFilter: "filter"}}
		got, err := windowsSLI(w, reader, t0, t0.Add(2*time.Minute))
		if err != nil || got != (sliCounts{good: 1, total: 2}) {
			t.Fatalf("windows = %+v, %v", got, err)
		}
	})
}

func TestSLOComplianceAndBurnRate(t *testing.T) {
	e := newEnv(t)
	service, err := e.slos.CreateService(e.ctx, &monitoringpb.CreateServiceRequest{Parent: parent, ServiceId: "checkout",
		Service: &monitoringpb.Service{DisplayName: "Checkout", Identifier: &monitoringpb.Service_Custom_{Custom: &monitoringpb.Service_Custom{}}}})
	if err != nil {
		t.Fatal(err)
	}
	const filter = `metric.type="custom.googleapis.com/checkout/requests"`
	objective, err := e.slos.CreateServiceLevelObjective(e.ctx, &monitoringpb.CreateServiceLevelObjectiveRequest{Parent: service.Name,
		ServiceLevelObjectiveId: "availability", ServiceLevelObjective: &monitoringpb.ServiceLevelObjective{
			Goal: .99, Period: &monitoringpb.ServiceLevelObjective_RollingPeriod{RollingPeriod: durationpb.New(24 * time.Hour)},
			ServiceLevelIndicator: &monitoringpb.ServiceLevelIndicator{Type: &monitoringpb.ServiceLevelIndicator_RequestBased{RequestBased: &monitoringpb.RequestBasedSli{
				Method: &monitoringpb.RequestBasedSli_GoodTotalRatio{GoodTotalRatio: &monitoringpb.TimeSeriesRatio{
					TotalServiceFilter: filter, GoodServiceFilter: filter + ` AND metric.labels.result="ok"`,
				}},
			}}},
		}})
	if err != nil {
		t.Fatal(err)
	}
	e.clock.step(time.Minute)
	now := e.clock.now()
	deltaPoint := func(result string, value float64) *monitoringpb.TimeSeries {
		ts := gauge("custom.googleapis.com/checkout/requests", map[string]string{"result": result}, global(), now, value)
		ts.MetricKind = metric.MetricDescriptor_DELTA
		ts.Points[0].Interval.StartTime = timestamppb.New(t0)
		return ts
	}
	if err := e.write(deltaPoint("ok", 90), deltaPoint("failed", 10)); err != nil {
		t.Fatal(err)
	}
	result := e.list(`select_slo_compliance("`+objective.Name+`")`, now, now, nil)
	if len(result) != 1 || result[0].Points[0].Value.GetDoubleValue() != .9 {
		t.Fatalf("compliance = %v", result)
	}
	burn := `select_slo_burn_rate("` + objective.Name + `", "3600s")`
	selector := e.list(burn, now, now, nil)
	if len(selector) != 1 || math.Abs(selector[0].Points[0].Value.GetDoubleValue()-10) > 1e-8 {
		t.Fatalf("burn rate = %v", selector)
	}
	e.policy(&monitoringpb.AlertPolicy{DisplayName: "Burn", Conditions: []*monitoringpb.AlertPolicy_Condition{
		thresholdCondition("Burn rate", threshold("Burn rate", burn, gt, 5, 0)),
	}})
	e.svc.Tick()
	if e.svc.OpenIncidents(project) != 1 {
		t.Fatalf("incidents = %+v, log = %v", e.incidents(), e.alertLog())
	}
}

func TestPrometheusName(t *testing.T) {
	for input, want := range map[string]string{
		"custom.googleapis.com/orders/queue-depth": "custom_googleapis_com:orders_queue_depth",
		"prometheus.googleapis.com/up/gauge":       "up",
		"run.googleapis.com/request_count":         "run_googleapis_com:request_count",
	} {
		if got := prometheusName(input); got != want {
			t.Errorf("prometheusName(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestPrometheusQueryAndAlert(t *testing.T) {
	e := newEnv(t)
	e.put(12)
	base := e.url + "/v1/projects/" + project + prometheusPath
	read := func(path string) json.RawMessage {
		t.Helper()
		response, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var envelope struct {
			Status string
			Data   json.RawMessage
			Error  string
		}
		if err := json.NewDecoder(response.Body).Decode(&envelope); err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != 200 || envelope.Status != "success" {
			t.Fatalf("%s: %v", response.Status, envelope)
		}
		return envelope.Data
	}
	expr := "sum(custom_googleapis_com:q) + 1"
	var result struct {
		ResultType string
		Result     []struct{ Value []json.RawMessage }
	}
	if err := json.Unmarshal(read("query?query="+url.QueryEscape(expr)), &result); err != nil {
		t.Fatal(err)
	}
	if result.ResultType != "vector" || len(result.Result) != 1 || string(result.Result[0].Value[1]) != `"13"` {
		t.Fatalf("query result = %+v", result)
	}
	queryRange := url.Values{"query": {expr}, "start": {t0.Format(time.RFC3339)}, "end": {t0.Add(time.Minute).Format(time.RFC3339)}, "step": {"60"}}
	if raw := read("query_range?" + queryRange.Encode()); !strings.Contains(string(raw), `"resultType":"matrix"`) {
		t.Fatalf("range result: %s", raw)
	}
	if raw := read("series?match%5B%5D=custom_googleapis_com%3Aq"); !strings.Contains(string(raw), "custom_googleapis_com:q") {
		t.Fatalf("series result: %s", raw)
	}
	for endpoint, wanted := range map[string]string{"labels": "__name__", "label/__name__/values": "custom_googleapis_com:q"} {
		var values []string
		if err := json.Unmarshal(read(endpoint), &values); err != nil || !slices.Contains(values, wanted) {
			t.Fatalf("%s = %v, %v", endpoint, values, err)
		}
	}
	e.policy(&monitoringpb.AlertPolicy{DisplayName: "PromQL alert", Conditions: []*monitoringpb.AlertPolicy_Condition{
		{DisplayName: "Depth", Condition: &monitoringpb.AlertPolicy_Condition_ConditionPrometheusQueryLanguage{
			ConditionPrometheusQueryLanguage: &monitoringpb.AlertPolicy_Condition_PrometheusQueryLanguageCondition{
				Query: "custom_googleapis_com:q > 10", EvaluationInterval: durationpb.New(time.Minute),
			},
		}},
	}})
	e.svc.Tick()
	if e.svc.OpenIncidents(project) != 1 {
		t.Fatalf("incidents = %+v, log = %v", e.incidents(), e.alertLog())
	}
}

func TestLinearForecast(t *testing.T) {
	points := []sample{{t0.Add(-2 * time.Minute), 2}, {t0.Add(-time.Minute), 5}, {t0, 8}}
	if value, ok := linearForecast(points, t0, 2*time.Minute); !ok || math.Abs(value-14) > 1e-8 {
		t.Fatalf("forecast = %v, %v", value, ok)
	}
	if _, ok := linearForecast(points[:1], t0, time.Minute); ok {
		t.Fatal("fitted a single point")
	}
}

func TestForecastAlertRecordsEmail(t *testing.T) {
	e := newEnv(t)
	channel, err := e.channels.CreateNotificationChannel(e.ctx, &monitoringpb.CreateNotificationChannelRequest{Name: parent,
		NotificationChannel: &monitoringpb.NotificationChannel{Type: "email", Labels: map[string]string{"email_address": "local@example.test"}}})
	if err != nil {
		t.Fatal(err)
	}
	condition := threshold("Forecast", `metric.type="`+qType+`"`, gt, 12, 2*time.Minute,
		meanAligner(time.Minute, monitoringpb.Aggregation_REDUCE_NONE))
	condition.ForecastOptions = &monitoringpb.AlertPolicy_Condition_MetricThreshold_ForecastOptions{ForecastHorizon: durationpb.New(3 * time.Minute)}
	p := e.policy(&monitoringpb.AlertPolicy{DisplayName: "Forecast", NotificationChannels: []string{channel.Name},
		Conditions: []*monitoringpb.AlertPolicy_Condition{thresholdCondition("Forecast", condition)}})
	e.put(3)
	e.svc.Tick()
	if e.svc.OpenIncidents(project) != 0 {
		t.Fatal("opened an incident with only one sample")
	}
	e.clock.step(time.Minute)
	e.put(6)
	e.svc.Tick()
	if e.svc.OpenIncidents(project) != 1 {
		t.Fatalf("incidents = %+v, log = %v", e.incidents(), e.alertLog())
	}
	items, err := e.svc.Outbox(project, p.Name, 0)
	if err != nil || len(items) != 1 || items[0].Recipient != "local@example.test" || !strings.Contains(string(items[0].Payload), "Forecast") {
		t.Fatalf("outbox = %+v, %v", items, err)
	}
}

func TestMonitoredProjectSeries(t *testing.T) {
	e := newEnv(t)
	client, err := metricsscope.NewMetricsScopesClient(e.ctx, option.WithEndpoint(strings.TrimPrefix(e.url, "http://")), option.WithoutAuthentication(), option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	const name = "locations/global/metricsScopes/" + project
	operation, err := client.CreateMonitoredProject(e.ctx, &scopepb.CreateMonitoredProjectRequest{Parent: name,
		MonitoredProject: &scopepb.MonitoredProject{Name: "projects/warehouse"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := operation.Wait(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.metrics.CreateTimeSeries(e.ctx, &monitoringpb.CreateTimeSeriesRequest{Name: "projects/warehouse",
		TimeSeries: []*monitoringpb.TimeSeries{gauge(qType, nil, global(), t0, 2)}}); err != nil {
		t.Fatal(err)
	}
	if got := e.list(`metric.type="`+qType+`" AND project="warehouse"`, t0, t0, nil); len(got) != 1 || got[0].Points[0].Value.GetDoubleValue() != 2 {
		t.Fatalf("scoped series = %v", got)
	}
}

func TestMQLQueryRefusal(t *testing.T) {
	e := newEnv(t)
	client, err := monitoringclient.NewQueryClient(e.ctx, option.WithEndpoint(strings.TrimPrefix(e.url, "http://")), option.WithoutAuthentication(), option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_, err = client.QueryTimeSeries(e.ctx, &monitoringpb.QueryTimeSeriesRequest{Name: parent, Query: "fetch global"}).Next()
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("MQL query = %v", err)
	}
	response, err := http.Post(e.url+"/v3/"+parent+"/timeSeries:query", "application/json", strings.NewReader(`{"query":"fetch global"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if body, _ := io.ReadAll(response.Body); response.StatusCode != http.StatusNotImplemented || !strings.Contains(string(body), "Monitoring Query Language") {
		t.Fatalf("MQL REST response = %s, %s", response.Status, body)
	}
}

func TestPrometheusHistogram(t *testing.T) {
	e := newEnv(t)
	e.clock.step(time.Minute)
	kind := metric.MetricDescriptor_DELTA
	ts := gauge("custom.googleapis.com/latency", nil, global(), e.clock.now(), 0)
	ts.MetricKind = kind
	ts.Points[0].Interval.StartTime = timestamppb.New(t0)
	ts.Points[0].Value.Value = &monitoringpb.TypedValue_DistributionValue{DistributionValue: newDistribution([]float64{1, 2, 12}, &distribution.Distribution_BucketOptions{Options: &distribution.Distribution_BucketOptions_ExplicitBuckets{
		ExplicitBuckets: &distribution.Distribution_BucketOptions_Explicit{Bounds: []float64{0, 10, 20}},
	}})}
	if err := e.write(ts); err != nil {
		t.Fatal(err)
	}
	response, err := http.Get(e.url + "/v1/projects/" + project + prometheusPath +
		"query?query=" + url.QueryEscape("histogram_count(custom_googleapis_com:latency)"))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK || !strings.Contains(string(data), "\"3\"") {
		t.Fatalf("histogram count = %s (%v)", data, err)
	}
}
