package scheduler

// The rules Cloud Scheduler applies, as pure functions: names, defaults,
// the cron schedule in the job's time zone, and retries.

import (
	"net/url"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata" // time zones, whatever the machine has installed

	"cloud.google.com/go/scheduler/apiv1/schedulerpb"
	"github.com/robfig/cron/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/6cclab/stackyard/pkg/gcp/delivery"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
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
	sched, err := cronParser.Parse(spec)
	if err != nil {
		if legacy, ok := legacySchedule(spec); ok {
			return legacy, loc, nil
		}
		return nil, nil, status.Errorf(codes.InvalidArgument, "Invalid schedule %q: use unix-cron format, like \"*/5 * * * *\", or App Engine cron.yaml format, like \"every 5 minutes\" or \"2nd monday of month 09:00\" (%v).", spec, err)
	}
	return sched, loc, nil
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
	// userAgent is the User-Agent of an HTTP target's requests.
	userAgent = "Google-Cloud-Scheduler"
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
		defaultUserAgent(ht)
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

// defaultUserAgent gives an HTTP target the User-Agent header Cloud Scheduler
// sends, unless it has its own: Cloud Scheduler always returns it. The Google
// provider strips that value back out, and panics on a job without headers
// (flattenCloudSchedulerJobHttpTargetHeaders).
func defaultUserAgent(ht *schedulerpb.HttpTarget) {
	if ht.Headers["User-Agent"] != "" {
		return
	}
	if ht.Headers == nil {
		ht.Headers = map[string]string{}
	}
	ht.Headers["User-Agent"] = userAgent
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
