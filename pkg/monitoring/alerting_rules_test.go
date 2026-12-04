package monitoring

import (
	"encoding/json"
	"testing"
	"time"

	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/genproto/googleapis/api/metric"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/protobuf/types/known/durationpb"
)

const (
	gt = monitoringpb.ComparisonType_COMPARISON_GT
	lt = monitoringpb.ComparisonType_COMPARISON_LT
)

func TestCompareValue(t *testing.T) {
	for _, c := range []struct {
		cmp  monitoringpb.ComparisonType
		v, t float64
		want bool
	}{
		{gt, 5, 5, false}, {gt, 6, 5, true},
		{monitoringpb.ComparisonType_COMPARISON_GE, 5, 5, true}, {monitoringpb.ComparisonType_COMPARISON_GE, 4, 5, false},
		{lt, 4, 5, true}, {lt, 5, 5, false},
		{monitoringpb.ComparisonType_COMPARISON_LE, 5, 5, true}, {monitoringpb.ComparisonType_COMPARISON_LE, 6, 5, false},
		{monitoringpb.ComparisonType_COMPARISON_EQ, 5, 5, true}, {monitoringpb.ComparisonType_COMPARISON_EQ, 5, 6, false},
		{monitoringpb.ComparisonType_COMPARISON_NE, 5, 6, true}, {monitoringpb.ComparisonType_COMPARISON_NE, 5, 5, false},
		{monitoringpb.ComparisonType_COMPARISON_UNSPECIFIED, 5, 5, false},
	} {
		if got := compareValue(c.cmp, c.v, c.t); got != c.want {
			t.Errorf("%v %v %v = %v, want %v", c.v, c.cmp, c.t, got, c.want)
		}
	}
}

func TestWindowPoints(t *testing.T) {
	m := time.Minute
	for _, c := range []struct {
		d, p time.Duration
		want int
	}{{0, m, 1}, {5 * m, m, 5}, {150 * time.Second, m, 3}, {m, 5 * m, 1}, {10 * m, 5 * m, 2}} {
		if got := windowPoints(c.d, c.p); got != c.want {
			t.Errorf("windowPoints(%v, %v) = %d, want %d", c.d, c.p, got, c.want)
		}
	}
}

func TestJudge(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 10, 0, 0, time.UTC)
	m := time.Minute
	at := func(minutesAgo int, v float64) sample { return sample{now.Add(-time.Duration(minutesAgo) * m), v} }
	over := func(v float64) bool { return v > 10 }
	const (
		unspec   = monitoringpb.AlertPolicy_Condition_EVALUATION_MISSING_DATA_UNSPECIFIED
		active   = monitoringpb.AlertPolicy_Condition_EVALUATION_MISSING_DATA_ACTIVE
		inactive = monitoringpb.AlertPolicy_Condition_EVALUATION_MISSING_DATA_INACTIVE
	)
	for _, c := range []struct {
		name    string
		pts     []sample
		need    int
		missing monitoringpb.AlertPolicy_Condition_EvaluationMissingData
		want    verdict
	}{
		{"latest point violates", []sample{at(0, 11)}, 1, unspec, violated},
		{"latest point is at the threshold", []sample{at(0, 10)}, 1, unspec, healthy},
		{"every point of the duration violates", []sample{at(0, 20), at(1, 30), at(2, 11)}, 3, unspec, violated},
		{"one point of the duration doesn't", []sample{at(0, 20), at(1, 3), at(2, 11)}, 3, unspec, healthy},
		{"a gap leaves the window undecided", []sample{at(0, 20), at(2, 11)}, 3, unspec, pending},
		{"a gap counts as violating when missing data is active", []sample{at(0, 20), at(2, 11)}, 3, active, violated},
		{"a gap counts as healthy when missing data is inactive", []sample{at(0, 20), at(2, 11)}, 3, inactive, healthy},
		{"a healthy point decides even with a gap", []sample{at(0, 20), at(2, 1)}, 3, active, healthy},
		{"points older than the window don't count", []sample{at(5, 99)}, 2, unspec, noData},
		{"no points at all, missing data active", nil, 1, active, violated},
		{"no points at all, missing data inactive", nil, 1, inactive, healthy},
		{"points off the period's anchors aren't the window's", []sample{{now.Add(-30 * time.Second), 99}}, 1, unspec, noData},
	} {
		if got := judge(c.pts, now, m, c.need, over, c.missing); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestTriggered(t *testing.T) {
	count := func(n int32) *monitoringpb.AlertPolicy_Condition_Trigger {
		return &monitoringpb.AlertPolicy_Condition_Trigger{Type: &monitoringpb.AlertPolicy_Condition_Trigger_Count{Count: n}}
	}
	percent := func(p float64) *monitoringpb.AlertPolicy_Condition_Trigger {
		return &monitoringpb.AlertPolicy_Condition_Trigger{Type: &monitoringpb.AlertPolicy_Condition_Trigger_Percent{Percent: p}}
	}
	for _, c := range []struct {
		bad, total int
		t          *monitoringpb.AlertPolicy_Condition_Trigger
		want       bool
	}{
		{0, 4, nil, false}, {1, 4, nil, true},
		{1, 4, count(2), false}, {2, 4, count(2), true},
		{1, 4, percent(50), false}, {2, 4, percent(50), true}, {3, 4, percent(50), true},
		{0, 0, percent(50), false}, {1, 0, percent(50), false},
	} {
		if got := triggered(c.bad, c.total, c.t); got != c.want {
			t.Errorf("triggered(%d of %d, %v) = %v, want %v", c.bad, c.total, c.t, got, c.want)
		}
	}
}

func TestDivide(t *testing.T) {
	res := &monitoredres.MonitoredResource{Type: "global"}
	mk := func(vals map[int]float64) *monitoringpb.TimeSeries {
		ts := &monitoringpb.TimeSeries{Metric: &metric.Metric{Type: "x"}, Resource: res}
		for min, v := range vals {
			ts.Points = append(ts.Points, point(t0.Add(time.Duration(min)*time.Minute), v))
		}
		return ts
	}
	got := divide(mk(map[int]float64{0: 3, 1: 1, 2: 5, 3: 2}), mk(map[int]float64{0: 6, 1: 0, 3: 8}))
	if show([]*monitoringpb.TimeSeries{got}) != ": 0.25@12:03:00 0.5@12:00:00" && show([]*monitoringpb.TimeSeries{got}) != ": 0.5@12:00:00 0.25@12:03:00" {
		t.Fatalf("ratio: %s", show([]*monitoringpb.TimeSeries{got}))
	}
	if len(got.Points) != 2 {
		t.Fatalf("a zero denominator or a missing one drops the point: got %d points", len(got.Points))
	}
}

func TestLabelKeyIgnoresMetricType(t *testing.T) {
	a := &monitoringpb.TimeSeries{Metric: &metric.Metric{Type: "a", Labels: map[string]string{"k": "v"}}, Resource: &monitoredres.MonitoredResource{Type: "global", Labels: map[string]string{"z": "1"}}}
	b := &monitoringpb.TimeSeries{Metric: &metric.Metric{Type: "b", Labels: map[string]string{"k": "v"}}, Resource: &monitoredres.MonitoredResource{Type: "global", Labels: map[string]string{"z": "1"}}}
	c := &monitoringpb.TimeSeries{Metric: &metric.Metric{Type: "b", Labels: map[string]string{"k": "w"}}, Resource: b.Resource}
	if labelKey(a) != labelKey(b) || labelKey(a) == labelKey(c) {
		t.Fatalf("keys: %q %q %q", labelKey(a), labelKey(b), labelKey(c))
	}
}

func TestConditionAggregations(t *testing.T) {
	aggs, period := conditionAggregations(nil)
	if period != time.Minute || aggs[0].PerSeriesAligner != monitoringpb.Aggregation_ALIGN_NEXT_OLDER {
		t.Fatalf("default: %v %v", aggs, period)
	}
	own := []*monitoringpb.Aggregation{{PerSeriesAligner: monitoringpb.Aggregation_ALIGN_MEAN, AlignmentPeriod: durationpb.New(5 * time.Minute)}}
	if got, period := conditionAggregations(own); period != 5*time.Minute || got[0] != own[0] {
		t.Fatalf("own: %v %v", got, period)
	}
}

func TestNotificationRules(t *testing.T) {
	policy := func(prompts ...monitoringpb.AlertPolicy_AlertStrategy_NotificationPrompt) *monitoringpb.AlertPolicy {
		return &monitoringpb.AlertPolicy{AlertStrategy: &monitoringpb.AlertPolicy_AlertStrategy{NotificationPrompts: prompts}}
	}
	opened, closed := monitoringpb.AlertPolicy_AlertStrategy_OPENED, monitoringpb.AlertPolicy_AlertStrategy_CLOSED
	for _, c := range []struct {
		name            string
		p               *monitoringpb.AlertPolicy
		closing, logged bool
		want            bool
	}{
		{"default announces opening", policy(), false, false, true},
		{"default announces closing", policy(), true, false, true},
		{"opened only skips closing", policy(opened), true, false, false},
		{"closed only skips opening", policy(closed), false, false, false},
		{"a log match is announced when it opens", policy(), false, true, true},
		{"a log match isn't announced when it closes", policy(), true, true, false},
	} {
		if got := notifyOn(c.p, c.closing, c.logged); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
	now := t0.Add(10 * time.Minute)
	if rateLimited(time.Time{}, now, 5*time.Minute) || !rateLimited(now.Add(-4*time.Minute), now, 5*time.Minute) || rateLimited(now.Add(-5*time.Minute), now, 5*time.Minute) {
		t.Fatal("rate limit: nothing sent yet isn't limited, 4m ago is, 5m ago isn't")
	}
	if autoCloseAfter(&monitoringpb.AlertPolicy{}) != 7*24*time.Hour ||
		autoCloseAfter(&monitoringpb.AlertPolicy{AlertStrategy: &monitoringpb.AlertPolicy_AlertStrategy{AutoClose: durationpb.New(time.Hour)}}) != time.Hour {
		t.Fatal("auto close default is seven days")
	}
}

func TestIncidentPayloadIsGoogles(t *testing.T) {
	p := &monitoringpb.AlertPolicy{DisplayName: "Queue too deep", UserLabels: map[string]string{"team": "orders"},
		Documentation: &monitoringpb.AlertPolicy_Documentation{Content: "Scale up.", MimeType: "text/markdown", Subject: "Queue"},
		Conditions: []*monitoringpb.AlertPolicy_Condition{{Name: "projects/p/alertPolicies/1/conditions/2", DisplayName: "depth",
			Condition: &monitoringpb.AlertPolicy_Condition_ConditionThreshold{ConditionThreshold: &monitoringpb.AlertPolicy_Condition_MetricThreshold{Filter: "metric.type=\"x\"", ThresholdValue: 10}}}}}
	inc := &incident{ID: "0.abc", PolicyDisplay: p.DisplayName, Condition: p.Conditions[0].Name, ConditionDisplay: "depth", Opened: t0, Summary: "depth is above 10",
		MetricType: "custom.googleapis.com/q", ResourceType: "global", ResourceLabels: map[string]string{"project_id": "my-project"}, Threshold: 10, Observed: 25}
	raw, err := json.Marshal(incidentPayload("my-project", p, inc, false))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Version  string
		Incident map[string]any
	}
	json.Unmarshal(raw, &got)
	i := got.Incident
	if got.Version != "1.2" || i["incident_id"] != "0.abc" || i["state"] != "open" || i["ended_at"] != nil || i["policy_name"] != "Queue too deep" ||
		i["scoping_project_id"] != "my-project" || i["started_at"] != float64(t0.Unix()) || i["observed_value"] != "25" || i["threshold_value"] != "10" ||
		i["summary"] != "depth is above 10" || i["condition_name"] != "depth" {
		t.Fatalf("payload: %s", raw)
	}
	if c := i["condition"].(map[string]any); c["displayName"] != "depth" || c["conditionThreshold"] == nil {
		t.Fatalf("condition: %v", i["condition"])
	}
	if d := i["documentation"].(map[string]any); d["content"] != "Scale up." || d["subject"] != "Queue" {
		t.Fatalf("documentation: %v", i["documentation"])
	}
	inc.Closed = t0.Add(time.Hour)
	raw, _ = json.Marshal(incidentPayload("my-project", p, inc, true))
	json.Unmarshal(raw, &got)
	if got.Incident["state"] != "closed" || got.Incident["ended_at"] != float64(inc.Closed.Unix()) {
		t.Fatalf("closed payload: %s", raw)
	}
}

func TestStatusAndContentRules(t *testing.T) {
	h := func(codes ...*monitoringpb.UptimeCheckConfig_HttpCheck_ResponseStatusCode) *monitoringpb.UptimeCheckConfig_HttpCheck {
		return &monitoringpb.UptimeCheckConfig_HttpCheck{AcceptedResponseStatusCodes: codes}
	}
	value := func(v int32) *monitoringpb.UptimeCheckConfig_HttpCheck_ResponseStatusCode {
		return &monitoringpb.UptimeCheckConfig_HttpCheck_ResponseStatusCode{StatusCode: &monitoringpb.UptimeCheckConfig_HttpCheck_ResponseStatusCode_StatusValue{StatusValue: v}}
	}
	class := func(c monitoringpb.UptimeCheckConfig_HttpCheck_ResponseStatusCode_StatusClass) *monitoringpb.UptimeCheckConfig_HttpCheck_ResponseStatusCode {
		return &monitoringpb.UptimeCheckConfig_HttpCheck_ResponseStatusCode{StatusCode: &monitoringpb.UptimeCheckConfig_HttpCheck_ResponseStatusCode_StatusClass_{StatusClass: c}}
	}
	for _, c := range []struct {
		h    *monitoringpb.UptimeCheckConfig_HttpCheck
		code int
		want bool
	}{
		{h(), 200, true}, {h(), 204, true}, {h(), 301, false}, {h(), 500, false},
		{h(value(404)), 404, true}, {h(value(404)), 200, false},
		{h(class(monitoringpb.UptimeCheckConfig_HttpCheck_ResponseStatusCode_STATUS_CLASS_3XX)), 302, true},
		{h(class(monitoringpb.UptimeCheckConfig_HttpCheck_ResponseStatusCode_STATUS_CLASS_3XX)), 200, false},
		{h(class(monitoringpb.UptimeCheckConfig_HttpCheck_ResponseStatusCode_STATUS_CLASS_ANY)), 503, true},
	} {
		if got := statusAccepted(c.h, c.code); got != c.want {
			t.Errorf("status %d with %v: got %v", c.code, c.h.AcceptedResponseStatusCodes, got)
		}
	}
	cm := func(m monitoringpb.UptimeCheckConfig_ContentMatcher_ContentMatcherOption, s string) *monitoringpb.UptimeCheckConfig_ContentMatcher {
		return &monitoringpb.UptimeCheckConfig_ContentMatcher{Matcher: m, Content: s}
	}
	const (
		contains    = monitoringpb.UptimeCheckConfig_ContentMatcher_CONTAINS_STRING
		notContains = monitoringpb.UptimeCheckConfig_ContentMatcher_NOT_CONTAINS_STRING
		matches     = monitoringpb.UptimeCheckConfig_ContentMatcher_MATCHES_REGEX
		notMatches  = monitoringpb.UptimeCheckConfig_ContentMatcher_NOT_MATCHES_REGEX
	)
	for _, c := range []struct {
		ms   []*monitoringpb.UptimeCheckConfig_ContentMatcher
		want bool
	}{
		{nil, true},
		{[]*monitoringpb.UptimeCheckConfig_ContentMatcher{cm(contains, "ok")}, true},
		{[]*monitoringpb.UptimeCheckConfig_ContentMatcher{cm(contains, "fine")}, false},
		{[]*monitoringpb.UptimeCheckConfig_ContentMatcher{cm(notContains, "fine")}, true},
		{[]*monitoringpb.UptimeCheckConfig_ContentMatcher{cm(notContains, "ok")}, false},
		{[]*monitoringpb.UptimeCheckConfig_ContentMatcher{cm(matches, `^st[a-z]+: ok$`)}, true},
		{[]*monitoringpb.UptimeCheckConfig_ContentMatcher{cm(notMatches, `^st[a-z]+: ok$`)}, false},
		{[]*monitoringpb.UptimeCheckConfig_ContentMatcher{cm(contains, "ok"), cm(contains, "fine")}, false},
		{[]*monitoringpb.UptimeCheckConfig_ContentMatcher{cm(monitoringpb.UptimeCheckConfig_ContentMatcher_MATCHES_JSON_PATH, "$.a")}, false},
	} {
		if got := contentMatches(c.ms, "status: ok"); got != c.want {
			t.Errorf("matchers %v: got %v", c.ms, got)
		}
	}
}
