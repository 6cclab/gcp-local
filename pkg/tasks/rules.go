package tasks

// The rules Cloud Tasks applies, as pure functions: names, queue defaults,
// the retry schedule and the dispatch rate.

import (
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strings"
	"time"

	"cloud.google.com/go/cloudtasks/apiv2/cloudtaskspb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"local-stack/pkg/localstack"
)

var (
	locationPattern = regexp.MustCompile(`^[a-z]+(-[a-z]+)*[0-9]*$`)
	queueIDPattern  = regexp.MustCompile(`^[A-Za-z0-9-]{1,100}$`)
	taskIDPattern   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,500}$`)
)

// queueName is a parsed projects/P/locations/L/queues/Q.
type queueName struct{ Project, Location, ID string }

func (q queueName) String() string {
	return "projects/" + q.Project + "/locations/" + q.Location + "/queues/" + q.ID
}

func parseParent(parent string) (project, location string, err error) {
	p := strings.Split(parent, "/")
	if len(p) != 4 || p[0] != "projects" || p[2] != "locations" || localstack.ValidateProjectID(p[1]) != nil || !locationPattern.MatchString(p[3]) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT_ID/locations/LOCATION.", parent)
	}
	return p[1], p[3], nil
}

func parseQueueName(name string) (queueName, error) {
	p := strings.Split(name, "/")
	if len(p) != 6 || p[4] != "queues" {
		return queueName{}, status.Errorf(codes.InvalidArgument, "Invalid queue name %q: use projects/PROJECT_ID/locations/LOCATION/queues/QUEUE_ID.", name)
	}
	project, location, err := parseParent(strings.Join(p[:4], "/"))
	if err != nil {
		return queueName{}, err
	}
	if !queueIDPattern.MatchString(p[5]) {
		return queueName{}, status.Errorf(codes.InvalidArgument, "Invalid queue ID %q: use 1 to 100 letters, digits and hyphens.", p[5])
	}
	return queueName{project, location, p[5]}, nil
}

// parseTaskName splits projects/P/locations/L/queues/Q/tasks/T.
func parseTaskName(name string) (queueName, string, error) {
	i := strings.LastIndex(name, "/tasks/")
	if i < 0 {
		return queueName{}, "", status.Errorf(codes.InvalidArgument, "Invalid task name %q: use QUEUE_NAME/tasks/TASK_ID.", name)
	}
	q, err := parseQueueName(name[:i])
	if err != nil {
		return queueName{}, "", err
	}
	id := name[i+len("/tasks/"):]
	if !taskIDPattern.MatchString(id) {
		return queueName{}, "", status.Errorf(codes.InvalidArgument, "Invalid task ID %q: use 1 to 500 letters, digits, hyphens and underscores.", id)
	}
	return q, id, nil
}

// ---- Queue defaults ----

const (
	defaultRate        = 500.0
	defaultConcurrency = 1000
	defaultAttempts    = 100
	defaultDoublings   = 16
	defaultDeadline    = 10 * time.Minute
)

var (
	defaultMinBackoff = 100 * time.Millisecond
	defaultMaxBackoff = time.Hour
)

// fillQueueDefaults fills what Cloud Tasks fills in, and checks the limits.
func fillQueueDefaults(q *cloudtaskspb.Queue) error {
	if q.AppEngineRoutingOverride != nil {
		return status.Error(codes.Unimplemented, "local-stack doesn't emulate App Engine, so queues can't route to it.")
	}
	if q.RateLimits == nil {
		q.RateLimits = &cloudtaskspb.RateLimits{}
	}
	rl := q.RateLimits
	if rl.MaxDispatchesPerSecond == 0 {
		rl.MaxDispatchesPerSecond = defaultRate
	}
	if rl.MaxDispatchesPerSecond < 0 || rl.MaxDispatchesPerSecond > 500 {
		return status.Errorf(codes.InvalidArgument, "max_dispatches_per_second is %g: use more than 0 and at most 500.", rl.MaxDispatchesPerSecond)
	}
	if rl.MaxConcurrentDispatches == 0 {
		rl.MaxConcurrentDispatches = defaultConcurrency
	}
	if rl.MaxConcurrentDispatches < 0 || rl.MaxConcurrentDispatches > 5000 {
		return status.Errorf(codes.InvalidArgument, "max_concurrent_dispatches is %d: use 1 to 5000.", rl.MaxConcurrentDispatches)
	}
	rl.MaxBurstSize = burstSize(rl.MaxDispatchesPerSecond) // output only

	if q.RetryConfig == nil {
		q.RetryConfig = &cloudtaskspb.RetryConfig{}
	}
	if err := fillRetryDefaults(q.RetryConfig); err != nil {
		return err
	}
	if q.StackdriverLoggingConfig == nil {
		q.StackdriverLoggingConfig = &cloudtaskspb.StackdriverLoggingConfig{}
	}
	return nil
}

func fillRetryDefaults(rc *cloudtaskspb.RetryConfig) error {
	if rc.MaxAttempts == 0 {
		rc.MaxAttempts = defaultAttempts
	}
	if rc.MinBackoff == nil {
		rc.MinBackoff = durationpb.New(defaultMinBackoff)
	}
	if rc.MaxBackoff == nil {
		rc.MaxBackoff = durationpb.New(defaultMaxBackoff)
	}
	if rc.MaxDoublings == 0 {
		rc.MaxDoublings = defaultDoublings
	}
	if rc.MaxRetryDuration == nil {
		rc.MaxRetryDuration = durationpb.New(0)
	}
	if rc.MinBackoff.AsDuration() > rc.MaxBackoff.AsDuration() {
		return status.Errorf(codes.InvalidArgument, "min_backoff (%s) is longer than max_backoff (%s).", rc.MinBackoff.AsDuration(), rc.MaxBackoff.AsDuration())
	}
	if rc.MaxAttempts < -1 {
		return status.Errorf(codes.InvalidArgument, "max_attempts is %d: use -1 (no limit) or more.", rc.MaxAttempts)
	}
	return nil
}

// burstSize is the bucket size Cloud Tasks picks for a rate: the rate,
// rounded up, between 1 and 100. (An approximation: Google doesn't publish
// its formula, but a queue at 500/s reports 100.)
func burstSize(rate float64) int32 {
	return int32(min(100, max(1, math.Ceil(rate))))
}

// ---- Retries ----

// backoff is how long Cloud Tasks waits before retry number n (1 for the
// first retry): min_backoff doubled max_doublings times, then growing by
// that last step each time, never above max_backoff. With 10s, 300s and 3
// doublings: 10s, 20s, 40s, 80s, 160s, 240s, 300s, 300s, …
func backoff(n int, rc *cloudtaskspb.RetryConfig) time.Duration {
	minB, maxB := rc.GetMinBackoff().AsDuration(), rc.GetMaxBackoff().AsDuration()
	d := int(rc.GetMaxDoublings())
	var wait float64
	if n-1 <= d {
		wait = float64(minB) * math.Pow(2, float64(n-1))
	} else {
		wait = float64(minB) * math.Pow(2, float64(d)) * float64(n-d)
	}
	if wait > float64(maxB) || math.IsInf(wait, 0) {
		return maxB
	}
	return time.Duration(wait)
}

// shouldRetry reports whether a task that has failed attempts times, the
// first at first, gets another try at now. With both limits set, Cloud Tasks
// retries until both are reached.
func shouldRetry(attempts int32, first, now time.Time, rc *cloudtaskspb.RetryConfig) bool {
	attemptsLeft := rc.GetMaxAttempts() == -1 || attempts < rc.GetMaxAttempts()
	maxDur := rc.GetMaxRetryDuration().AsDuration()
	if maxDur == 0 {
		return attemptsLeft
	}
	timeLeft := now.Sub(first) < maxDur
	if rc.GetMaxAttempts() == -1 {
		return timeLeft
	}
	return attemptsLeft || timeLeft
}

// ---- Dispatch rate ----

// bucket is a token bucket: a queue dispatches when it holds a token.
type bucket struct {
	tokens float64
	last   time.Time
}

// take refills the bucket for the time since its last use and takes a token
// if there is one. When there isn't, it returns how long until there is.
func (b *bucket) take(now time.Time, rate float64, burst int32) (bool, time.Duration) {
	if b.last.IsZero() {
		b.tokens, b.last = float64(burst), now
	}
	if elapsed := now.Sub(b.last); elapsed > 0 {
		b.tokens = math.Min(float64(burst), b.tokens+elapsed.Seconds()*rate)
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, time.Duration((1 - b.tokens) / rate * float64(time.Second))
}

// ---- Tasks ----

// checkTask validates a new task and fills its defaults. target is the
// queue's HTTP target: with a URI override, a task can leave its URL out.
func checkTask(t *cloudtaskspb.Task, now time.Time, target *cloudtaskspb.HttpTarget) error {
	switch {
	case t.GetAppEngineHttpRequest() != nil:
		return status.Error(codes.Unimplemented, "local-stack doesn't emulate App Engine: use an HTTP task.")
	case t.GetHttpRequest() == nil:
		return status.Error(codes.InvalidArgument, "The task needs an http_request.")
	}
	hr := t.GetHttpRequest()
	if hr.GetUrl() != "" || target.GetUriOverride() == nil {
		u, err := url.Parse(hr.GetUrl())
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return status.Errorf(codes.InvalidArgument, "Invalid URL %q: use an http or https URL.", hr.GetUrl())
		}
	}
	if hr.HttpMethod == cloudtaskspb.HttpMethod_HTTP_METHOD_UNSPECIFIED {
		hr.HttpMethod = cloudtaskspb.HttpMethod_POST
	}
	if len(hr.Body) > 0 && hr.HttpMethod != cloudtaskspb.HttpMethod_POST && hr.HttpMethod != cloudtaskspb.HttpMethod_PUT && hr.HttpMethod != cloudtaskspb.HttpMethod_PATCH {
		return status.Errorf(codes.InvalidArgument, "A task with a body must be POST, PUT or PATCH, not %s.", hr.HttpMethod)
	}
	if t.DispatchDeadline == nil {
		t.DispatchDeadline = durationpb.New(defaultDeadline)
	} else if d := t.DispatchDeadline.AsDuration(); d < 15*time.Second || d > 30*time.Minute {
		return status.Errorf(codes.InvalidArgument, "dispatch_deadline is %s: use 15s to 30m.", d)
	}
	if t.ScheduleTime == nil || t.ScheduleTime.AsTime().Before(now) {
		t.ScheduleTime = timestamp(now)
	}
	if t.ScheduleTime.AsTime().After(now.Add(30 * 24 * time.Hour)) {
		return status.Error(codes.InvalidArgument, "schedule_time can be at most 30 days ahead.")
	}
	return nil
}

// view returns what a task's view shows: BASIC leaves out the request's
// body and headers, which can be large or sensitive.
func view(t *cloudtaskspb.Task, v cloudtaskspb.Task_View) *cloudtaskspb.Task {
	out := cloneTask(t)
	out.View = v
	if v != cloudtaskspb.Task_FULL {
		out.View = cloudtaskspb.Task_BASIC
		if hr := out.GetHttpRequest(); hr != nil {
			hr.Body, hr.Headers = nil, nil
		}
	}
	return out
}

// queueHeaders are the headers Cloud Tasks adds to every attempt.
func queueHeaders(q queueName, taskID string, t *cloudtaskspb.Task, retries int32, previous int32) map[string]string {
	h := map[string]string{
		"User-Agent":                      "Google-Cloud-Tasks",
		"X-CloudTasks-QueueName":          q.ID,
		"X-CloudTasks-TaskName":           taskID,
		"X-CloudTasks-TaskRetryCount":     fmt.Sprint(retries),
		"X-CloudTasks-TaskExecutionCount": fmt.Sprint(t.GetResponseCount()),
		"X-CloudTasks-TaskETA":            fmt.Sprintf("%.6f", float64(t.GetScheduleTime().AsTime().UnixMicro())/1e6),
	}
	if previous != 0 {
		h["X-CloudTasks-TaskPreviousResponse"] = fmt.Sprint(previous)
		h["X-CloudTasks-TaskRetryReason"] = "HTTP status code " + fmt.Sprint(previous)
	}
	return h
}
