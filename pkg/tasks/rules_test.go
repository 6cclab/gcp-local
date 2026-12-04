package tasks

import (
	"testing"
	"time"

	"cloud.google.com/go/cloudtasks/apiv2/cloudtaskspb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestBackoff(t *testing.T) {
	// Cloud Tasks' documented example.
	rc := &cloudtaskspb.RetryConfig{MinBackoff: durationpb.New(10 * time.Second), MaxBackoff: durationpb.New(300 * time.Second), MaxDoublings: 3}
	want := []time.Duration{10, 20, 40, 80, 160, 240, 300, 300}
	for i, w := range want {
		if got := backoff(i+1, rc); got != w*time.Second {
			t.Errorf("retry %d: %s, want %s", i+1, got, w*time.Second)
		}
	}
	// The defaults: 0.1s doubling 16 times, capped at an hour.
	def := &cloudtaskspb.RetryConfig{}
	fillRetryDefaults(def)
	if got := backoff(1, def); got != 100*time.Millisecond {
		t.Errorf("first default retry: %s", got)
	}
	if got := backoff(500, def); got != time.Hour {
		t.Errorf("late default retry: %s", got)
	}
}

func TestShouldRetry(t *testing.T) {
	first := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	rc := func(attempts int32, dur time.Duration) *cloudtaskspb.RetryConfig {
		return &cloudtaskspb.RetryConfig{MaxAttempts: attempts, MaxRetryDuration: durationpb.New(dur)}
	}
	for _, c := range []struct {
		name     string
		rc       *cloudtaskspb.RetryConfig
		attempts int32
		elapsed  time.Duration
		want     bool
	}{
		{"attempts left", rc(3, 0), 2, 0, true},
		{"out of attempts", rc(3, 0), 3, 0, false},
		{"no limit", rc(-1, 0), 1000, 0, true},
		{"time left", rc(-1, time.Hour), 1000, 30 * time.Minute, true},
		{"out of time", rc(-1, time.Hour), 1, 2 * time.Hour, false},
		// With both, Cloud Tasks retries until both are reached.
		{"attempts used, time left", rc(3, time.Hour), 5, 30 * time.Minute, true},
		{"time used, attempts left", rc(3, time.Hour), 1, 2 * time.Hour, true},
		{"both used", rc(3, time.Hour), 3, 2 * time.Hour, false},
	} {
		if got := shouldRetry(c.attempts, first, first.Add(c.elapsed), c.rc); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

func TestBucket(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	var b bucket
	// A full bucket of 2 at 1 per second: two now, then one a second.
	for i := 0; i < 2; i++ {
		if ok, _ := b.take(now, 1, 2); !ok {
			t.Fatalf("take %d", i)
		}
	}
	ok, wait := b.take(now, 1, 2)
	if ok || wait != time.Second {
		t.Fatalf("empty bucket: %v %s", ok, wait)
	}
	if ok, _ := b.take(now.Add(500*time.Millisecond), 1, 2); ok {
		t.Error("half a token")
	}
	if ok, _ := b.take(now.Add(time.Second), 1, 2); !ok {
		t.Error("a second later")
	}
	// It never holds more than the burst.
	later := now.Add(time.Hour)
	n := 0
	for {
		if ok, _ := b.take(later, 1, 2); !ok {
			break
		}
		n++
	}
	if n != 2 {
		t.Errorf("after an hour: %d tokens", n)
	}
}

func TestFillQueueDefaults(t *testing.T) {
	q := &cloudtaskspb.Queue{Name: "projects/p/locations/l/queues/q"}
	if err := fillQueueDefaults(q); err != nil {
		t.Fatal(err)
	}
	rl, rc := q.RateLimits, q.RetryConfig
	if rl.MaxDispatchesPerSecond != 500 || rl.MaxBurstSize != 100 || rl.MaxConcurrentDispatches != 1000 ||
		rc.MaxAttempts != 100 || rc.MinBackoff.AsDuration() != 100*time.Millisecond || rc.MaxBackoff.AsDuration() != time.Hour || rc.MaxDoublings != 16 {
		t.Errorf("defaults: %v", q)
	}
	for _, bad := range []*cloudtaskspb.Queue{
		{RateLimits: &cloudtaskspb.RateLimits{MaxDispatchesPerSecond: 501}},
		{RateLimits: &cloudtaskspb.RateLimits{MaxConcurrentDispatches: 5001}},
		{RetryConfig: &cloudtaskspb.RetryConfig{MinBackoff: durationpb.New(time.Hour), MaxBackoff: durationpb.New(time.Minute)}},
		{RetryConfig: &cloudtaskspb.RetryConfig{MaxAttempts: -2}},
		{AppEngineRoutingOverride: &cloudtaskspb.AppEngineRouting{}},
	} {
		if err := fillQueueDefaults(bad); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
	if b := burstSize(1); b != 1 {
		t.Errorf("burst at 1/s: %d", b)
	}
}

func TestCheckTask(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	ok := &cloudtaskspb.Task{MessageType: &cloudtaskspb.Task_HttpRequest{HttpRequest: &cloudtaskspb.HttpRequest{Url: "http://localhost:8080/work"}}}
	if err := checkTask(ok, now, nil); err != nil {
		t.Fatal(err)
	}
	if ok.GetHttpRequest().HttpMethod != cloudtaskspb.HttpMethod_POST || ok.DispatchDeadline.AsDuration() != 10*time.Minute || !ok.ScheduleTime.AsTime().Equal(now) {
		t.Errorf("defaults: %v", ok)
	}
	req := func(hr *cloudtaskspb.HttpRequest) *cloudtaskspb.Task {
		return &cloudtaskspb.Task{MessageType: &cloudtaskspb.Task_HttpRequest{HttpRequest: hr}}
	}
	for name, bad := range map[string]*cloudtaskspb.Task{
		"no request":     {},
		"App Engine":     {MessageType: &cloudtaskspb.Task_AppEngineHttpRequest{AppEngineHttpRequest: &cloudtaskspb.AppEngineHttpRequest{}}},
		"bad URL":        req(&cloudtaskspb.HttpRequest{Url: "ftp://x"}),
		"GET with body":  req(&cloudtaskspb.HttpRequest{Url: "http://x", HttpMethod: cloudtaskspb.HttpMethod_GET, Body: []byte("x")}),
		"short deadline": {MessageType: ok.MessageType, DispatchDeadline: durationpb.New(time.Second)},
	} {
		if err := checkTask(proto.Clone(bad).(*cloudtaskspb.Task), now, nil); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A queue's URI override lets a task leave its URL out.
	noURL := req(&cloudtaskspb.HttpRequest{})
	if err := checkTask(noURL, now, &cloudtaskspb.HttpTarget{UriOverride: &cloudtaskspb.UriOverride{Host: proto.String("x")}}); err != nil {
		t.Errorf("URL from the queue: %v", err)
	}
}

func TestOverrideURL(t *testing.T) {
	o := &cloudtaskspb.UriOverride{
		Scheme: cloudtaskspb.UriOverride_HTTP.Enum(), Host: proto.String("localhost"), Port: proto.Int64(9006),
		PathOverride:  &cloudtaskspb.PathOverride{Path: "/my-project/europe-west1/worker/run"},
		QueryOverride: &cloudtaskspb.QueryOverride{QueryParams: "a=1"},
	}
	if got := overrideURL("https://worker-abc.a.run.app/old?x=y", o); got != "http://localhost:9006/my-project/europe-west1/worker/run?a=1" {
		t.Errorf("always: %s", got)
	}
	o.UriOverrideEnforceMode = cloudtaskspb.UriOverride_IF_NOT_EXISTS
	if got := overrideURL("https://keep.example.com/x", o); got != "https://keep.example.com/x" {
		t.Errorf("if not exists, with a URL: %s", got)
	}
	if got := overrideURL("", o); got != "http://localhost:9006/my-project/europe-west1/worker/run?a=1" {
		t.Errorf("if not exists, without one: %s", got)
	}
	if got := overrideURL("http://h:1/p", &cloudtaskspb.UriOverride{Host: proto.String("other")}); got != "http://other:1/p" {
		t.Errorf("host only: %s", got)
	}
}

func TestNames(t *testing.T) {
	if _, err := parseQueueName("projects/my-project/locations/europe-west1/queues/emails"); err != nil {
		t.Error(err)
	}
	for _, bad := range []string{"projects/my-project/locations/europe-west1/queues/bad_id", "projects/x/locations/l/queues/q", "queues/q"} {
		if _, err := parseQueueName(bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	q, id, err := parseTaskName("projects/my-project/locations/europe-west1/queues/emails/tasks/welcome_42")
	if err != nil || id != "welcome_42" || q.ID != "emails" {
		t.Errorf("task name: %v %s %v", q, id, err)
	}
}
