package scheduler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	scheduler "cloud.google.com/go/scheduler/apiv1"
	"cloud.google.com/go/scheduler/apiv1/schedulerpb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/gcp/delivery"
)

const parent = "projects/my-project/locations/europe-west1"

type stepClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// publisher records what jobs publish.
type publisher struct{ got chan *pubsubpb.PublishRequest }

func (p *publisher) Publish(_ context.Context, r *pubsubpb.PublishRequest) (*pubsubpb.PublishResponse, error) {
	if r.Topic == "projects/my-project/topics/missing" {
		return nil, status.Error(codes.NotFound, "Topic not found")
	}
	p.got <- r
	return &pubsubpb.PublishResponse{MessageIds: []string{"1"}}, nil
}

type call struct {
	path   string
	header http.Header
	body   string
}

type env struct {
	t        *testing.T
	ctx      context.Context
	dir      string
	clock    *stepClock
	pub      *publisher
	svc      *Service
	srv      *httptest.Server
	client   *scheduler.CloudSchedulerClient
	target   *httptest.Server
	idTokens delivery.IDTokenSource // set before open
	mu       sync.Mutex
	codes    []int
	calls    chan call
}

func newEnv(t *testing.T) *env {
	e := &env{t: t, ctx: context.Background(), dir: t.TempDir(), calls: make(chan call, 100),
		pub:   &publisher{got: make(chan *pubsubpb.PublishRequest, 100)},
		clock: &stepClock{t: time.Date(2026, 12, 3, 12, 0, 30, 0, time.UTC)}}
	e.target = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		e.mu.Lock()
		code := 200
		if len(e.codes) > 0 {
			code, e.codes = e.codes[0], e.codes[1:]
		}
		e.mu.Unlock()
		w.WriteHeader(code)
		e.calls <- call{r.URL.Path, r.Header.Clone(), string(b)}
	}))
	t.Cleanup(e.target.Close)
	e.open()
	t.Cleanup(e.close)
	return e
}

func (e *env) open() {
	svc, err := Open(e.dir, Options{Now: e.clock.Now, PubSub: e.pub, IDTokens: e.idTokens})
	if err != nil {
		e.t.Fatal(err)
	}
	h, err := svc.Handler()
	if err != nil {
		e.t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	c, err := scheduler.NewCloudSchedulerClient(e.ctx, option.WithEndpoint(srv.Listener.Addr().String()), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		e.t.Fatal(err)
	}
	e.svc, e.srv, e.client = svc, srv, c
}

func (e *env) close() {
	if e.svc == nil {
		return
	}
	e.client.Close()
	e.srv.Close()
	e.svc.Close()
	e.svc = nil
}

func (e *env) advance(d time.Duration) {
	e.clock.mu.Lock()
	e.clock.t = e.clock.t.Add(d)
	e.clock.mu.Unlock()
	e.svc.Wake()
}

func (e *env) next() call {
	e.t.Helper()
	select {
	case c := <-e.calls:
		return c
	case <-time.After(30 * time.Second): // backstop
		e.t.Fatal("no call")
		return call{}
	}
}

// settled waits until a job's last attempt is recorded at want.
func (e *env) settled(name string, want time.Time) *schedulerpb.Job {
	e.t.Helper()
	backstop := time.Now().Add(30 * time.Second)
	for {
		e.svc.mu.Lock()
		changed := e.svc.changed
		e.svc.mu.Unlock()
		j, err := e.client.GetJob(e.ctx, &schedulerpb.GetJobRequest{Name: name})
		if err != nil {
			e.t.Fatal(err)
		}
		if j.LastAttemptTime != nil && j.LastAttemptTime.AsTime().Equal(want) {
			e.svc.mu.Lock()
			running := e.svc.jobs[name].running
			e.svc.mu.Unlock()
			if !running {
				return j
			}
		}
		if time.Now().After(backstop) {
			e.t.Fatalf("%s: last attempt %v, want %s", name, j.LastAttemptTime.AsTime(), want)
		}
		select {
		case <-changed:
		case <-time.After(time.Second):
		}
	}
}

func (e *env) httpJob(id, schedule string, rc *schedulerpb.RetryConfig) *schedulerpb.Job {
	e.t.Helper()
	j, err := e.client.CreateJob(e.ctx, &schedulerpb.CreateJobRequest{Parent: parent, Job: &schedulerpb.Job{
		Name: parent + "/jobs/" + id, Schedule: schedule, RetryConfig: rc,
		Target: &schedulerpb.Job_HttpTarget{HttpTarget: &schedulerpb.HttpTarget{Uri: e.target.URL + "/" + id, Body: []byte("tick"),
			AuthorizationHeader: &schedulerpb.HttpTarget_OidcToken{OidcToken: &schedulerpb.OidcToken{ServiceAccountEmail: "cron@my-project.iam.gserviceaccount.com"}}}},
	}})
	if err != nil {
		e.t.Fatal(err)
	}
	return j
}

func TestHTTPSchedule(t *testing.T) {
	e := newEnv(t)
	j := e.httpJob("report", "*/5 * * * *", nil)
	if j.State != schedulerpb.Job_ENABLED || !j.ScheduleTime.AsTime().Equal(time.Date(2026, 12, 3, 12, 5, 0, 0, time.UTC)) {
		t.Fatalf("created: %v", j)
	}
	// Nothing runs before its time; the first look after 12:05 runs it,
	// stamped with the time it was scheduled for.
	e.advance(5 * time.Minute) // 12:05:30
	c := e.next()
	if c.path != "/report" || c.body != "tick" || c.header.Get("User-Agent") != "Google-Cloud-Scheduler" ||
		c.header.Get("X-Cloudscheduler-Jobname") != "report" || c.header.Get("X-Cloudscheduler-Scheduletime") != "2026-12-03T12:05:00Z" ||
		c.header.Get("Content-Type") != "application/octet-stream" || len(c.header.Get("Authorization")) < 50 {
		t.Errorf("call: %+v", c)
	}
	got := e.settled(j.Name, time.Date(2026, 12, 3, 12, 5, 30, 0, time.UTC))
	if got.Status.GetCode() != 0 || !got.ScheduleTime.AsTime().Equal(time.Date(2026, 12, 3, 12, 10, 0, 0, time.UTC)) {
		t.Errorf("after the run: %v", got)
	}

	// Paused, it skips its time. Another job run now proves the scheduler
	// looked: the paused job's next time would have moved in that look.
	if _, err := e.client.PauseJob(e.ctx, &schedulerpb.PauseJobRequest{Name: j.Name}); err != nil {
		t.Fatal(err)
	}
	other := e.httpJob("other", "0 0 1 1 *", nil)
	e.advance(5 * time.Minute) // 12:10:30
	e.client.RunJob(e.ctx, &schedulerpb.RunJobRequest{Name: other.Name})
	if c := e.next(); c.path != "/other" {
		t.Fatalf("the paused job ran: %s", c.path)
	}
	e.settled(other.Name, e.clock.Now())
	if got, _ := e.client.GetJob(e.ctx, &schedulerpb.GetJobRequest{Name: j.Name}); !got.LastAttemptTime.AsTime().Equal(time.Date(2026, 12, 3, 12, 5, 30, 0, time.UTC)) ||
		!got.ScheduleTime.AsTime().Equal(time.Date(2026, 12, 3, 12, 10, 0, 0, time.UTC)) {
		t.Errorf("paused job after the look: last %s, next %s", got.LastAttemptTime.AsTime(), got.ScheduleTime.AsTime())
	}
	// RunJob runs a paused job anyway, stamped now.
	e.client.RunJob(e.ctx, &schedulerpb.RunJobRequest{Name: j.Name})
	if c := e.next(); c.path != "/report" || c.header.Get("X-Cloudscheduler-Scheduletime") != "2026-12-03T12:10:30Z" {
		t.Errorf("run now: %s %v", c.path, c.header)
	}
	e.settled(j.Name, time.Date(2026, 12, 3, 12, 10, 30, 0, time.UTC))

	// An update without a mask replaces the settings, not the state or the
	// record of the last attempt.
	upd, err := e.client.UpdateJob(e.ctx, &schedulerpb.UpdateJobRequest{Job: &schedulerpb.Job{Name: j.Name, Schedule: "*/10 * * * *",
		Target: &schedulerpb.Job_HttpTarget{HttpTarget: &schedulerpb.HttpTarget{Uri: e.target.URL + "/report"}}}})
	if err != nil || upd.State != schedulerpb.Job_PAUSED || upd.LastAttemptTime == nil || upd.Schedule != "*/10 * * * *" {
		t.Errorf("update without a mask: %v %v", upd, err)
	}
	r, _ := e.client.ResumeJob(e.ctx, &schedulerpb.ResumeJobRequest{Name: j.Name})
	if !r.ScheduleTime.AsTime().Equal(time.Date(2026, 12, 3, 12, 20, 0, 0, time.UTC)) {
		t.Errorf("resumed: next %s", r.ScheduleTime.AsTime())
	}
}

func TestRetriesAndFailures(t *testing.T) {
	e := newEnv(t)
	e.mu.Lock()
	e.codes = []int{500, 503, 500}
	e.mu.Unlock()
	j := e.httpJob("flaky", "0 * * * *", &schedulerpb.RetryConfig{RetryCount: 2, MinBackoffDuration: durationpb.New(10 * time.Second)})
	e.advance(59*time.Minute + 30*time.Second) // 13:00
	e.next()
	got := e.settled(j.Name, time.Date(2026, 12, 3, 13, 0, 0, 0, time.UTC))
	if got.Status.GetCode() != int32(codes.Internal) {
		t.Errorf("failed status: %v", got.Status)
	}
	e.advance(10 * time.Second)
	e.next()
	e.settled(j.Name, time.Date(2026, 12, 3, 13, 0, 10, 0, time.UTC))
	// The second retry waits twice as long: at 10s it hasn't started, which
	// another job's run proves the scheduler checked.
	sync := e.httpJob("sync", "0 0 1 1 *", nil)
	e.advance(10 * time.Second)
	e.client.RunJob(e.ctx, &schedulerpb.RunJobRequest{Name: sync.Name})
	e.next()
	e.settled(sync.Name, e.clock.Now())
	e.svc.mu.Lock()
	early := e.svc.jobs[j.Name].running || !e.svc.jobs[j.Name].j.LastAttemptTime.AsTime().Equal(time.Date(2026, 12, 3, 13, 0, 10, 0, time.UTC))
	e.svc.mu.Unlock()
	if early {
		t.Fatal("the second retry came after 10s, not 20s")
	}
	e.advance(10 * time.Second) // doubled
	e.next()
	e.settled(j.Name, time.Date(2026, 12, 3, 13, 0, 30, 0, time.UTC))
	// Two retries used: nothing more until 14:00.
	e.advance(time.Hour - 30*time.Second)
	if c := e.next(); c.header.Get("X-Cloudscheduler-Scheduletime") != "2026-12-03T14:00:00Z" {
		t.Errorf("after the retries, the next call is the next run: %v", c.header)
	}
}

func TestPubSubTargetAndAdmin(t *testing.T) {
	e := newEnv(t)
	j, err := e.client.CreateJob(e.ctx, &schedulerpb.CreateJobRequest{Parent: parent, Job: &schedulerpb.Job{
		Name: parent + "/jobs/nightly", Schedule: "0 2 * * *", TimeZone: "Europe/Lisbon",
		Target: &schedulerpb.Job_PubsubTarget{PubsubTarget: &schedulerpb.PubsubTarget{TopicName: "projects/my-project/topics/maintenance",
			Data: []byte("vacuum"), Attributes: map[string]string{"kind": "nightly"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.RunJob(e.ctx, &schedulerpb.RunJobRequest{Name: j.Name}); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-e.pub.got:
		if p.Topic != "projects/my-project/topics/maintenance" || string(p.Messages[0].Data) != "vacuum" || p.Messages[0].Attributes["kind"] != "nightly" {
			t.Errorf("published: %v", p)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("nothing published")
	}

	// A topic that doesn't exist fails the attempt.
	upd, err := e.client.UpdateJob(e.ctx, &schedulerpb.UpdateJobRequest{
		Job: &schedulerpb.Job{Name: j.Name, Target: &schedulerpb.Job_PubsubTarget{PubsubTarget: &schedulerpb.PubsubTarget{
			TopicName: "projects/my-project/topics/missing", Data: []byte("x")}}, Schedule: "30 3 * * *"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"pubsub_target", "schedule"}},
	})
	if err != nil || upd.TimeZone != "Europe/Lisbon" || upd.Schedule != "30 3 * * *" {
		t.Fatalf("update: %v %v", upd, err)
	}
	e.client.RunJob(e.ctx, &schedulerpb.RunJobRequest{Name: j.Name})
	if got := e.settled(j.Name, e.clock.Now()); got.Status.GetCode() != int32(codes.NotFound) {
		t.Errorf("missing topic: %v", got.Status)
	}

	// Jobs survive a restart.
	e.close()
	e.open()
	if got, err := e.client.GetJob(e.ctx, &schedulerpb.GetJobRequest{Name: j.Name}); err != nil || got.Schedule != "30 3 * * *" {
		t.Errorf("after a restart: %v %v", got, err)
	}
	if err := e.client.DeleteJob(e.ctx, &schedulerpb.DeleteJobRequest{Name: j.Name}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.GetJob(e.ctx, &schedulerpb.GetJobRequest{Name: j.Name}); status.Code(err) != codes.NotFound {
		t.Errorf("after delete: %v", err)
	}
	if res, err := http.Get(e.srv.URL + "/v1/" + parent + "/jobs"); err != nil || res.StatusCode != 200 {
		t.Errorf("REST: %v %v", res, err)
	}
}

// A job with an OAuth token calls as its service account: the access token
// gcp-local's APIs accept as that account when IAM is enforced.
func TestOAuthTokenIsTheServiceAccounts(t *testing.T) {
	e := newEnv(t)
	j, err := e.client.CreateJob(e.ctx, &schedulerpb.CreateJobRequest{Parent: parent, Job: &schedulerpb.Job{
		Name: parent + "/jobs/publish", Schedule: "0 * * * *",
		Target: &schedulerpb.Job_HttpTarget{HttpTarget: &schedulerpb.HttpTarget{Uri: e.target.URL + "/publish",
			AuthorizationHeader: &schedulerpb.HttpTarget_OauthToken{OauthToken: &schedulerpb.OAuthToken{ServiceAccountEmail: "cron@my-project.iam.gserviceaccount.com"}}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.RunJob(e.ctx, &schedulerpb.RunJobRequest{Name: j.Name}); err != nil {
		t.Fatal(err)
	}
	if got := e.next().header.Get("Authorization"); got != "Bearer gcp-local:serviceAccount:cron@my-project.iam.gserviceaccount.com" {
		t.Errorf("Authorization: %q", got)
	}
}

// Firebase's onSchedule creates a job with an English-like schedule and
// updates it with a mask that names the job.
func TestFirebaseScheduledJob(t *testing.T) {
	e := newEnv(t)
	j, err := e.client.CreateJob(e.ctx, &schedulerpb.CreateJobRequest{Parent: parent, Job: &schedulerpb.Job{
		Name: parent + "/jobs/firebase-schedule-nightly-europe-west1", Schedule: "every day 02:00",
		Target: &schedulerpb.Job_HttpTarget{HttpTarget: &schedulerpb.HttpTarget{Uri: e.target.URL + "/nightly"}},
	}})
	if err != nil || j.Schedule != "every day 02:00" || !j.ScheduleTime.AsTime().Equal(time.Date(2026, 12, 4, 2, 0, 0, 0, time.UTC)) {
		t.Fatalf("created: %v %v", j, err)
	}
	upd, err := e.client.UpdateJob(e.ctx, &schedulerpb.UpdateJobRequest{
		Job:        &schedulerpb.Job{Name: j.Name, Schedule: "every 2 hours"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"name", "schedule"}},
	})
	if err != nil || upd.Schedule != "every 2 hours" || !upd.ScheduleTime.AsTime().Equal(time.Date(2026, 12, 3, 14, 0, 0, 0, time.UTC)) {
		t.Errorf("updated: %v %v", upd, err)
	}
}
