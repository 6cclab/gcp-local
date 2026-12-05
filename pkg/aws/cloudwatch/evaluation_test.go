package cloudwatch

import (
	"maps"
	"strings"
	"testing"
	"time"
)

func TestStatistics(t *testing.T) {
	a, err := datumSample(MetricDatum{Values: []float64{1, 3, 5}, Counts: []float64{1, 2, 1}})
	if err != nil {
		t.Fatal(err)
	}
	st, err := datumSample(MetricDatum{StatisticValues: &StatisticSet{SampleCount: ptr(2.0), Sum: ptr(14.0), Minimum: ptr(7.0), Maximum: ptr(7.0)}})
	if err != nil {
		t.Fatal(err)
	}
	data := buckets([]storedSample{{sample: a, ts: 1000, unit: "Count"}, {sample: st, ts: 2000, unit: "Count"}}, 60, time.Unix(0, 0), true)[bucket{unit: "Count"}]
	for _, test := range []struct {
		stat string
		want float64
	}{
		{"SampleCount", 6}, {"Average", 26.0 / 6}, {"Sum", 26}, {"Minimum", 1}, {"Maximum", 7}, {"p50", 4}, {"p99", 7},
	} {
		if got, ok := statistic(data, test.stat); !ok || got != test.want {
			t.Errorf("%s = %v, %t, want %v", test.stat, got, ok, test.want)
		}
	}
	data.withoutRaw = true
	if _, ok := statistic(data, "p50"); ok {
		t.Error("percentile returned for nondegenerate statistic set")
	}
	data.withoutRaw = false
	data.Min = -1
	if _, ok := statistic(data, "p99"); ok {
		t.Error("percentile returned for negative data")
	}
}

func TestMetricMath(t *testing.T) {
	m1, m2 := series{0: 1, 2000: 5}, series{0: 2, 1000: 2, 2000: 4}
	m := mathContext{metrics: map[string]series{"m1": m1, "m2": m2}, start: 0, end: 3000, period: 1}
	m.resolve = func(id string) (operand, error) { return operand{line: m.metrics[id]}, nil }
	for _, test := range []struct {
		expr string
		want series
	}{
		{"m1 + 2*m2", series{0: 5, 1000: 4, 2000: 13}},
		{"2^3*m1", series{0: 8, 2000: 40}},
		{"SUM(METRICS())", series{0: 3, 1000: 2, 2000: 9}},
		{"AVG([m1,m2])", series{0: 1.5, 1000: 1, 2000: 4.5}},
		{"MIN([m1,m2])", series{0: 1, 1000: 0, 2000: 4}},
		{"MAX([m1,m2])", series{0: 2, 1000: 2, 2000: 5}},
		{"FILL(m1, 7)", series{0: 1, 1000: 7, 2000: 5}},
		{"RATE(m1)", series{2000: 2}},
		{"IF(m2 > 2, m1, 0)", series{0: 0, 1000: 0, 2000: 5}},
	} {
		t.Run(test.expr, func(t *testing.T) {
			q, err := compileQueries([]MetricDataQuery{{Id: "e", Expression: test.expr}})
			if err != nil {
				t.Fatal(err)
			}
			got, err := m.eval(q["e"].statement)
			if err != nil || !maps.Equal(got.line, test.want) {
				t.Fatalf("result = %v, %v, want %v", got.line, err, test.want)
			}
		})
	}
	if _, err := parseMath("DATAPOINT_COUNT(m1)"); err == nil || !strings.Contains(err.Error(), "DATAPOINT_COUNT") {
		t.Fatalf("unsupported function error = %v", err)
	}
}

func TestAlarmEvaluation(t *testing.T) {
	modes := []string{"missing", "ignore", "breaching", "notBreaching"}
	for _, test := range []struct {
		points string
		m      int
		want   [4]string
	}{
		{"0-X-X", 3, [4]string{okState, okState, okState, okState}},
		{"0----", 3, [4]string{okState, okState, okState, okState}},
		{"-----", 3, [4]string{missingState, alarmState, alarmState, okState}},
		{"0XX-X", 3, [4]string{alarmState, alarmState, alarmState, alarmState}},
		{"--X--", 3, [4]string{alarmState, alarmState, alarmState, okState}},
		{"00X0X", 2, [4]string{alarmState, alarmState, alarmState, alarmState}},
		{"0-X--", 2, [4]string{okState, okState, alarmState, okState}},
		{"----0", 2, [4]string{okState, okState, alarmState, okState}},
		{"---X-", 2, [4]string{alarmState, alarmState, alarmState, okState}},
		{"----X", 3, [4]string{missingState, alarmState, alarmState, okState}},
	} {
		var points []alarmPoint
		for i := len(test.points) - 1; i >= 0; i-- {
			b := test.points[i]
			points = append(points, alarmPoint{present: b != '-', breaching: b == 'X'})
		}
		for i, mode := range modes {
			if got := evaluateAlarm(points, 3, test.m, mode, alarmState); got != test.want[i] {
				t.Errorf("%s (M=%d, %s) = %s, want %s", test.points, test.m, mode, got, test.want[i])
			}
		}
	}
}

func TestCompositeRule(t *testing.T) {
	states := map[string]string{"critical alarm": alarmState, "healthy": okState, "unknown": missingState}
	for _, test := range []struct {
		expression string
		want       bool
	}{
		{`ALARM("critical alarm") AND OK(healthy)`, true},
		{`FALSE AND TRUE OR INSUFFICIENT_DATA(unknown)`, true},
		{`NOT (ALARM("critical alarm") OR TRUE)`, false},
		{`TRUE OR FALSE AND FALSE`, true},
		{`NOT ALARM(absent) AND OK("arn:aws:cloudwatch:us-east-1:000000000000:alarm:healthy")`, true},
	} {
		r, err := parseRule(test.expression)
		if err != nil {
			t.Fatal(err)
		}
		if got := r.eval(func(name string) string { return states[name] }); got != test.want {
			t.Errorf("%s = %t", test.expression, got)
		}
	}
	for _, bad := range []string{"", "ALARM()", "ALARM(foo", "ALARM(foo) AND", "OR TRUE", "OK(\"bad)", "(TRUE))"} {
		if _, err := parseRule(bad); err == nil {
			t.Errorf("parsed invalid rule %q", bad)
		}
	}
}
