package scheduler

// The rules Cloud Scheduler applies, as pure functions: names, defaults,
// the cron schedule in the job's time zone, and retries.

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // time zones, whatever the machine has installed

	"cloud.google.com/go/scheduler/apiv1/schedulerpb"
	"github.com/robfig/cron/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"gcp-local/pkg/gcp/delivery"
	"gcp-local/pkg/gcp/gcplocal"
)

var (
	locationPattern = regexp.MustCompile(`^[a-z]+(-[a-z]+)*[0-9]*$`)
	jobIDPattern    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,500}$`)
	topicPattern    = regexp.MustCompile(`^projects/[a-z][a-z0-9-]{4,28}[a-z0-9]/topics/[A-Za-z][A-Za-z0-9._~%+-]{2,254}$`)
)

// jobName is a parsed projects/P/locations/L/jobs/J.
type jobName struct{ Project, Location, ID string }

func parseParent(parent string) (project, location string, err error) {
	p := strings.Split(parent, "/")
	if len(p) != 4 || p[0] != "projects" || p[2] != "locations" || gcplocal.ValidateProjectID(p[1]) != nil || !locationPattern.MatchString(p[3]) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT_ID/locations/LOCATION.", parent)
	}
	return p[1], p[3], nil
}

func parseJobName(name string) (jobName, error) {
	p := strings.Split(name, "/")
	if len(p) != 6 || p[4] != "jobs" {
		return jobName{}, status.Errorf(codes.InvalidArgument, "Invalid job name %q: use projects/PROJECT_ID/locations/LOCATION/jobs/JOB_ID.", name)
	}
	project, location, err := parseParent(strings.Join(p[:4], "/"))
	if err != nil {
		return jobName{}, err
	}
	if !jobIDPattern.MatchString(p[5]) {
		return jobName{}, status.Errorf(codes.InvalidArgument, "Invalid job ID %q: use letters, digits, hyphens and underscores.", p[5])
	}
	return jobName{project, location, p[5]}, nil
}

// cronParser reads unix-cron schedules, Cloud Scheduler's format: five
// fields, with names (MON, JAN), ranges, lists and steps.
var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// schedule parses a job's cron schedule in its time zone.
func schedule(spec, tz string) (cron.Schedule, *time.Location, error) {
	if tz == "" {
		tz = "Etc/UTC"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, nil, status.Errorf(codes.InvalidArgument, "Invalid time zone %q: use a tz database name, like Europe/Lisbon.", tz)
	}
	if strings.HasPrefix(strings.TrimSpace(strings.ToLower(spec)), "every ") {
		c, ok := groc(spec)
		if !ok {
			return nil, nil, status.Errorf(codes.InvalidArgument, "Invalid schedule %q: gcp-local reads English-like schedules of the forms \"every 5 minutes\", \"every 2 hours\", \"every day 09:00\" and \"every monday,friday 09:00\"; use unix-cron format for anything else.", spec)
		}
		spec = c
	}
	sched, err := cronParser.Parse(spec)
	if err != nil {
		return nil, nil, status.Errorf(codes.InvalidArgument, "Invalid schedule %q: use unix-cron format, like \"*/5 * * * *\" (%v).", spec, err)
	}
	return sched, loc, nil
}

var (
	grocInterval = regexp.MustCompile(`^every (\d+) (minutes?|mins?|hours?)( synchronized)?$`)
	grocDaily    = regexp.MustCompile(`^every ([a-z, ]+) ([01]?\d|2[0-3]):([0-5]\d)$`)
	grocDays     = map[string]string{"monday": "1", "mon": "1", "tuesday": "2", "tue": "2", "wednesday": "3", "wed": "3",
		"thursday": "4", "thu": "4", "friday": "5", "fri": "5", "saturday": "6", "sat": "6", "sunday": "0", "sun": "0"}
)

// groc turns the English-like schedules Cloud Scheduler also takes (App
// Engine's cron.yaml format, which Firebase's onSchedule uses) into
// unix-cron, for the forms cron can say: an interval that divides the hour
// or the day, and a time every day or on named weekdays. Intervals run on
// the clock (every 15 minutes is :00, :15, :30, :45), as "synchronized"
// asks; Google's unsynchronized ones count from the last run instead.
func groc(spec string) (string, bool) {
	s := strings.Join(strings.Fields(strings.ToLower(spec)), " ")
	if m := grocInterval.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[1])
		switch {
		case strings.HasPrefix(m[2], "min") && n > 0 && 60%n == 0:
			return fmt.Sprintf("*/%d * * * *", n), true
		case strings.HasPrefix(m[2], "hour") && n > 0 && 24%n == 0:
			return fmt.Sprintf("0 */%d * * *", n), true
		}
		return "", false
	}
	m := grocDaily.FindStringSubmatch(s)
	if m == nil {
		return "", false
	}
	hour, _ := strconv.Atoi(m[2])
	minute, _ := strconv.Atoi(m[3])
	dow := "*"
	if days := strings.TrimSpace(m[1]); days != "day" {
		var nums []string
		for _, d := range strings.Split(days, ",") {
			n, ok := grocDays[strings.TrimSpace(d)]
			if !ok {
				return "", false
			}
			nums = append(nums, n)
		}
		dow = strings.Join(nums, ",")
	}
	return fmt.Sprintf("%d %d * * %s", minute, hour, dow), true
}

// nextRun is the first time after t that a job's schedule fires.
func nextRun(j *schedulerpb.Job, t time.Time) time.Time {
	sched, loc, err := schedule(j.GetSchedule(), j.GetTimeZone())
	if err != nil {
		return time.Time{}
	}
	return sched.Next(t.In(loc)).UTC()
}

const (
	defaultMinBackoff = 5 * time.Second
	defaultMaxBackoff = time.Hour
	defaultDoublings  = 5
	defaultDeadline   = 3 * time.Minute
)

// checkJob validates a job and fills Cloud Scheduler's defaults.
func checkJob(j *schedulerpb.Job) error {
	if _, _, err := schedule(j.GetSchedule(), j.GetTimeZone()); err != nil {
		return err
	}
	if j.TimeZone == "" {
		j.TimeZone = "Etc/UTC"
	}
	switch {
	case j.GetAppEngineHttpTarget() != nil:
		return status.Error(codes.Unimplemented, "gcp-local doesn't emulate App Engine: use an HTTP or Pub/Sub target.")
	case j.GetHttpTarget() != nil:
		ht := j.GetHttpTarget()
		u, err := url.Parse(ht.GetUri())
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return status.Errorf(codes.InvalidArgument, "Invalid URI %q: use an http or https URL.", ht.GetUri())
		}
		if ht.HttpMethod == schedulerpb.HttpMethod_HTTP_METHOD_UNSPECIFIED {
			ht.HttpMethod = schedulerpb.HttpMethod_POST
		}
		if len(ht.Body) > 0 && ht.HttpMethod != schedulerpb.HttpMethod_POST && ht.HttpMethod != schedulerpb.HttpMethod_PUT && ht.HttpMethod != schedulerpb.HttpMethod_PATCH {
			return status.Errorf(codes.InvalidArgument, "A job with a body must be POST, PUT or PATCH, not %s.", ht.HttpMethod)
		}
		if j.AttemptDeadline == nil {
			j.AttemptDeadline = durationpb.New(defaultDeadline)
		} else if d := j.AttemptDeadline.AsDuration(); d < 15*time.Second || d > 30*time.Minute {
			return status.Errorf(codes.InvalidArgument, "attempt_deadline is %s: use 15s to 30m for an HTTP target.", d)
		}
	case j.GetPubsubTarget() != nil:
		pt := j.GetPubsubTarget()
		if !topicPattern.MatchString(pt.GetTopicName()) {
			return status.Errorf(codes.InvalidArgument, "Invalid topic %q: use projects/PROJECT_ID/topics/TOPIC_ID.", pt.GetTopicName())
		}
		if len(pt.Data) == 0 && len(pt.Attributes) == 0 {
			return status.Error(codes.InvalidArgument, "A Pub/Sub target needs data or attributes.")
		}
	default:
		return status.Error(codes.InvalidArgument, "The job needs a target: http_target or pubsub_target.")
	}
	if j.RetryConfig == nil {
		return nil // stays unset: Terraform reads a returned default as a change
	}
	rc := j.RetryConfig
	fillRetry(rc)
	if rc.RetryCount < 0 || rc.RetryCount > 5 {
		return status.Errorf(codes.InvalidArgument, "retry_count is %d: use 0 to 5.", rc.RetryCount)
	}
	if rc.MinBackoffDuration.AsDuration() > rc.MaxBackoffDuration.AsDuration() {
		return status.Error(codes.InvalidArgument, "min_backoff_duration is longer than max_backoff_duration.")
	}
	return nil
}

// fillRetry fills Cloud Scheduler's retry defaults.
func fillRetry(rc *schedulerpb.RetryConfig) {
	if rc.MinBackoffDuration == nil {
		rc.MinBackoffDuration = durationpb.New(defaultMinBackoff)
	}
	if rc.MaxBackoffDuration == nil {
		rc.MaxBackoffDuration = durationpb.New(defaultMaxBackoff)
	}
	if rc.MaxDoublings == 0 {
		rc.MaxDoublings = defaultDoublings
	}
	if rc.MaxRetryDuration == nil {
		rc.MaxRetryDuration = durationpb.New(0)
	}
}

// effectiveRetry is the retry policy a job runs with: its own, or the
// defaults (no retries) when it has none.
func effectiveRetry(j *schedulerpb.Job) *schedulerpb.RetryConfig {
	rc := &schedulerpb.RetryConfig{}
	if j.RetryConfig != nil {
		rc = proto.Clone(j.RetryConfig).(*schedulerpb.RetryConfig)
	}
	fillRetry(rc)
	return rc
}

// retryAt is when a failed attempt is retried, or zero when it isn't:
// retries is how many have run, first is when the scheduled attempt ran,
// and next is the job's next scheduled time, which a retry never passes.
func retryAt(rc *schedulerpb.RetryConfig, retries int, first, now, next time.Time) time.Time {
	if int32(retries) >= rc.GetRetryCount() {
		return time.Time{}
	}
	if d := rc.GetMaxRetryDuration().AsDuration(); d > 0 && now.Sub(first) >= d {
		return time.Time{}
	}
	at := now.Add(delivery.Backoff(retries+1, rc.GetMinBackoffDuration().AsDuration(), rc.GetMaxBackoffDuration().AsDuration(), int(rc.GetMaxDoublings())))
	if !next.IsZero() && !at.Before(next) {
		return time.Time{}
	}
	return at
}
