package cloudwatch

import (
	"math"
	"testing"
	"time"

	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func TestInsightEvaluatorCLFFiltersAndRanking(t *testing.T) {
	def, err := parseInsightDefinition(`{
		"Schema":{"Name":"CloudWatchLogRule","Version":1},
		"LogFormat":"CLF","LogGroupNames":["edge-*"],"Fields":{"5":"request","6":"status"},
		"Contribution":{"Keys":["1"],"ValueOf":"7","Filters":[
			{"Match":"request","StartsWith":["GET "]},{"Match":"status","NotIn":["403"]},
			{"Match":"status","GreaterThan":399},{"Match":"7","IsPresent":true}
		]},"AggregateOn":"Sum"
	}`)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	event := func(group, ip, method, status, bytes string, offset time.Duration) awslocal.LogEvent {
		return awslocal.LogEvent{Group: group, Timestamp: start.Add(offset), Message: ip + ` - - [01/Dec/2026:10:00:00 +0000] "` + method + ` /a HTTP/1.1" ` + status + " " + bytes}
	}
	report := insightReportFor(def, &insightReportInput{StartTime: protocol.TimePtr(start), EndTime: protocol.TimePtr(start.Add(2 * time.Minute)), Period: 60,
		MaxContributorCount: ptr(int32(1)), OrderBy: "Maximum", Metrics: insightMetrics}, []awslocal.LogEvent{
		event("edge-a", "a", "GET", "400", "4", 0),
		event("edge-b", "a", "GET", "400", "5", time.Minute),
		event("edge-a", "b", "GET", "500", "7", time.Minute),
		event("edge-a", "c", "GET", "403", "50", 0),
		event("edge-a", "c", "POST", "400", "50", 0),
		event("edge-a", "c", "GET", "200", "50", 0),
		event("other", "c", "GET", "400", "50", 0),
		event("edge-a", "c", "GET", "400", "50", 2*time.Minute),
	})
	if report.AggregateValue != 16 || report.ApproximateUniqueCount != 2 || len(report.Contributors) != 1 || report.Contributors[0].Keys[0] != "b" {
		t.Fatalf("report = %+v", report)
	}
	if len(report.MetricDatapoints) != 2 {
		t.Fatalf("points = %+v", report.MetricDatapoints)
	}
	last := report.MetricDatapoints[1]
	if value(last.UniqueContributors) != 2 || value(last.Sum) != 12 || value(last.MaxContributorValue) != 7 ||
		value(last.Minimum) != 5 || value(last.Maximum) != 7 || value(last.Average) != 6 || value(last.SampleCount) != 2 {
		t.Fatalf("last bucket = %+v", last)
	}
}

func TestAnomalyBandTrainingAndExcludedRanges(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	history := series{}
	for i := 1; i <= 6; i++ {
		history[at.Add(-time.Duration(i)*24*time.Hour).UnixMilli()] = 10
	}
	for i := 1; i <= 7; i++ {
		history[at.Add(-time.Duration(i)*time.Minute).UnixMilli()] = 100
	}
	history[at.UnixMilli()] = 10000
	history[at.Add(-15*24*time.Hour).UnixMilli()] = 10000
	config := &AnomalyDetectorConfiguration{ExcludedTimeRanges: []Range{{StartTime: protocol.TimePtr(at.Add(-time.Hour)), EndTime: protocol.TimePtr(at)}}}
	lo, hi := anomalyBands(history, series{at.UnixMilli(): 10000}, 2, config)
	if len(lo) != 1 || math.Abs(lo[at.UnixMilli()]-10) > 1e-9 || math.Abs(hi[at.UnixMilli()]-10) > 1e-9 {
		t.Fatalf("band = %v %v", lo, hi)
	}
	lo, hi = anomalyBands(history, series{at.Add(-3 * 24 * time.Hour).UnixMilli(): 10}, 2, config)
	if len(lo) != 0 || len(hi) != 0 {
		t.Fatalf("training band = %v %v", lo, hi)
	}
}

func TestSuppressionTransitions(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	wait, ext := 20*time.Second, 40*time.Second
	at := func(seconds int) time.Time { return base.Add(time.Duration(seconds) * time.Second) }
	var state suppression
	for _, step := range []struct {
		now, transition, exit int
		alarm                 bool
		want                  string
		deadline              int
	}{
		{0, 0, -1, false, "WaitPeriod", 20},
		{15, -1, -1, false, "WaitPeriod", 20},
		{19, -1, -1, true, "Alarm", -1},
		{30, -1, 25, false, "ExtensionPeriod", 65},
		{32, 32, 25, false, "WaitPeriod", 52},
		{52, -1, 25, false, "", -1},
		{60, 60, 25, false, "WaitPeriod", 80},
		{80, -1, 25, false, "", -1},
	} {
		var changed, left time.Time
		if step.transition >= 0 {
			changed = at(step.transition)
		}
		if step.exit >= 0 {
			left = at(step.exit)
		}
		state = suppressionAt(state, at(step.now), changed, step.alarm, left, wait, ext)
		if state.Mode != step.want || step.deadline != -1 && !state.Until.Equal(at(step.deadline)) {
			t.Fatalf("at %d: got %+v, want %s through %d", step.now, state, step.want, step.deadline)
		}
	}
}

func TestStreamStatisticsAndOTLP(t *testing.T) {
	a := aggregate{sample: sample{Min: 1, Max: 100, Sum: 106, Count: 4, Values: []weighted{{Value: 1, Count: 1}, {Value: 2, Count: 1}, {Value: 3, Count: 1}, {Value: 100, Count: 1}}}}
	for stat, want := range map[string]float64{"IQM": 2.5, "tm75": 2, "TC(1:3)": 2, "TS(25%:75%)": 5, "PR(:3)": 75, "WM(1:3)": 2.25} {
		got, ok := extendedStreamStatistic(a, stat)
		if !ok || got != want {
			t.Errorf("%s = %g, %t, want %g", stat, got, ok, want)
		}
	}
	p := streamPoint{Account: "000000000000", Region: "us-east-1", Namespace: "Example", Name: "Data", Timestamp: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).UnixMilli(), Unit: "Bytes/Second",
		Dimensions: map[string]string{"Host": "local"}, Value: map[string]float64{"min": 1, "max": 4, "sum": 5, "count": 2, "p50": 2.5}}
	for _, legacy := range []bool{false, true} {
		raw, err := p.otlp("arn:aws:cloudwatch:us-east-1:000000000000:metric-stream/test", legacy)
		if err != nil {
			t.Fatal(err)
		}
		request, n := protowire.ConsumeBytes(raw)
		if n != len(raw) {
			t.Fatalf("bad record length %d of %d", n, len(raw))
		}
		field, typ, tag := protowire.ConsumeTag(request)
		if field != 1 || typ != protowire.BytesType || tag < 1 {
			t.Fatalf("bad request field %d / %d", field, typ)
		}
		payload, n := protowire.ConsumeBytes(request[tag:])
		if n != len(request)-tag {
			t.Fatalf("bad request payload: %d", n)
		}
		var rm metricspb.ResourceMetrics
		if err := proto.Unmarshal(payload, &rm); err != nil {
			t.Fatal(err)
		}
		metric := rm.ScopeMetrics[0].Metrics[0]
		point := metric.GetSummary().DataPoints[0]
		if metric.Name != "amazonaws.com/Example/Data" || metric.Unit != "By/s" || point.Count != 2 || point.Sum != 5 || len(point.QuantileValues) != 3 || point.QuantileValues[1].Value != 2.5 {
			t.Fatalf("metric = %s", metric)
		}
		if legacy {
			field, typ, _ := protowire.ConsumeTag(point.ProtoReflect().GetUnknown())
			if field != 1 || typ != protowire.BytesType || len(point.Attributes) != 0 {
				t.Fatalf("legacy point = %s", point)
			}
		} else if len(point.Attributes) != 3 || point.Attributes[2].Value.GetKvlistValue().Values[0].Key != "Host" {
			t.Fatalf("1.0 point = %s", point)
		}
	}
}
