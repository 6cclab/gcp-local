// Package scheduler emulates Cloud Scheduler: jobs that run on a cron
// schedule, in their time zone, and call an HTTP URL or publish to a Pub/Sub
// topic in gcp-local, with Cloud Scheduler's retries.
package scheduler

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/scheduler/apiv1/schedulerpb"
	statuspb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/delivery"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
)

const migrationKey = "scheduler"

var migrations = []string{`
CREATE TABLE scheduler_jobs (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
`}

// Publisher publishes Pub/Sub messages: gcp-local's Pub/Sub.
type Publisher interface {
	Publish(context.Context, *pubsubpb.PublishRequest) (*pubsubpb.PublishResponse, error)
}

// Options configures the service.
type Options struct {
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// PubSub takes Pub/Sub targets; nil means they fail.
	PubSub Publisher
	// Client sends HTTP targets; nil means a plain HTTP client.
	Client *http.Client
	// IDTokens signs OIDC tokens; nil sends unsigned ones.
	IDTokens delivery.IDTokenSource
}

// Service is the Cloud Scheduler API and the scheduler.
type Service struct {
	schedulerpb.UnimplementedCloudSchedulerServer

	stateDir string
	opts     Options

	mu      sync.Mutex
	dbs     map[string]*sql.DB
	jobs    map[string]*jobState
	changed chan struct{}
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

type jobState struct {
	name    jobName
	j       *schedulerpb.Job
	running bool
	force   bool      // RunJob
	retries int       // retries of the current scheduled run
	first   time.Time // when the current scheduled run's first attempt ran
	retryAt time.Time // when the next retry runs, if one is due
}

// Open loads the jobs in stateDir and starts scheduling. Runs missed while
// gcp-local was stopped are skipped, as a paused job's are.
func Open(stateDir string, opts Options) (*Service, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Client == nil {
		opts.Client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{stateDir: stateDir, opts: opts, dbs: map[string]*sql.DB{}, jobs: map[string]*jobState{},
		changed: make(chan struct{}), ctx: ctx, cancel: cancel}
	projects, err := gcplocal.ListProjects(stateDir)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	now := opts.Now()
	for _, p := range projects {
		db, err := s.db(p)
		if err != nil {
			s.mu.Unlock()
			s.Close()
			return nil, err
		}
		rows, err := db.Query(`SELECT spec FROM scheduler_jobs`)
		if err != nil {
			s.mu.Unlock()
			s.Close()
			return nil, err
		}
		for rows.Next() {
			var spec string
			rows.Scan(&spec)
			j := &schedulerpb.Job{}
			if protojson.Unmarshal([]byte(spec), j) != nil {
				continue
			}
			n, _ := parseJobName(j.Name)
			if ht := j.GetHttpTarget(); ht != nil {
				defaultUserAgent(ht) // a job stored before it was set
			}
			if j.State == schedulerpb.Job_ENABLED && j.GetScheduleTime().AsTime().Before(now) {
				j.ScheduleTime = timestamppb.New(nextRun(j, now))
			}
			s.jobs[j.Name] = &jobState{name: n, j: j}
		}
		rows.Close()
	}
	s.mu.Unlock()
	s.wg.Add(1)
	go s.loop()
	return s, nil
}

// Close stops scheduling, waits for attempts in flight, and closes the
// databases.
func (s *Service) Close() error {
	s.mu.Lock()
	s.cancel()
	s.notifyLocked()
	s.mu.Unlock()
	s.wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	s.dbs = map[string]*sql.DB{}
	return errors.Join(errs...)
}

// Handler serves the API: gRPC, and REST under /v1/.
func (s *Service) Handler() (http.Handler, error) {
	g := grpc.NewServer()
	schedulerpb.RegisterCloudSchedulerServer(g, s)
	r := &rest.Handler{}
	if err := r.Register(schedulerpb.File_google_cloud_scheduler_v1_cloudscheduler_proto.Services().Get(0), s); err != nil {
		return nil, err
	}
	return rest.Mux(g, r), nil
}

func (s *Service) db(project string) (*sql.DB, error) {
	if db, ok := s.dbs[project]; ok {
		return db, nil
	}
	db, err := gcplocal.OpenProjectDB(s.stateDir, project)
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, migrationKey, migrations); err != nil {
		db.Close()
		return nil, err
	}
	s.dbs[project] = db
	return db, nil
}

func (s *Service) notifyLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// Wake makes the scheduler look again: tests call it after moving a
// stepped clock.
func (s *Service) Wake() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notifyLocked()
}

func (s *Service) saveLocked(js *jobState) error {
	db, err := s.db(js.name.Project)
	if err != nil {
		return err
	}
	data, err := protojson.Marshal(js.j)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO scheduler_jobs (name, spec) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET spec = excluded.spec`, js.j.Name, string(data))
	return err
}

func clone(j *schedulerpb.Job) *schedulerpb.Job { return proto.Clone(j).(*schedulerpb.Job) }

func jobNotFound(name string) error {
	return status.Errorf(codes.NotFound, "Job not found: %s.", name)
}

// ---- API ----

func (s *Service) CreateJob(_ context.Context, r *schedulerpb.CreateJobRequest) (*schedulerpb.Job, error) {
	if _, _, err := parseParent(r.GetParent()); err != nil {
		return nil, err
	}
	j := clone(r.GetJob())
	n, err := parseJobName(j.GetName())
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(j.Name, r.GetParent()+"/jobs/") {
		return nil, status.Errorf(codes.InvalidArgument, "The job %s isn't in %s.", j.Name, r.GetParent())
	}
	if err := checkJob(j); err != nil {
		return nil, err
	}
	now := s.opts.Now()
	j.State, j.Status, j.LastAttemptTime = schedulerpb.Job_ENABLED, nil, nil
	j.UserUpdateTime = timestamppb.New(now)
	j.ScheduleTime = timestamppb.New(nextRun(j, now))
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.jobs[j.Name]; ok {
		return nil, status.Errorf(codes.AlreadyExists, "Job %s already exists.", j.Name)
	}
	js := &jobState{name: n, j: j}
	if err := s.saveLocked(js); err != nil {
		return nil, err
	}
	s.jobs[j.Name] = js
	s.notifyLocked()
	return clone(j), nil
}

func (s *Service) GetJob(_ context.Context, r *schedulerpb.GetJobRequest) (*schedulerpb.Job, error) {
	if _, err := parseJobName(r.GetName()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	js, ok := s.jobs[r.GetName()]
	if !ok {
		return nil, jobNotFound(r.GetName())
	}
	return clone(js.j), nil
}

func (s *Service) ListJobs(_ context.Context, r *schedulerpb.ListJobsRequest) (*schedulerpb.ListJobsResponse, error) {
	if _, _, err := parseParent(r.GetParent()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	for name := range s.jobs {
		if strings.HasPrefix(name, r.GetParent()+"/jobs/") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	size := int(r.GetPageSize())
	if size <= 0 || size > 500 {
		size = 500
	}
	start := sort.SearchStrings(names, r.GetPageToken())
	if start < len(names) && names[start] == r.GetPageToken() {
		start++
	}
	out := &schedulerpb.ListJobsResponse{}
	for i := start; i < len(names) && len(out.Jobs) < size; i++ {
		out.Jobs = append(out.Jobs, clone(s.jobs[names[i]].j))
		if len(out.Jobs) == size && i+1 < len(names) {
			out.NextPageToken = names[i]
		}
	}
	return out, nil
}

func (s *Service) UpdateJob(_ context.Context, r *schedulerpb.UpdateJobRequest) (*schedulerpb.Job, error) {
	in := r.GetJob()
	if _, err := parseJobName(in.GetName()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	js, ok := s.jobs[in.GetName()]
	if !ok {
		return nil, jobNotFound(in.GetName())
	}
	j := clone(js.j)
	// "name" may be in the mask (firebase-tools sends it): the job is named
	// by the request's own name, so copying it changes nothing.
	if paths := r.GetUpdateMask().GetPaths(); len(paths) > 0 {
		// Targets are a oneof: setting one clears the others.
		if err := rest.ApplyMask(j, in, paths, "state", "status", "schedule_time", "last_attempt_time", "user_update_time"); err != nil {
			return nil, err
		}
	} else {
		keep := j
		j = clone(in)
		j.State, j.Status, j.LastAttemptTime = keep.State, keep.Status, keep.LastAttemptTime
	}
	if err := checkJob(j); err != nil {
		return nil, err
	}
	now := s.opts.Now()
	j.UserUpdateTime = timestamppb.New(now)
	if j.State == schedulerpb.Job_ENABLED {
		j.ScheduleTime = timestamppb.New(nextRun(j, now))
	}
	old := js.j
	js.j = j
	if err := s.saveLocked(js); err != nil {
		js.j = old
		return nil, err
	}
	s.notifyLocked()
	return clone(j), nil
}

func (s *Service) DeleteJob(_ context.Context, r *schedulerpb.DeleteJobRequest) (*emptypb.Empty, error) {
	n, err := parseJobName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.jobs[r.GetName()]; !ok {
		return nil, jobNotFound(r.GetName())
	}
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`DELETE FROM scheduler_jobs WHERE name = ?`, r.GetName()); err != nil {
		return nil, err
	}
	delete(s.jobs, r.GetName())
	return &emptypb.Empty{}, nil
}

func (s *Service) setState(name string, st schedulerpb.Job_State) (*schedulerpb.Job, error) {
	if _, err := parseJobName(name); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	js, ok := s.jobs[name]
	if !ok {
		return nil, jobNotFound(name)
	}
	now := s.opts.Now()
	js.j.State = st
	js.j.UserUpdateTime = timestamppb.New(now)
	js.retryAt = time.Time{}
	if st == schedulerpb.Job_ENABLED {
		js.j.ScheduleTime = timestamppb.New(nextRun(js.j, now))
	}
	if err := s.saveLocked(js); err != nil {
		return nil, err
	}
	s.notifyLocked()
	return clone(js.j), nil
}

func (s *Service) PauseJob(_ context.Context, r *schedulerpb.PauseJobRequest) (*schedulerpb.Job, error) {
	return s.setState(r.GetName(), schedulerpb.Job_PAUSED)
}

func (s *Service) ResumeJob(_ context.Context, r *schedulerpb.ResumeJobRequest) (*schedulerpb.Job, error) {
	return s.setState(r.GetName(), schedulerpb.Job_ENABLED)
}

// RunJob runs a job now, outside its schedule.
func (s *Service) RunJob(_ context.Context, r *schedulerpb.RunJobRequest) (*schedulerpb.Job, error) {
	if _, err := parseJobName(r.GetName()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	js, ok := s.jobs[r.GetName()]
	if !ok {
		return nil, jobNotFound(r.GetName())
	}
	js.force = true
	s.notifyLocked()
	return clone(js.j), nil
}

// ---- Running jobs ----

func (s *Service) loop() {
	defer s.wg.Done()
	for {
		s.mu.Lock()
		if s.ctx.Err() != nil {
			s.mu.Unlock()
			return
		}
		now := s.opts.Now()
		next := s.startDueLocked(now)
		changed := s.changed
		s.mu.Unlock()
		var timer *time.Timer
		var ready <-chan time.Time
		if !next.IsZero() {
			timer = time.NewTimer(max(next.Sub(now), time.Millisecond))
			ready = timer.C
		}
		select {
		case <-changed:
		case <-ready:
		case <-s.ctx.Done():
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

// startDueLocked starts every job that's due and returns when to look
// again.
func (s *Service) startDueLocked(now time.Time) time.Time {
	var next time.Time
	later := func(t time.Time) {
		if !t.IsZero() && (next.IsZero() || t.Before(next)) {
			next = t
		}
	}
	for _, js := range s.jobs {
		if js.running {
			continue
		}
		j := js.j
		var scheduledFor time.Time
		switch {
		case js.force:
			js.force, scheduledFor = false, now
			js.retries, js.first, js.retryAt = 0, now, time.Time{}
		case j.State != schedulerpb.Job_ENABLED:
			continue
		case !js.retryAt.IsZero() && !js.retryAt.After(now):
			js.retryAt, scheduledFor = time.Time{}, now
		case !j.GetScheduleTime().AsTime().After(now):
			// A scheduled run: the next one is due from now on.
			scheduledFor = j.GetScheduleTime().AsTime()
			js.retries, js.first, js.retryAt = 0, now, time.Time{}
			j.ScheduleTime = timestamppb.New(nextRun(j, now))
			s.saveLocked(js)
		default:
			later(js.retryAt)
			later(j.GetScheduleTime().AsTime())
			continue
		}
		js.running = true
		s.wg.Add(1)
		go s.attempt(js, clone(j), scheduledFor, now)
		later(j.GetScheduleTime().AsTime())
	}
	return next
}

// attempt runs a job's target once and records the outcome.
func (s *Service) attempt(js *jobState, j *schedulerpb.Job, scheduledFor, started time.Time) {
	defer s.wg.Done()
	var st *statuspb.Status
	switch {
	case j.GetHttpTarget() != nil:
		st = s.sendHTTP(j, scheduledFor, started)
	case j.GetPubsubTarget() != nil:
		st = s.publish(j)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.notifyLocked()
	js.running = false
	if cur, ok := s.jobs[j.Name]; !ok || cur != js {
		return // deleted meanwhile
	}
	if s.ctx.Err() != nil && st.GetCode() == int32(codes.Unavailable) {
		return // stopped by Close
	}
	now := s.opts.Now()
	js.j.LastAttemptTime = timestamppb.New(started)
	js.j.Status = st
	if st.GetCode() != int32(codes.OK) {
		next := time.Time{}
		if js.j.State == schedulerpb.Job_ENABLED {
			next = js.j.GetScheduleTime().AsTime()
		}
		js.retryAt = retryAt(effectiveRetry(js.j), js.retries, js.first, now, next)
		if !js.retryAt.IsZero() {
			js.retries++
		}
	}
	s.saveLocked(js)
}

func (s *Service) sendHTTP(j *schedulerpb.Job, scheduledFor, now time.Time) *statuspb.Status {
	ht := j.GetHttpTarget()
	ctx, cancel := context.WithTimeout(s.ctx, j.GetAttemptDeadline().AsDuration())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, ht.GetHttpMethod().String(), ht.GetUri(), bytes.NewReader(ht.GetBody()))
	if err != nil {
		return &statuspb.Status{Code: int32(codes.InvalidArgument), Message: err.Error()}
	}
	for k, v := range ht.GetHeaders() {
		req.Header.Set(k, v)
	}
	if len(ht.GetBody()) > 0 && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	n, _ := parseJobName(j.Name)
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("X-CloudScheduler", "true")
	req.Header.Set("X-CloudScheduler-JobName", n.ID)
	req.Header.Set("X-CloudScheduler-ScheduleTime", scheduledFor.UTC().Format(time.RFC3339))
	switch {
	case ht.GetOidcToken() != nil:
		aud := ht.GetOidcToken().GetAudience()
		if aud == "" {
			aud = ht.GetUri()
		}
		req.Header.Set("Authorization", "Bearer "+delivery.MakeIDToken(s.opts.IDTokens, ht.GetOidcToken().GetServiceAccountEmail(), aud, now))
	case ht.GetOauthToken() != nil:
		req.Header.Set("Authorization", "Bearer "+delivery.AccessToken(ht.GetOauthToken().GetServiceAccountEmail()))
	}
	res, err := s.opts.Client.Do(req)
	if err != nil {
		return delivery.NoAnswer()
	}
	io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
	res.Body.Close()
	st := delivery.HTTPStatus(res.StatusCode)
	if st.Code == int32(codes.OK) {
		return &statuspb.Status{}
	}
	return st
}

func (s *Service) publish(j *schedulerpb.Job) *statuspb.Status {
	if s.opts.PubSub == nil {
		return &statuspb.Status{Code: int32(codes.FailedPrecondition), Message: "Pub/Sub isn't running in gcp-local."}
	}
	pt := j.GetPubsubTarget()
	_, err := s.opts.PubSub.Publish(s.ctx, &pubsubpb.PublishRequest{Topic: pt.GetTopicName(),
		Messages: []*pubsubpb.PubsubMessage{{Data: pt.GetData(), Attributes: pt.GetAttributes()}}})
	if err != nil {
		return status.Convert(err).Proto()
	}
	return &statuspb.Status{}
}

// JobSummary describes a job for the console.
type JobSummary struct {
	ID, Location, Schedule, TimeZone, State, Target, LastStatus string
	Next, Last                                                  time.Time
}

// Summaries lists a project's jobs.
func (s *Service) Summaries(project string) []JobSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []JobSummary
	for _, js := range s.jobs {
		if js.name.Project != project {
			continue
		}
		j := js.j
		sum := JobSummary{ID: js.name.ID, Location: js.name.Location, Schedule: j.Schedule, TimeZone: j.TimeZone,
			State: strings.ToLower(j.State.String())}
		if j.State == schedulerpb.Job_ENABLED {
			sum.Next = j.GetScheduleTime().AsTime()
		}
		if j.LastAttemptTime != nil {
			sum.Last = j.LastAttemptTime.AsTime()
			sum.LastStatus = "ok"
			if j.GetStatus().GetCode() != 0 {
				sum.LastStatus = j.GetStatus().GetMessage()
			}
		}
		switch {
		case j.GetHttpTarget() != nil:
			sum.Target = j.GetHttpTarget().GetHttpMethod().String() + " " + j.GetHttpTarget().GetUri()
		case j.GetPubsubTarget() != nil:
			sum.Target = "Pub/Sub: " + j.GetPubsubTarget().GetTopicName()[strings.LastIndex(j.GetPubsubTarget().GetTopicName(), "/")+1:]
		}
		out = append(out, sum)
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Location+out[i].ID < out[k].Location+out[k].ID })
	return out
}
