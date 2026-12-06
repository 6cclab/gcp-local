package events

import (
	"strings"
	"testing"
	"time"
)

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestScheduleNext(t *testing.T) {
	anchor := at("2026-12-04T12:00:00Z")
	cases := []struct {
		name, expr, after, want string
	}{
		{"rate first run is one period after the anchor", "rate(5 minutes)", "2026-12-04T12:00:00Z", "2026-12-04T12:05:00Z"},
		{"rate on the boundary moves on", "rate(5 minutes)", "2026-12-04T12:05:00Z", "2026-12-04T12:10:00Z"},
		{"rate between runs", "rate(5 minutes)", "2026-12-04T12:07:30Z", "2026-12-04T12:10:00Z"},
		{"rate before the anchor", "rate(5 minutes)", "2026-12-04T11:00:00Z", "2026-12-04T12:05:00Z"},
		{"rate far ahead", "rate(1 minute)", "2026-12-04T12:59:59Z", "2026-12-04T13:00:00Z"},
		{"rate hour", "rate(1 hour)", "2026-12-04T12:30:00Z", "2026-12-04T13:00:00Z"},
		{"rate hours", "rate(6 hours)", "2026-12-04T18:00:00Z", "2026-12-05T00:00:00Z"},
		{"rate day", "rate(1 day)", "2026-12-04T12:00:00Z", "2026-12-05T12:00:00Z"},

		{"daily at noon, before", "cron(0 12 * * ? *)", "2026-12-04T11:59:59Z", "2026-12-04T12:00:00Z"},
		{"daily at noon, at", "cron(0 12 * * ? *)", "2026-12-04T12:00:00Z", "2026-12-05T12:00:00Z"},
		{"every 15 minutes", "cron(0/15 * * * ? *)", "2026-12-04T12:07:00Z", "2026-12-04T12:15:00Z"},
		{"every 15 minutes rolls the hour", "cron(0/15 * * * ? *)", "2026-12-04T12:45:00Z", "2026-12-04T13:00:00Z"},
		{"star slash step", "cron(*/10 */6 * * ? *)", "2026-12-04T12:00:00Z", "2026-12-04T12:10:00Z"},
		{"minute list", "cron(5,35 * * * ? *)", "2026-12-04T12:06:00Z", "2026-12-04T12:35:00Z"},
		{"weekdays at 8", "cron(0 8 ? * MON-FRI *)", "2026-12-04T12:00:00Z", "2026-12-07T08:00:00Z"},
		{"weekdays numeric", "cron(0 8 ? * 2-6 *)", "2026-12-04T12:00:00Z", "2026-12-07T08:00:00Z"},
		{"sunday by number", "cron(0 0 ? * 1 *)", "2026-12-04T12:00:00Z", "2026-12-06T00:00:00Z"},
		{"first of the month", "cron(0 0 1 * ? *)", "2026-12-04T12:00:00Z", "2027-01-01T00:00:00Z"},
		{"month names", "cron(0 0 1 JAN,JUL ? *)", "2026-12-04T12:00:00Z", "2027-01-01T00:00:00Z"},
		{"last day", "cron(0 0 L * ? *)", "2026-12-04T12:00:00Z", "2026-12-31T00:00:00Z"},
		{"last day of February", "cron(0 0 L * ? *)", "2026-02-01T00:00:00Z", "2026-02-28T00:00:00Z"},
		{"last day of a leap February", "cron(0 0 L 2 ? *)", "2027-12-01T00:00:00Z", "2028-02-29T00:00:00Z"},
		{"last friday", "cron(0 9 ? * 6L *)", "2026-12-04T12:00:00Z", "2026-12-25T09:00:00Z"},
		{"first friday, already past this month", "cron(0 9 ? * 6#1 *)", "2026-12-04T12:00:00Z", "2027-01-01T09:00:00Z"},
		{"third thursday", "cron(0 9 ? * THU#3 *)", "2026-12-04T12:00:00Z", "2026-12-17T09:00:00Z"},
		{"nearest weekday to the 15th", "cron(0 9 15W * ? *)", "2026-12-04T12:00:00Z", "2026-12-15T09:00:00Z"},
		{"nearest weekday when the 15th is a Sunday", "cron(0 9 15W * ? *)", "2026-02-01T00:00:00Z", "2026-02-16T09:00:00Z"},
		{"nearest weekday when the 1st is a Saturday", "cron(0 9 1W * ? *)", "2026-08-01T10:00:00Z", "2026-08-03T09:00:00Z"},
		{"last weekday", "cron(0 9 LW * ? *)", "2026-10-01T00:00:00Z", "2026-10-30T09:00:00Z"},
		{"february 29", "cron(30 6 29 2 ? *)", "2026-12-04T12:00:00Z", "2028-02-29T06:30:00Z"},
		{"a single year", "cron(0 12 * * ? 2030)", "2026-12-04T12:00:00Z", "2030-01-01T12:00:00Z"},
		{"year list", "cron(0 12 1 1 ? 2028,2030)", "2029-01-01T00:00:00Z", "2030-01-01T12:00:00Z"},
		{"year range", "cron(0 12 1 1 ? 2027-2029)", "2026-12-04T12:00:00Z", "2027-01-01T12:00:00Z"},
		{"a year that has passed never fires", "cron(0 12 * * ? 2020)", "2026-12-04T12:00:00Z", "0001-01-01T00:00:00Z"},
		{"seconds are ignored", "cron(0 12 * * ? *)", "2026-12-04T11:59:59.999Z", "2026-12-04T12:00:00Z"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, err := ParseSchedule(c.expr)
			if err != nil {
				t.Fatalf("ParseSchedule(%q): %v", c.expr, err)
			}
			got := s.Next(anchor, at(c.after))
			if !got.Equal(at(c.want)) {
				t.Errorf("%s after %s: next = %s, want %s", c.expr, c.after, got.Format(time.RFC3339), c.want)
			}
		})
	}
}

func TestScheduleErrors(t *testing.T) {
	for expr, want := range map[string]string{
		"rate(1 minutes)":        "singular",
		"rate(5 minute)":         "plural",
		"rate(0 minutes)":        "positive",
		"rate(5 seconds)":        "ScheduleExpression must be",
		"rate(five minutes)":     "ScheduleExpression must be",
		"every 5 minutes":        "ScheduleExpression must be",
		"cron(0 12 * * *)":       "six fields",
		"cron(0 12 * * * *)":     "both",
		"cron(0 12 ? * ? *)":     "needs a value",
		"cron(60 12 * * ? *)":    "minutes",
		"cron(0 24 * * ? *)":     "hours",
		"cron(0 0 32 * ? *)":     "day-of-month",
		"cron(0 0 ? * 8 *)":      "day-of-week",
		"cron(0 0 ? * FUNDAY *)": "day-of-week",
		"cron(0 0 1 13 ? *)":     "month",
		"cron(0 0 ? * 6#9 *)":    "nth-weekday",
		"cron(0 0 40W * ? *)":    "nearest-weekday",
		"cron(0 0 1 * ? 1900)":   "year",
		"cron(5-1 0 * * ? *)":    "backwards",
		"cron(*/0 0 * * ? *)":    "step",
	} {
		_, err := ParseSchedule(expr)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseSchedule(%q) error = %v, want one containing %q", expr, err, want)
		}
	}
}

func TestSchedulerAt(t *testing.T) {
	expr, err := ParseScheduleInZone("at(2026-12-04T09:30:15)", "America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	want := at("2026-12-04T14:30:15Z")
	if got := expr.Next(time.Time{}, want.Add(-time.Second)); !got.Equal(want) {
		t.Errorf("Next = %s, want %s", got, want)
	}
	if got := expr.Next(time.Time{}, want); !got.IsZero() {
		t.Errorf("one-time schedule fired again at %s", got)
	}
}

func TestSchedulerCronAcrossDST(t *testing.T) {
	for _, tc := range []struct{ expression, after, want string }{
		{"cron(30 2 * * ? *)", "2026-03-07T07:30:00Z", "2026-03-09T06:30:00Z"},
		{"cron(30 1 * * ? *)", "2026-10-31T05:30:00Z", "2026-11-01T05:30:00Z"},
		{"cron(30 1 * * ? *)", "2026-11-01T05:30:00Z", "2026-11-02T06:30:00Z"},
		{"cron(0 9 * * ? *)", "2026-03-07T14:00:00Z", "2026-03-08T13:00:00Z"},
	} {
		expr, err := ParseScheduleInZone(tc.expression, "America/New_York")
		if err != nil {
			t.Fatal(err)
		}
		if got := expr.Next(time.Time{}, at(tc.after)); !got.Equal(at(tc.want)) {
			t.Errorf("%s after %s = %s, want %s", tc.expression, tc.after, got, tc.want)
		}
	}
}
