package scheduler

import (
	"testing"
	"time"

	"cloud.google.com/go/scheduler/apiv1/schedulerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestNextRun(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, c := range []struct{ schedule, tz, after, want string }{
		{"*/5 * * * *", "", "2026-12-03T12:01:00Z", "2026-12-03T12:05:00Z"},
		{"0 9 * * *", "Etc/UTC", "2026-12-03T09:00:00Z", "2026-12-04T09:00:00Z"}, // strictly after
		// 9:00 in Lisbon: UTC in winter, UTC+1 in summer.
		{"0 9 * * *", "Europe/Lisbon", "2026-12-03T00:00:00Z", "2026-12-03T09:00:00Z"},
		{"0 9 * * *", "Europe/Lisbon", "2026-07-03T00:00:00Z", "2026-07-03T08:00:00Z"},
		{"0 9 * * MON-FRI", "America/New_York", "2026-12-05T00:00:00Z", "2026-12-07T14:00:00Z"}, // Saturday → Monday
		{"0 0 1 JAN *", "", "2026-12-03T00:00:00Z", "2027-01-01T00:00:00Z"},
		// Day of month and day of week: either matches, as in cron.
		{"0 0 13 * FRI", "", "2026-12-03T00:00:00Z", "2026-12-04T00:00:00Z"},
	} {
		j := &schedulerpb.Job{Schedule: c.schedule, TimeZone: c.tz}
		if got := nextRun(j, at(c.after)); !got.Equal(at(c.want)) {
			t.Errorf("%q in %q after %s: %s, want %s", c.schedule, c.tz, c.after, got.Format(time.RFC3339), c.want)
		}
	}
}

func TestCheckJob(t *testing.T) {
	http := func() *schedulerpb.Job {
		return &schedulerpb.Job{Schedule: "* * * * *", Target: &schedulerpb.Job_HttpTarget{HttpTarget: &schedulerpb.HttpTarget{Uri: "http://localhost:8080/tick"}}}
	}
	j := http()
	if err := checkJob(j); err != nil {
		t.Fatal(err)
	}
	if j.TimeZone != "Etc/UTC" || j.GetHttpTarget().HttpMethod != schedulerpb.HttpMethod_POST || j.AttemptDeadline.AsDuration() != 3*time.Minute || j.RetryConfig != nil {
		t.Errorf("defaults: %v", j)
	}
	// A job without a retry policy runs with the defaults: no retries.
	if rc := effectiveRetry(j); rc.RetryCount != 0 || rc.MinBackoffDuration.AsDuration() != 5*time.Second || rc.MaxBackoffDuration.AsDuration() != time.Hour || rc.MaxDoublings != 5 {
		t.Errorf("effective defaults: %v", rc)
	}
	// One with a partial policy gets the rest filled in.
	j = http()
	j.RetryConfig = &schedulerpb.RetryConfig{RetryCount: 2}
	if err := checkJob(j); err != nil || j.RetryConfig.MaxDoublings != 5 || j.RetryConfig.MaxRetryDuration.AsDuration() != 0 {
		t.Errorf("partial policy: %v %v", j.RetryConfig, err)
	}
	bad := []*schedulerpb.Job{
		{Schedule: "every 0 minutes", Target: http().Target},
		{Schedule: "* * * * *", TimeZone: "Mars/Olympus", Target: http().Target},
		{Schedule: "@every 1m", Target: http().Target}, // descriptors aren't Cloud Scheduler's
		{Schedule: "* * * * *"},
		{Schedule: "* * * * *", Target: &schedulerpb.Job_HttpTarget{HttpTarget: &schedulerpb.HttpTarget{Uri: "ftp://x"}}},
		{Schedule: "* * * * *", Target: &schedulerpb.Job_PubsubTarget{PubsubTarget: &schedulerpb.PubsubTarget{TopicName: "projects/my-project/topics/ticks"}}}, // no data
		{Schedule: "* * * * *", Target: &schedulerpb.Job_PubsubTarget{PubsubTarget: &schedulerpb.PubsubTarget{TopicName: "ticks", Data: []byte("x")}}},
		{Schedule: "* * * * *", Target: http().Target, RetryConfig: &schedulerpb.RetryConfig{RetryCount: 6}},
		{Schedule: "* * * * *", Target: http().Target, AttemptDeadline: durationpb.New(time.Second)},
		{Schedule: "* * * * *", Target: &schedulerpb.Job_AppEngineHttpTarget{AppEngineHttpTarget: &schedulerpb.AppEngineHttpTarget{}}},
	}
	for _, b := range bad {
		if err := checkJob(b); err == nil {
			t.Errorf("accepted %v", b)
		}
	}
}

func TestRetryAt(t *testing.T) {
	first := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	rc := &schedulerpb.RetryConfig{RetryCount: 2, MinBackoffDuration: durationpb.New(10 * time.Second),
		MaxBackoffDuration: durationpb.New(time.Hour), MaxDoublings: 5, MaxRetryDuration: durationpb.New(0)}
	next := first.Add(time.Hour)
	if got := retryAt(rc, 0, first, first, next); !got.Equal(first.Add(10 * time.Second)) {
		t.Errorf("first retry: %s", got)
	}
	if got := retryAt(rc, 1, first, first.Add(10*time.Second), next); !got.Equal(first.Add(30 * time.Second)) {
		t.Errorf("second retry: %s", got)
	}
	if got := retryAt(rc, 2, first, first.Add(30*time.Second), next); !got.IsZero() {
		t.Errorf("out of retries: %s", got)
	}
	// A retry never runs into the next scheduled run.
	if got := retryAt(rc, 0, first, first, first.Add(5*time.Second)); !got.IsZero() {
		t.Errorf("past the next run: %s", got)
	}
	rc.MaxRetryDuration = durationpb.New(20 * time.Second)
	if got := retryAt(rc, 1, first, first.Add(20*time.Second), next); !got.IsZero() {
		t.Errorf("out of time: %s", got)
	}
	if got := retryAt(&schedulerpb.RetryConfig{}, 0, first, first, next); !got.IsZero() {
		t.Errorf("retry_count 0: %s", got)
	}
}

func TestLegacySchedules(t *testing.T) {
	utc := time.UTC
	at := func(y int, m time.Month, d, h, mi int) time.Time { return time.Date(y, m, d, h, mi, 0, 0, utc) }
	from := at(2026, 12, 4, 12, 0) // a Friday
	for _, c := range []struct {
		spec string
		want time.Time
	}{
		{"every 5 minutes", at(2026, 12, 4, 12, 5)},
		{"every 1 mins", at(2026, 12, 4, 12, 1)},
		{"every 2 hours synchronized", at(2026, 12, 4, 14, 0)},
		{"every 5 minutes from 13:00 to 14:00", at(2026, 12, 4, 13, 0)},
		{"every 1 hours from 08:00 to 16:00", at(2026, 12, 4, 13, 0)},
		{"every day 02:00", at(2026, 12, 5, 2, 0)},
		{"Every Day  9:30", at(2026, 12, 5, 9, 30)},
		{"every monday 09:00", at(2026, 12, 7, 9, 0)},
		{"every mon, friday 17:45", at(2026, 12, 4, 17, 45)},
		{"1st,3rd tuesday", at(2026, 12, 15, 0, 0)}, // Dec 1 is past
		{"2nd,third wednesday of month 09:00", at(2026, 12, 9, 9, 0)},
		{"2nd monday,thu", at(2026, 12, 10, 0, 0)},
		{"2nd wednesday of march 17:00", at(2027, 3, 10, 17, 0)},
		{"1st,second mon,wed,fri of may 10:00", at(2027, 5, 3, 10, 0)},
		{"1st mon,wednesday,thu of sep,oct,nov 17:00", at(2027, 9, 1, 17, 0)},
		{"1st monday of sep,oct,nov 09:00", at(2027, 9, 6, 9, 0)},
		{"1,8,15,22 of month 09:00", at(2026, 12, 8, 9, 0)},
		{"1 of jan,april,july,oct 00:00", at(2027, 1, 1, 0, 0)},
		{"5th friday of month", at(2027, 1, 29, 0, 0)},
	} {
		sched, loc, err := schedule(c.spec, "")
		if err != nil {
			t.Errorf("%q: %v", c.spec, err)
			continue
		}
		if got := sched.Next(from.In(loc)); !got.Equal(c.want) {
			t.Errorf("%q: next %v, want %v", c.spec, got, c.want)
		}
	}
	// An interval that doesn't divide the day restarts at midnight.
	sched, _, _ := schedule("every 7 minutes", "")
	if got := sched.Next(at(2026, 12, 4, 23, 55)); !got.Equal(at(2026, 12, 5, 0, 0)) {
		t.Errorf("every 7 minutes after 23:55: %v", got)
	}
	if got := sched.Next(at(2026, 12, 4, 12, 0)); !got.Equal(at(2026, 12, 4, 12, 1)) {
		t.Errorf("every 7 minutes after 12:00: %v", got)
	}
	for _, spec := range []string{"every 0 minutes", "every funday 09:00", "every day 24:00", "2nd funday of month",
		"every 5 minutes from 14:00 to 10:00", "1st of month", "monday 09:00", "32 of month", "1 of smarch", "every 2nd"} {
		if _, _, err := schedule(spec, ""); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%q: %v, want refused", spec, err)
		}
	}
	// In the job's time zone.
	sched, loc, err := schedule("every day 02:00", "Europe/Lisbon")
	if err != nil {
		t.Fatal(err)
	}
	lisbon := time.Date(2026, 12, 4, 12, 0, 0, 0, loc)
	if next := sched.Next(lisbon); !next.Equal(time.Date(2026, 12, 5, 2, 0, 0, 0, loc)) {
		t.Errorf("next: %v", next)
	}
}

// An HTTP target always has headers, with the User-Agent Cloud Scheduler
// sends: the Google provider panics reading a job without them.
func TestCheckJobDefaultsTheUserAgent(t *testing.T) {
	for _, c := range []struct {
		name string
		in   map[string]string
		want map[string]string
	}{
		{"no headers", nil, map[string]string{"User-Agent": userAgent}},
		{"other headers", map[string]string{"X-Env": "dev"}, map[string]string{"X-Env": "dev", "User-Agent": userAgent}},
		{"its own User-Agent", map[string]string{"User-Agent": "cron"}, map[string]string{"User-Agent": "cron"}},
	} {
		j := &schedulerpb.Job{Schedule: "* * * * *", Target: &schedulerpb.Job_HttpTarget{HttpTarget: &schedulerpb.HttpTarget{
			Uri: "https://example.com/run", Headers: c.in,
		}}}
		if err := checkJob(j); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		got := j.GetHttpTarget().GetHeaders()
		if len(got) != len(c.want) {
			t.Errorf("%s: headers %v, want %v", c.name, got, c.want)
			continue
		}
		for k, v := range c.want {
			if got[k] != v {
				t.Errorf("%s: headers %v, want %v", c.name, got, c.want)
			}
		}
	}
}
