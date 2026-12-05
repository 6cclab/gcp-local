package monitoring

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	ltype "google.golang.org/genproto/googleapis/logging/type"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"gcp-local/pkg/gcp/logging"
)

// The alerting loop, with a clock the tests step: write series with
// Google's Monitoring client, step the clock, call Tick, and read what
// arrived at a webhook, at Pub/Sub and in the log.

const qType = "custom.googleapis.com/q"

// hook is a webhook that records what it's sent.
type hook struct {
	mu    sync.Mutex
	srv   *httptest.Server
	got   []map[string]any
	auth  []string
	codes []int // answers to give, then 200
}

func newHook(t *testing.T) *hook {
	h := &hook{}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(b, &body)
		h.mu.Lock()
		h.got = append(h.got, body)
		u, p, _ := r.BasicAuth()
		h.auth = append(h.auth, u+":"+p+" "+r.Header.Get("Content-Type"))
		code := 200
		if len(h.codes) > 0 {
			code, h.codes = h.codes[0], h.codes[1:]
		}
		h.mu.Unlock()
		w.WriteHeader(code)
	}))
	t.Cleanup(h.srv.Close)
	return h
}

// states are the incident states received, in order.
func (h *hook) states() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, b := range h.got {
		out = append(out, b["incident"].(map[string]any)["state"].(string))
	}
	return out
}

func (h *hook) last() map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.got[len(h.got)-1]["incident"].(map[string]any)
}

func same(got, want []string) bool { return strings.Join(got, ",") == strings.Join(want, ",") }

type publisher struct {
	mu  sync.Mutex
	got []*pubsubpb.PublishRequest
}

func (p *publisher) Publish(_ context.Context, r *pubsubpb.PublishRequest) (*pubsubpb.PublishResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.got = append(p.got, r)
	return &pubsubpb.PublishResponse{MessageIds: []string{"1"}}, nil
}

func (e *env) channel(typ string, labels map[string]string) string {
	e.t.Helper()
	ch, err := e.channels.CreateNotificationChannel(e.ctx, &monitoringpb.CreateNotificationChannelRequest{Name: parent,
		NotificationChannel: &monitoringpb.NotificationChannel{Type: typ, DisplayName: typ + " channel", Labels: labels}})
	if err != nil {
		e.t.Fatal(err)
	}
	return ch.Name
}

func (e *env) webhook(h *hook) string {
	return e.channel("webhook_tokenauth", map[string]string{"url": h.srv.URL + "/alerts"})
}

func meanAligner(period time.Duration, reducer monitoringpb.Aggregation_Reducer, groupBy ...string) *monitoringpb.Aggregation {
	return &monitoringpb.Aggregation{PerSeriesAligner: monitoringpb.Aggregation_ALIGN_MEAN, AlignmentPeriod: durationpb.New(period), CrossSeriesReducer: reducer, GroupByFields: groupBy}
}

func threshold(name, filter string, cmp monitoringpb.ComparisonType, value float64, duration time.Duration, aggs ...*monitoringpb.Aggregation) *monitoringpb.AlertPolicy_Condition_MetricThreshold {
	return &monitoringpb.AlertPolicy_Condition_MetricThreshold{Filter: filter, Comparison: cmp, ThresholdValue: value, Duration: durationpb.New(duration), Aggregations: aggs}
}

func thresholdCondition(name string, c *monitoringpb.AlertPolicy_Condition_MetricThreshold) *monitoringpb.AlertPolicy_Condition {
	return &monitoringpb.AlertPolicy_Condition{DisplayName: name, Condition: &monitoringpb.AlertPolicy_Condition_ConditionThreshold{ConditionThreshold: c}}
}

func (e *env) policy(p *monitoringpb.AlertPolicy) *monitoringpb.AlertPolicy {
	e.t.Helper()
	if p.Combiner == monitoringpb.AlertPolicy_COMBINE_UNSPECIFIED {
		p.Combiner = monitoringpb.AlertPolicy_OR
	}
	out, err := e.alerts.CreateAlertPolicy(e.ctx, &monitoringpb.CreateAlertPolicyRequest{Name: parent, AlertPolicy: p})
	if err != nil {
		e.t.Fatal(err)
	}
	return out
}

// queuePolicy alerts when q's one-minute mean stays above 10 for duration.
func (e *env) queuePolicy(duration time.Duration, channels ...string) *monitoringpb.AlertPolicy {
	return e.policy(&monitoringpb.AlertPolicy{DisplayName: "Queue too deep", NotificationChannels: channels,
		Conditions: []*monitoringpb.AlertPolicy_Condition{thresholdCondition("depth", threshold("depth",
			`metric.type="`+qType+`" AND resource.type="global"`, gt, 10, duration, meanAligner(time.Minute, monitoringpb.Aggregation_REDUCE_NONE)))}})
}

// put writes q now.
func (e *env) put(v float64) {
	e.t.Helper()
	if err := e.write(gauge(qType, nil, global(), e.clock.now(), v)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) tick(step time.Duration) {
	e.clock.step(step)
	e.svc.Tick()
}

func (e *env) incidents() []Incident { return e.svc.Incidents(project, 0) }

// alertLog is the messages of gcp-local's alert log, oldest first.
func (e *env) alertLog() []string {
	e.t.Helper()
	resp, err := e.logs.ListLogEntries(e.ctx, &loggingpb.ListLogEntriesRequest{ResourceNames: []string{parent}, Filter: `logName="projects/` + project + `/logs/` + alertLogID + `"`, PageSize: 1000})
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, en := range resp.Entries {
		out = append(out, en.GetJsonPayload().AsMap()["message"].(string))
	}
	return out
}

func (e *env) alertLogHas(sub string) bool {
	for _, m := range e.alertLog() {
		if strings.Contains(m, sub) {
			return true
		}
	}
	return false
}

func TestIncidentOpensNotifiesAndCloses(t *testing.T) {
	e := newEnv(t)
	h := newHook(t)
	pol := e.queuePolicy(0, e.webhook(h))
	e.put(5)
	e.svc.Tick()
	if len(e.incidents()) != 0 {
		t.Fatalf("a value under the threshold opened an incident: %v", e.incidents())
	}
	e.clock.step(time.Minute)
	e.put(25)
	e.svc.Tick()
	inc := e.incidents()
	if len(inc) != 1 || inc[0].State != "open" || inc[0].Policy != "Queue too deep" || inc[0].PolicyName != pol.Name || !strings.Contains(inc[0].Summary, "above the threshold of 10 with a value of 25") {
		t.Fatalf("incidents: %+v", inc)
	}
	if !same(h.states(), []string{"open"}) {
		t.Fatalf("webhook got %v, want one open notification", h.states())
	}
	i := h.last()
	if i["policy_name"] != "Queue too deep" || i["observed_value"] != "25" || i["threshold_value"] != "10" || i["scoping_project_id"] != project || i["incident_id"] != inc[0].ID {
		t.Fatalf("payload: %v", i)
	}
	if !e.alertLogHas("opened for \"Queue too deep\"") || !e.alertLogHas("notified the webhook_tokenauth channel") {
		t.Fatalf("log: %v", e.alertLog())
	}

	// Still violating: no second incident, no second notification.
	e.clock.step(time.Minute)
	e.put(30)
	e.svc.Tick()
	if len(e.incidents()) != 1 || len(h.states()) != 1 {
		t.Fatalf("a repeat opened or notified again: %v %v", e.incidents(), h.states())
	}

	e.clock.step(time.Minute)
	e.put(3)
	e.svc.Tick()
	inc = e.incidents()
	if len(inc) != 1 || inc[0].State != "closed" || inc[0].Closed.IsZero() {
		t.Fatalf("incidents after recovery: %+v", inc)
	}
	if !same(h.states(), []string{"open", "closed"}) || h.last()["ended_at"] == nil {
		t.Fatalf("webhook got %v", h.states())
	}
	if n := e.svc.OpenIncidents(project); n != 0 {
		t.Fatalf("open incidents counted: %d", n)
	}
}

func TestDurationNeedsEveryPoint(t *testing.T) {
	e := newEnv(t)
	e.queuePolicy(3 * time.Minute)
	for i, v := range []float64{20, 20} {
		e.put(v)
		e.svc.Tick()
		if len(e.incidents()) != 0 {
			t.Fatalf("opened after %d of 3 minutes", i+1)
		}
		e.clock.step(time.Minute)
	}
	e.put(20)
	e.svc.Tick()
	if got := e.incidents(); len(got) != 1 {
		t.Fatalf("not open after 3 minutes over: %v", got)
	}
}

func TestMissingDataKeepsIncidentOpenUntilAutoClose(t *testing.T) {
	e := newEnv(t)
	e.policy(&monitoringpb.AlertPolicy{DisplayName: "Queue", AlertStrategy: &monitoringpb.AlertPolicy_AlertStrategy{AutoClose: durationpb.New(30 * time.Minute)},
		Conditions: []*monitoringpb.AlertPolicy_Condition{thresholdCondition("depth", threshold("depth", `metric.type="`+qType+`"`, gt, 10, 0, meanAligner(time.Minute, monitoringpb.Aggregation_REDUCE_NONE)))}})
	e.put(20)
	e.svc.Tick()
	if len(e.incidents()) != 1 {
		t.Fatal("no incident")
	}
	e.tick(20 * time.Minute) // data stopped
	if got := e.incidents(); got[0].State != "open" {
		t.Fatalf("closed after 20 minutes of no data, before auto_close: %+v", got)
	}
	e.tick(11 * time.Minute)
	if got := e.incidents(); got[0].State != "closed" || !e.alertLogHas("Auto-closed: no data for 30m0s") {
		t.Fatalf("not auto-closed: %+v %v", got, e.alertLog())
	}
}

func TestGroupByOpensIncidentPerLabelSet(t *testing.T) {
	e := newEnv(t)
	h := newHook(t)
	e.policy(&monitoringpb.AlertPolicy{DisplayName: "Node busy", NotificationChannels: []string{e.webhook(h)},
		Conditions: []*monitoringpb.AlertPolicy_Condition{thresholdCondition("cpu", threshold("cpu", `metric.type="custom.googleapis.com/cpu"`, gt, 0.8, 0,
			meanAligner(time.Minute, monitoringpb.Aggregation_REDUCE_MEAN, "resource.label.node_id")))}})
	cpu := func(a, b float64) {
		t.Helper()
		if err := e.write(gauge("custom.googleapis.com/cpu", nil, node("a"), e.clock.now(), a), gauge("custom.googleapis.com/cpu", nil, node("b"), e.clock.now(), b)); err != nil {
			t.Fatal(err)
		}
		e.svc.Tick()
	}
	cpu(0.9, 0.1)
	if got := e.incidents(); len(got) != 1 || !strings.Contains(got[0].Summary, "node_id=a") {
		t.Fatalf("node a only: %+v", got)
	}
	e.clock.step(time.Minute)
	cpu(0.95, 0.99)
	if got := e.incidents(); len(got) != 2 {
		t.Fatalf("both nodes: %+v", got)
	}
	e.clock.step(time.Minute)
	cpu(0.2, 0.99)
	open := 0
	for _, i := range e.incidents() {
		if i.State == "open" {
			open++
			if !strings.Contains(i.Summary, "node_id=b") {
				t.Fatalf("the open incident is %q, want node b's", i.Summary)
			}
		}
	}
	if open != 1 || !same(h.states(), []string{"open", "open", "closed"}) {
		t.Fatalf("open %d, notifications %v", open, h.states())
	}
}

func TestTriggerCountAndPercent(t *testing.T) {
	e := newEnv(t)
	cond := threshold("cpu", `metric.type="custom.googleapis.com/cpu"`, gt, 0.8, 0, meanAligner(time.Minute, monitoringpb.Aggregation_REDUCE_NONE))
	cond.Trigger = &monitoringpb.AlertPolicy_Condition_Trigger{Type: &monitoringpb.AlertPolicy_Condition_Trigger_Count{Count: 2}}
	e.policy(&monitoringpb.AlertPolicy{DisplayName: "Many nodes busy", Conditions: []*monitoringpb.AlertPolicy_Condition{thresholdCondition("cpu", cond)}})
	cpu := func(a, b, c float64) {
		t.Helper()
		var series []*monitoringpb.TimeSeries
		for id, v := range map[string]float64{"a": a, "b": b, "c": c} {
			series = append(series, gauge("custom.googleapis.com/cpu", nil, node(id), e.clock.now(), v))
		}
		if err := e.write(series...); err != nil {
			t.Fatal(err)
		}
		e.svc.Tick()
	}
	cpu(0.9, 0.1, 0.1)
	if len(e.incidents()) != 0 {
		t.Fatal("one busy node opened an incident that needs two")
	}
	e.clock.step(time.Minute)
	cpu(0.9, 0.9, 0.1)
	got := e.incidents()
	if len(got) != 1 || !strings.Contains(got[0].Summary, "2 of 3 series violate") {
		t.Fatalf("two busy nodes: %+v", got)
	}
	e.clock.step(time.Minute)
	cpu(0.9, 0.1, 0.1)
	if got := e.incidents(); got[0].State != "closed" {
		t.Fatalf("not closed when below the trigger: %+v", got)
	}
}

func TestRatioWithDenominator(t *testing.T) {
	e := newEnv(t)
	c := threshold("errors", `metric.type="custom.googleapis.com/errors"`, gt, 0.5, 0, meanAligner(time.Minute, monitoringpb.Aggregation_REDUCE_NONE))
	c.DenominatorFilter = `metric.type="custom.googleapis.com/requests"`
	e.policy(&monitoringpb.AlertPolicy{DisplayName: "Error ratio", Conditions: []*monitoringpb.AlertPolicy_Condition{thresholdCondition("errors", c)}})
	put := func(errs, reqs float64) {
		t.Helper()
		if err := e.write(gauge("custom.googleapis.com/errors", nil, global(), e.clock.now(), errs), gauge("custom.googleapis.com/requests", nil, global(), e.clock.now(), reqs)); err != nil {
			t.Fatal(err)
		}
		e.svc.Tick()
	}
	put(40, 100)
	if len(e.incidents()) != 0 {
		t.Fatal("0.4 opened an incident above 0.5")
	}
	e.clock.step(time.Minute)
	put(60, 100)
	if got := e.incidents(); len(got) != 1 || !strings.Contains(got[0].Summary, "value of 0.6") {
		t.Fatalf("ratio 0.6: %+v", got)
	}
}

func TestAbsenceOpensWhenSeriesStopsAndClosesWhenItReturns(t *testing.T) {
	e := newEnv(t)
	e.policy(&monitoringpb.AlertPolicy{DisplayName: "Worker silent", Conditions: []*monitoringpb.AlertPolicy_Condition{{DisplayName: "heartbeat",
		Condition: &monitoringpb.AlertPolicy_Condition_ConditionAbsent{ConditionAbsent: &monitoringpb.AlertPolicy_Condition_MetricAbsence{
			Filter: `metric.type="custom.googleapis.com/heartbeat"`, Duration: durationpb.New(5 * time.Minute)}}}}})
	e.svc.Tick()
	if len(e.incidents()) != 0 {
		t.Fatal("a metric that was never written is absent, but opened an incident")
	}
	beat := func() {
		t.Helper()
		if err := e.write(gauge("custom.googleapis.com/heartbeat", nil, global(), e.clock.now(), 1)); err != nil {
			t.Fatal(err)
		}
		e.svc.Tick()
	}
	beat()
	e.tick(4 * time.Minute)
	if len(e.incidents()) != 0 {
		t.Fatal("opened before the duration")
	}
	e.tick(2 * time.Minute)
	if got := e.incidents(); len(got) != 1 || got[0].State != "open" || !strings.Contains(got[0].Summary, "no data for 5m0s") {
		t.Fatalf("silent for 6 minutes: %+v", got)
	}
	beat()
	if got := e.incidents(); got[0].State != "closed" {
		t.Fatalf("not closed when data returned: %+v", got)
	}
}

func TestChannelTypes(t *testing.T) {
	pub := &publisher{}
	e := newEnvWith(t, func(o *Options) { o.PubSub = pub })
	h := newHook(t)
	basic := e.channel("webhook_basicauth", map[string]string{"url": h.srv.URL, "username": "ops", "password": "s3cret"})
	topic := e.channel("pubsub", map[string]string{"topic": "projects/" + project + "/topics/alerts"})
	email := e.channel("email", map[string]string{"email_address": "oncall@example.com"})
	e.queuePolicy(0, basic, topic, email)
	e.put(50)
	e.svc.Tick()

	if len(h.auth) != 1 || h.auth[0] != "ops:s3cret application/json; charset=utf-8" {
		t.Fatalf("basic auth webhook got %q", h.auth)
	}
	if len(pub.got) != 1 || pub.got[0].Topic != "projects/"+project+"/topics/alerts" {
		t.Fatalf("pubsub got %v", pub.got)
	}
	var msg struct {
		Version  string
		Incident map[string]any
	}
	if err := json.Unmarshal(pub.got[0].Messages[0].Data, &msg); err != nil || msg.Version != "1.2" || msg.Incident["state"] != "open" {
		t.Fatalf("pubsub message: %s (%v)", pub.got[0].Messages[0].Data, err)
	}
	if !e.alertLogHas("gcp-local doesn't send email notifications. It would have notified \"email channel\"") {
		t.Fatalf("log: %v", e.alertLog())
	}
}

func TestFailedNotificationIsLoggedAndDoesntStopTheRest(t *testing.T) {
	e := newEnv(t)
	bad, good := newHook(t), newHook(t)
	bad.codes = []int{500}
	e.queuePolicy(0, e.webhook(bad), e.webhook(good))
	e.put(50)
	e.svc.Tick()
	if len(good.states()) != 1 {
		t.Fatal("the second channel wasn't notified")
	}
	if !e.alertLogHas("wasn't notified. The webhook answered 500") {
		t.Fatalf("log: %v", e.alertLog())
	}
}

func TestNotificationPromptsAndSnooze(t *testing.T) {
	e := newEnv(t)
	h := newHook(t)
	p := e.policy(&monitoringpb.AlertPolicy{DisplayName: "Queue", NotificationChannels: []string{e.webhook(h)},
		AlertStrategy: &monitoringpb.AlertPolicy_AlertStrategy{NotificationPrompts: []monitoringpb.AlertPolicy_AlertStrategy_NotificationPrompt{monitoringpb.AlertPolicy_AlertStrategy_OPENED}},
		Conditions:    []*monitoringpb.AlertPolicy_Condition{thresholdCondition("depth", threshold("depth", `metric.type="`+qType+`"`, gt, 10, 0, meanAligner(time.Minute, monitoringpb.Aggregation_REDUCE_NONE)))}})
	e.put(50)
	e.svc.Tick()
	e.clock.step(time.Minute)
	e.put(1)
	e.svc.Tick()
	if !same(h.states(), []string{"open"}) || e.incidents()[0].State != "closed" {
		t.Fatalf("opened-only policy sent %v", h.states())
	}

	// A snooze keeps the channels quiet; the incident still opens.
	_, err := e.snoozes.CreateSnooze(e.ctx, &monitoringpb.CreateSnoozeRequest{Parent: parent, Snooze: &monitoringpb.Snooze{DisplayName: "Maintenance",
		Criteria: &monitoringpb.Snooze_Criteria{Policies: []string{p.Name}},
		Interval: &monitoringpb.TimeInterval{StartTime: timestamppb.New(e.clock.now()), EndTime: timestamppb.New(e.clock.now().Add(time.Hour))}}})
	if err != nil {
		t.Fatal(err)
	}
	e.clock.step(time.Minute)
	e.put(50)
	e.svc.Tick()
	if len(h.states()) != 1 || len(e.incidents()) != 2 || !e.alertLogHas("a snooze covers \"Queue\"") {
		t.Fatalf("snoozed: %v %v %v", h.states(), e.incidents(), e.alertLog())
	}
}

func TestDisabledAndDeletedPoliciesCloseTheirIncidents(t *testing.T) {
	e := newEnv(t)
	p := e.queuePolicy(0)
	e.put(50)
	e.svc.Tick()
	disabled := e.policy(&monitoringpb.AlertPolicy{DisplayName: "Other", Conditions: p.Conditions[:1]})
	_ = disabled
	e.clock.step(time.Minute)
	e.put(50)
	e.svc.Tick()
	if got := e.incidents(); len(got) != 2 || got[0].State != "open" {
		t.Fatalf("incidents: %+v", got)
	}
	// Disable the first policy through the API, as Terraform does.
	p.Enabled = wrapperspb.Bool(false)
	if _, err := e.alerts.UpdateAlertPolicy(e.ctx, &monitoringpb.UpdateAlertPolicyRequest{AlertPolicy: p}); err != nil {
		t.Fatal(err)
	}
	e.clock.step(time.Minute)
	e.put(50)
	e.svc.Tick()
	closed := 0
	for _, i := range e.incidents() {
		if i.State == "closed" && i.Policy == "Queue too deep" {
			closed++
		}
	}
	if closed != 1 || !e.alertLogHas("The alert policy is disabled.") {
		t.Fatalf("disabled policy's incident: %+v", e.incidents())
	}
	if err := e.alerts.DeleteAlertPolicy(e.ctx, &monitoringpb.DeleteAlertPolicyRequest{Name: disabled.Name}); err != nil {
		t.Fatal(err)
	}
	e.clock.step(time.Minute)
	e.put(50)
	e.svc.Tick()
	if n := e.svc.OpenIncidents(project); n != 0 || !e.alertLogHas("The alert policy was deleted.") {
		t.Fatalf("open after delete: %d %v", n, e.alertLog())
	}
}

func TestQueryLanguageConditionsAreSaidToBeUnsupportedOnce(t *testing.T) {
	e := newEnv(t)
	e.policy(&monitoringpb.AlertPolicy{DisplayName: "MQL", Conditions: []*monitoringpb.AlertPolicy_Condition{{DisplayName: "mql",
		Condition: &monitoringpb.AlertPolicy_Condition_ConditionMonitoringQueryLanguage{ConditionMonitoringQueryLanguage: &monitoringpb.AlertPolicy_Condition_MonitoringQueryLanguageCondition{Query: "fetch gce_instance"}}}}})
	e.policy(&monitoringpb.AlertPolicy{DisplayName: "PromQL", Conditions: []*monitoringpb.AlertPolicy_Condition{{DisplayName: "prom",
		Condition: &monitoringpb.AlertPolicy_Condition_ConditionPrometheusQueryLanguage{ConditionPrometheusQueryLanguage: &monitoringpb.AlertPolicy_Condition_PrometheusQueryLanguageCondition{Query: "up == 0"}}}}})
	e.svc.Tick()
	e.tick(time.Minute)
	var n int
	for _, m := range e.alertLog() {
		if strings.Contains(m, "doesn't run Monitoring Query Language") || strings.Contains(m, "doesn't run PromQL") {
			n++
		}
	}
	if n != 2 || len(e.incidents()) != 0 {
		t.Fatalf("expected each unsupported condition said once, got %d: %v", n, e.alertLog())
	}
}

func TestUnsupportedAggregatorIsSaid(t *testing.T) {
	e := newEnv(t)
	e.policy(&monitoringpb.AlertPolicy{DisplayName: "P99", Conditions: []*monitoringpb.AlertPolicy_Condition{thresholdCondition("p99",
		threshold("p99", `metric.type="`+qType+`"`, gt, 1, 0, &monitoringpb.Aggregation{PerSeriesAligner: monitoringpb.Aggregation_ALIGN_PERCENTILE_99, AlignmentPeriod: durationpb.New(time.Minute)}))}})
	e.svc.Tick()
	if !e.alertLogHas("ALIGN_PERCENTILE_99 isn't emulated") {
		t.Fatalf("log: %v", e.alertLog())
	}
}

func TestLogMatchOpensIncidentAndRateLimitsNotifications(t *testing.T) {
	e := newEnv(t)
	h := newHook(t)
	e.policy(&monitoringpb.AlertPolicy{DisplayName: "Errors in logs", NotificationChannels: []string{e.webhook(h)},
		AlertStrategy: &monitoringpb.AlertPolicy_AlertStrategy{NotificationRateLimit: &monitoringpb.AlertPolicy_AlertStrategy_NotificationRateLimit{Period: durationpb.New(10 * time.Minute)},
			AutoClose: durationpb.New(time.Hour)},
		Conditions: []*monitoringpb.AlertPolicy_Condition{{DisplayName: "errors", Condition: &monitoringpb.AlertPolicy_Condition_ConditionMatchedLog{
			ConditionMatchedLog: &monitoringpb.AlertPolicy_Condition_LogMatch{Filter: `textPayload:"payment" OR jsonPayload.event="incident_opened"`}}}}})
	logLine := func(sev ltype.LogSeverity, text string) {
		e.logs.Write(&loggingpb.LogEntry{LogName: "projects/" + project + "/logs/app", Severity: sev, Timestamp: timestamppb.New(e.clock.now()),
			Resource: global(), Payload: &loggingpb.LogEntry_TextPayload{TextPayload: text}})
	}
	logLine(ltype.LogSeverity_INFO, "all fine")
	logLine(ltype.LogSeverity_ERROR, "database down")
	e.tick(time.Minute)
	if len(e.incidents()) != 0 {
		t.Fatalf("entries that don't match opened an incident: %v", e.incidents())
	}
	logLine(ltype.LogSeverity_ERROR, "payment failed: card declined")
	e.tick(time.Minute)
	got := e.incidents()
	if len(got) != 1 || !strings.Contains(got[0].Summary, "1 log entries matched") || !strings.Contains(got[0].Summary, "card declined") || !same(h.states(), []string{"open"}) {
		t.Fatalf("after a match: %+v %v", got, h.states())
	}
	// The incident's own log entry matches the filter, and mustn't count.
	e.tick(time.Minute)
	if got := e.incidents(); !strings.Contains(got[0].Summary, "card declined") {
		t.Fatalf("the alert log fed back into the condition: %q", got[0].Summary)
	}
	// A second match within the period joins the incident without a new notification.
	logLine(ltype.LogSeverity_ERROR, "payment failed again")
	e.tick(time.Minute)
	if len(e.incidents()) != 1 || len(h.states()) != 1 {
		t.Fatalf("rate limit: %d incidents, %d notifications", len(e.incidents()), len(h.states()))
	}
	// Once the period has passed, the next match notifies again.
	e.clock.step(10 * time.Minute)
	logLine(ltype.LogSeverity_ERROR, "payment failed once more")
	e.svc.Tick()
	if len(e.incidents()) != 1 || len(h.states()) != 2 {
		t.Fatalf("after the period: %d incidents, %d notifications", len(e.incidents()), len(h.states()))
	}
	e.tick(30 * time.Minute)
	if len(e.incidents()) != 1 || e.incidents()[0].State != "open" {
		t.Fatalf("closed before auto_close: %+v", e.incidents())
	}
	e.tick(31 * time.Minute)
	if got := e.incidents(); got[0].State != "closed" || len(h.states()) != 2 {
		t.Fatalf("after auto_close: %+v, %d notifications (a log match incident isn't announced when it closes)", got, len(h.states()))
	}
}

func TestIncidentsSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	clk := &clock{t: t0}
	mk := func() (*Service, *logging.Service) {
		l, err := logging.Open(dir, logging.Options{Now: clk.now})
		if err != nil {
			t.Fatal(err)
		}
		s, err := Open(dir, Options{Logs: l, Now: clk.now, EvalEvery: -1})
		if err != nil {
			t.Fatal(err)
		}
		return s, l
	}
	s, l := mk()
	ctx := context.Background()
	if _, err := s.CreateAlertPolicy(ctx, &monitoringpb.CreateAlertPolicyRequest{Name: parent, AlertPolicy: &monitoringpb.AlertPolicy{DisplayName: "Queue", Combiner: monitoringpb.AlertPolicy_OR,
		Conditions: []*monitoringpb.AlertPolicy_Condition{thresholdCondition("depth", threshold("depth", `metric.type="`+qType+`"`, gt, 10, 0, meanAligner(time.Minute, monitoringpb.Aggregation_REDUCE_NONE)))}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTimeSeries(ctx, &monitoringpb.CreateTimeSeriesRequest{Name: parent, TimeSeries: []*monitoringpb.TimeSeries{gauge(qType, nil, global(), clk.now(), 50)}}); err != nil {
		t.Fatal(err)
	}
	s.Tick()
	s.Close()
	l.Close()
	s, l = mk()
	defer l.Close()
	defer s.Close()
	clk.step(time.Minute)
	s.CreateTimeSeries(ctx, &monitoringpb.CreateTimeSeriesRequest{Name: parent, TimeSeries: []*monitoringpb.TimeSeries{gauge(qType, nil, global(), clk.now(), 50)}})
	s.Tick()
	if got := s.Incidents(project, 0); len(got) != 1 || got[0].State != "open" {
		t.Fatalf("after a restart: %+v (one incident, still open, not a second one)", got)
	}
}

// ---- Uptime checks ----

func (e *env) uptimeCheck(url string) *monitoringpb.UptimeCheckConfig {
	e.t.Helper()
	host, port, _ := net.SplitHostPort(strings.TrimPrefix(url, "http://"))
	n, _ := strconv.Atoi(port)
	c, err := e.uptime.CreateUptimeCheckConfig(e.ctx, &monitoringpb.CreateUptimeCheckConfigRequest{Parent: parent, UptimeCheckConfig: &monitoringpb.UptimeCheckConfig{
		DisplayName: "Shop", Timeout: durationpb.New(5 * time.Second),
		Resource:         &monitoringpb.UptimeCheckConfig_MonitoredResource{MonitoredResource: &monitoredres.MonitoredResource{Type: "uptime_url", Labels: map[string]string{"host": host}}},
		CheckRequestType: &monitoringpb.UptimeCheckConfig_HttpCheck_{HttpCheck: &monitoringpb.UptimeCheckConfig_HttpCheck{Port: int32(n), Path: "/health"}}}})
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

func (e *env) passed() string {
	e.t.Helper()
	return show(e.list(`metric.type="`+checkPassedType+`"`, e.clock.now().Add(-time.Hour), e.clock.now(), nil))
}

func TestUptimeCheckRecordsResultsAndDrivesAlerts(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	code, hits := 200, 0
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		hits++
		if r.URL.Path != "/health" {
			w.WriteHeader(404)
			return
		}
		w.WriteHeader(code)
	}))
	t.Cleanup(target.Close)
	e.uptimeCheck(target.URL)
	e.svc.Tick()
	if got := e.passed(); !strings.Contains(got, "1@12:00:00") {
		t.Fatalf("a passing check: %q", got)
	}
	if lat := e.list(`metric.type="`+requestLatencyType+`"`, t0.Add(-time.Hour), e.clock.now(), nil); len(lat) != 1 || lat[0].Points[0].Value.GetDistributionValue().Count != 1 {
		t.Fatalf("request latency: %v", lat)
	}
	e.svc.Tick() // nothing is due
	mu.Lock()
	if hits != 1 {
		t.Fatalf("the check ran %d times in one period", hits)
	}
	code = 503
	mu.Unlock()
	e.tick(time.Minute)
	if got := e.passed(); !strings.Contains(got, "0@12:01:00") {
		t.Fatalf("a failing check: %q", got)
	}
}

func TestUptimeFailureOpensAnAlert(t *testing.T) {
	e := newEnv(t)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	t.Cleanup(target.Close)
	e.uptimeCheck(target.URL)
	h := newHook(t)
	e.policy(&monitoringpb.AlertPolicy{DisplayName: "Shop is down", NotificationChannels: []string{e.webhook(h)},
		Conditions: []*monitoringpb.AlertPolicy_Condition{thresholdCondition("check failing", threshold("check failing",
			`metric.type="`+checkPassedType+`"`, lt, 1, 0, &monitoringpb.Aggregation{PerSeriesAligner: monitoringpb.Aggregation_ALIGN_MIN, AlignmentPeriod: durationpb.New(time.Minute)}))}})
	e.svc.Tick()
	if got := e.incidents(); len(got) != 1 || got[0].State != "open" || !same(h.states(), []string{"open"}) {
		t.Fatalf("failing check: %+v %v", got, h.states())
	}
	if m := h.last()["resource"].(map[string]any); m["type"] != "uptime_url" {
		t.Fatalf("resource: %v", m)
	}
}

func TestTCPUptimeCheck(t *testing.T) {
	e := newEnv(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	host, port, _ := net.SplitHostPort(l.Addr().String())
	n, _ := strconv.Atoi(port)
	if _, err := e.uptime.CreateUptimeCheckConfig(e.ctx, &monitoringpb.CreateUptimeCheckConfigRequest{Parent: parent, UptimeCheckConfig: &monitoringpb.UptimeCheckConfig{
		DisplayName: "Database", Timeout: durationpb.New(5 * time.Second),
		Resource:         &monitoringpb.UptimeCheckConfig_MonitoredResource{MonitoredResource: &monitoredres.MonitoredResource{Type: "uptime_url", Labels: map[string]string{"host": host}}},
		CheckRequestType: &monitoringpb.UptimeCheckConfig_TcpCheck_{TcpCheck: &monitoringpb.UptimeCheckConfig_TcpCheck{Port: int32(n)}}}}); err != nil {
		t.Fatal(err)
	}
	e.svc.Tick()
	if got := e.passed(); !strings.Contains(got, "1@12:00:00") {
		t.Fatalf("open port: %q", got)
	}
	l.Close()
	e.tick(time.Minute)
	if got := e.passed(); !strings.Contains(got, "0@12:01:00") {
		t.Fatalf("closed port: %q", got)
	}
}

// A config copied from a real project names real hosts: gcp-local neither
// probes them nor sends them alerts.
func TestNothingLeavesThisMachine(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	var remote []string
	e.svc.opts.Client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() == "127.0.0.1" {
			return http.DefaultTransport.RoundTrip(r)
		}
		mu.Lock()
		defer mu.Unlock()
		remote = append(remote, r.URL.Host)
		return nil, errors.New("no network in this test")
	})}
	good := newHook(t)
	e.queuePolicy(0, e.channel("webhook_tokenauth", map[string]string{"url": "https://oncall.example.com/alerts"}), e.webhook(good))
	if _, err := e.uptime.CreateUptimeCheckConfig(e.ctx, &monitoringpb.CreateUptimeCheckConfigRequest{Parent: parent, UptimeCheckConfig: &monitoringpb.UptimeCheckConfig{
		DisplayName: "Production", Timeout: durationpb.New(5 * time.Second),
		Resource:         &monitoringpb.UptimeCheckConfig_MonitoredResource{MonitoredResource: &monitoredres.MonitoredResource{Type: "uptime_url", Labels: map[string]string{"host": "shop.example.com"}}},
		CheckRequestType: &monitoringpb.UptimeCheckConfig_HttpCheck_{HttpCheck: &monitoringpb.UptimeCheckConfig_HttpCheck{Port: 443, UseSsl: true, Path: "/"}}}}); err != nil {
		t.Fatal(err)
	}
	e.put(50)
	e.svc.Tick()
	mu.Lock()
	if len(remote) > 0 {
		t.Errorf("requests left this machine: %v", remote)
	}
	mu.Unlock()
	if len(good.states()) != 1 {
		t.Error("the local webhook wasn't notified")
	}
	if !e.alertLogHas("Not sent: oncall.example.com isn't on this machine") {
		t.Errorf("no word about the remote webhook: %v", e.alertLog())
	}
	if !e.alertLogHas(`Uptime check "Production" checks shop.example.com, which isn't on this machine`) {
		t.Errorf("no word about the remote uptime check: %v", e.alertLog())
	}
	if got := e.passed(); got != "" {
		t.Errorf("the remote check recorded %q", got)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
