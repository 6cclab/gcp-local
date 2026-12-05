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
		{Schedule: "every 7 minutes", Target: http().Target}, // English-like, but cron can't say it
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

func TestEnglishSchedules(t *testing.T) {
	for spec, want := range map[string]string{
		"every 5 minutes":            "*/5 * * * *",
		"every 1 mins":               "*/1 * * * *",
		"every 2 hours synchronized": "0 */2 * * *",
		"every day 02:00":            "0 2 * * *",
		"Every Day  9:30":            "30 9 * * *",
		"every monday 09:00":         "0 9 * * 1",
		"every mon, friday 17:45":    "45 17 * * 1,5",
	} {
		if got, ok := groc(spec); !ok || got != want {
			t.Errorf("%q: %q %v, want %q", spec, got, ok, want)
		}
	}
	for _, spec := range []string{"every 7 minutes", "every 5 hours", "every 0 minutes", "every funday 09:00",
		"every day 24:00", "2nd monday of month 09:00", "every 5 minutes from 10:00 to 14:00"} {
		if got, ok := groc(spec); ok {
			t.Errorf("%q: %q, want refused", spec, got)
		}
	}
	// A job keeps its schedule as written and runs on the cron it means.
	sched, loc, err := schedule("every day 02:00", "Europe/Lisbon")
	if err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 12, 4, 12, 0, 0, 0, loc)
	if next := sched.Next(from); !next.Equal(time.Date(2026, 12, 5, 2, 0, 0, 0, loc)) {
		t.Errorf("next: %v", next)
	}
	if _, _, err := schedule("every 7 minutes", ""); status.Code(err) != codes.InvalidArgument {
		t.Errorf("refused: %v", err)
	}
}
