package run

// Cloud Run jobs: a job's execution runs its tasks as containers, each to
// completion, with the job's parallelism, retries and timeout.

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
	"github.com/6cclab/stackyard/pkg/gcp/logging"

	statuspb "google.golang.org/genproto/googleapis/rpc/status"
)

// maxTaskLog caps what's kept of one task's output.
const maxTaskLog = 1 << 20

const jobStoppedMessage = "gcp-local stopped while the task ran."

// running is an execution in progress.
type running struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type specWriter interface {
	Exec(string, ...any) (sql.Result, error)
}

func (s *Service) jobOpLocked(db specWriter, parent string, md proto.Message) (*longrunningpb.Operation, error) {
	a, err := anypb.New(md)
	if err != nil {
		return nil, err
	}
	op := &longrunningpb.Operation{Name: parent + "/operations/" + randomUUID(), Metadata: a}
	return op, s.SaveLocked(db, op)
}

// ---- Storage ----

func saveSpec(db specWriter, table, name, parentCol, parent string, m proto.Message) error {
	data, err := protojson.Marshal(m)
	if err != nil {
		return err
	}
	if parentCol == "" {
		_, err = db.Exec(`INSERT INTO `+table+` (name, spec) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET spec = excluded.spec`, name, string(data))
		return err
	}
	_, err = db.Exec(`INSERT INTO `+table+` (name, `+parentCol+`, spec) VALUES (?, ?, ?) ON CONFLICT (name) DO UPDATE SET spec = excluded.spec`, name, parent, string(data))
	return err
}

func loadSpec(db *sql.DB, table, name string, out proto.Message) (bool, error) {
	var spec string
	err := db.QueryRow(`SELECT spec FROM `+table+` WHERE name = ?`, name).Scan(&spec)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, protojson.Unmarshal([]byte(spec), out)
}

func (s *Service) jobLocked(n jobName) (*sql.DB, *runpb.Job, error) {
	db, err := s.db(n.Project)
	if err != nil {
		return nil, nil, err
	}
	j := &runpb.Job{}
	found, err := loadSpec(db, "run_jobs", n.String(), j)
	if err != nil {
		return nil, nil, err
	}
	if !found {
		return db, nil, status.Errorf(codes.NotFound, "Job %s doesn't exist.", n.ID)
	}
	return db, j, nil
}

func (s *Service) executionLocked(name string) (*sql.DB, *runpb.Execution, error) {
	n, _, err := parseExecutionName(name)
	if err != nil {
		return nil, nil, err
	}
	db, err := s.db(n.Project)
	if err != nil {
		return nil, nil, err
	}
	e := &runpb.Execution{}
	found, err := loadSpec(db, "run_executions", name, e)
	if err != nil {
		return nil, nil, err
	}
	if !found {
		return nil, nil, status.Errorf(codes.NotFound, "Execution %s doesn't exist.", name[strings.LastIndex(name, "/")+1:])
	}
	return db, e, nil
}

func tasksLocked(db *sql.DB, execution string) ([]*runpb.Task, error) {
	rows, err := db.Query(`SELECT spec FROM run_tasks WHERE execution = ?`, execution)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*runpb.Task
	for rows.Next() {
		var spec string
		rows.Scan(&spec)
		t := &runpb.Task{}
		if err := protojson.Unmarshal([]byte(spec), t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Index < out[k].Index })
	return out, rows.Err()
}

// ---- Jobs API ----

func (s *Service) CreateJob(_ context.Context, r *runpb.CreateJobRequest) (*longrunningpb.Operation, error) {
	if _, _, err := parseParent(r.GetParent()); err != nil {
		return nil, err
	}
	n, err := parseJobName(r.GetParent() + "/jobs/" + r.GetJobId())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.putJobLocked(n, r.GetJob(), true, r.GetValidateOnly())
}

func (s *Service) UpdateJob(_ context.Context, r *runpb.UpdateJobRequest) (*longrunningpb.Operation, error) {
	n, err := parseJobName(r.GetJob().GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, cur, err := s.jobLocked(n)
	if cur == nil && status.Code(err) == codes.NotFound && r.GetAllowMissing() {
		return s.putJobLocked(n, r.GetJob(), true, r.GetValidateOnly())
	}
	if err != nil {
		return nil, err
	}
	if r.GetJob().GetEtag() != "" && r.GetJob().GetEtag() != cur.Etag {
		return nil, status.Errorf(codes.Aborted, "Job %s has changed since you read it (its etag is %s).", n.ID, cur.Etag)
	}
	return s.putJobLocked(n, r.GetJob(), false, r.GetValidateOnly())
}

// putJobLocked creates a job, or a new generation of one, and pulls its
// image in the background.
func (s *Service) putJobLocked(n jobName, in *runpb.Job, create, validateOnly bool) (*longrunningpb.Operation, error) {
	j := proto.Clone(in).(*runpb.Job)
	if err := validateJob(j); err != nil {
		return nil, err
	}
	if token := j.GetStartExecutionToken() + j.GetRunExecutionToken(); token != "" && len(n.ID)+len(token) >= 63 {
		return nil, status.Error(codes.InvalidArgument, "The job name and execution token must total fewer than 63 characters.")
	}
	db, cur, err := s.jobLocked(n)
	if db == nil {
		return nil, err
	}
	generation := int64(1)
	switch {
	case create && cur != nil:
		return nil, status.Errorf(codes.AlreadyExists, "Job %s already exists.", n.ID)
	case create:
		j.Uid, j.CreateTime = "", nil
	default:
		generation = cur.Generation + 1
		j.Uid, j.CreateTime, j.Creator = cur.Uid, cur.CreateTime, cur.Creator
		j.ExecutionCount, j.LatestCreatedExecution = cur.ExecutionCount, cur.LatestCreatedExecution
	}
	fillJobDefaults(j, n, generation, s.opts.Now())
	op := &longrunningpb.Operation{Name: "projects/" + n.Project + "/locations/" + n.Location + "/operations/" + randomUUID()}
	if validateOnly {
		md, _ := anypb.New(j)
		op.Metadata, op.Done = md, true
		op.Result = &longrunningpb.Operation_Response{Response: md}
		return op, nil
	}
	start := j.GetStartExecutionToken() != "" || j.GetRunExecutionToken() != ""
	if !create && (j.GetStartExecutionToken() == cur.GetStartExecutionToken() && j.GetRunExecutionToken() == cur.GetRunExecutionToken()) {
		start = false // the same token doesn't run the job again
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := saveSpec(tx, "run_jobs", j.Name, "", "", j); err != nil {
		return nil, err
	}
	if op, err = s.jobOpLocked(tx, "projects/"+n.Project+"/locations/"+n.Location, j); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	res := proto.Clone(op).(*longrunningpb.Operation)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		var failure error
		for _, c := range j.Template.Template.Containers {
			if failure = s.pull(c.Image); failure != nil {
				break
			}
		}
		if s.ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		db, cur, err := s.jobLocked(n)
		if err != nil || cur.Uid != j.Uid || cur.Generation != j.Generation {
			if db != nil {
				s.FinishLocked(db, op, nil, status.Newf(codes.Aborted, "Job %s changed before this update finished.", n.ID))
			}
			return
		}
		if failure != nil {
			s.finishJobLocked(db, op, cur, status.New(codes.InvalidArgument, failure.Error()))
			return
		}
		if start {
			// The execution runs under the new generation.
			var wait *longrunningpb.Operation
			if cur.GetRunExecutionToken() != "" {
				wait = op
			}
			token := cur.GetRunExecutionToken() + cur.GetStartExecutionToken()
			if _, _, err := s.startExecutionLocked(db, n, cur, nil, token, wait); err != nil {
				s.finishJobLocked(db, op, cur, status.Convert(err))
				return
			}
			if wait != nil {
				return
			}
		}
		s.finishJobLocked(db, op, cur, nil)
	}()
	return res, nil
}

func (s *Service) finishJobLocked(db *sql.DB, op *longrunningpb.Operation, j *runpb.Job, failure *status.Status) {
	j.Reconciling, j.ObservedGeneration = false, j.Generation
	j.TerminalCondition = &runpb.Condition{Type: "Ready", State: runpb.Condition_CONDITION_SUCCEEDED, LastTransitionTime: timestamppb.New(s.opts.Now())}
	if failure != nil {
		j.TerminalCondition.State, j.TerminalCondition.Message = runpb.Condition_CONDITION_FAILED, failure.Message()
	}
	if err := saveSpec(db, "run_jobs", j.Name, "", "", j); err != nil {
		failure = status.New(codes.Internal, err.Error())
	}
	s.FinishLocked(db, op, j, failure)
}

func (s *Service) GetJob(_ context.Context, r *runpb.GetJobRequest) (*runpb.Job, error) {
	n, err := parseJobName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, j, err := s.jobLocked(n)
	return j, err
}

func (s *Service) ListJobs(_ context.Context, r *runpb.ListJobsRequest) (*runpb.ListJobsResponse, error) {
	project, _, err := parseParent(r.GetParent())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	prefix := r.GetParent() + "/jobs/"
	rows, err := db.Query(`SELECT spec FROM run_jobs WHERE name > ? AND name < ? ORDER BY name`, prefix, prefix+"\xff")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &runpb.ListJobsResponse{}
	for rows.Next() {
		var spec string
		rows.Scan(&spec)
		j := &runpb.Job{}
		if err := protojson.Unmarshal([]byte(spec), j); err != nil {
			return nil, err
		}
		out.Jobs = append(out.Jobs, j)
	}
	return out, nil
}

// DeleteJob deletes a job and its executions, stopping any that run.
func (s *Service) DeleteJob(_ context.Context, r *runpb.DeleteJobRequest) (*longrunningpb.Operation, error) {
	n, err := parseJobName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	db, j, err := s.jobLocked(n)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if r.GetEtag() != "" && r.GetEtag() != j.Etag {
		s.mu.Unlock()
		return nil, status.Errorf(codes.Aborted, "Job %s has changed since you read it (its etag is %s).", n.ID, j.Etag)
	}
	if r.GetValidateOnly() {
		s.mu.Unlock()
		md, _ := anypb.New(j)
		return &longrunningpb.Operation{Name: "projects/" + n.Project + "/locations/" + n.Location + "/operations/" + randomUUID(), Done: true,
			Metadata: md, Result: &longrunningpb.Operation_Response{Response: md}}, nil
	}
	var stop []*running
	for name, run := range s.executions {
		if strings.HasPrefix(name, n.String()+"/executions/") {
			stop = append(stop, run)
		}
	}
	s.mu.Unlock()
	for _, run := range stop {
		run.cancel()
		<-run.done
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db.Exec(`DELETE FROM run_tasks WHERE execution LIKE ?`, n.String()+"/executions/%")
	db.Exec(`DELETE FROM run_executions WHERE job = ?`, n.String())
	db.Exec(`DELETE FROM run_jobs WHERE name = ?`, n.String())
	iampolicy.Delete(db, n.String())
	os.RemoveAll(s.jobLogDir(n))
	op, err := s.jobOpLocked(db, "projects/"+n.Project+"/locations/"+n.Location, j)
	if err != nil {
		return nil, err
	}
	if err := s.FinishLocked(db, op, j, nil); err != nil {
		return nil, err
	}
	return op, nil
}

// RunJob starts an execution. Its operation finishes when the execution
// does, as gcloud run jobs execute --wait expects.
func (s *Service) RunJob(_ context.Context, r *runpb.RunJobRequest) (*longrunningpb.Operation, error) {
	n, err := parseJobName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, j, err := s.jobLocked(n)
	if err != nil {
		return nil, err
	}
	if r.GetEtag() != "" && r.GetEtag() != j.Etag {
		return nil, status.Errorf(codes.Aborted, "Job %s has changed since you read it (its etag is %s).", n.ID, j.Etag)
	}
	if j.GetTerminalCondition().GetState() != runpb.Condition_CONDITION_SUCCEEDED {
		msg := fmt.Sprintf("Job %s isn't ready: it's still being created.", n.ID)
		if j.GetTerminalCondition().GetState() == runpb.Condition_CONDITION_FAILED {
			msg = fmt.Sprintf("Job %s isn't ready: %s", n.ID, j.TerminalCondition.Message)
		}
		return nil, status.Error(codes.FailedPrecondition, msg)
	}
	if r.GetValidateOnly() {
		if _, _, err := applyOverrides(j, r.GetOverrides()); err != nil {
			return nil, err
		}
		return &longrunningpb.Operation{Name: "projects/" + n.Project + "/locations/" + n.Location + "/operations/" + randomUUID(), Done: true}, nil
	}
	_, op, err := s.startExecutionLocked(db, n, j, r.GetOverrides(), "", nil)
	if err != nil {
		return nil, err
	}
	return proto.Clone(op).(*longrunningpb.Operation), nil
}

// startExecutionLocked creates an execution and its tasks, and runs them.
func (s *Service) startExecutionLocked(db *sql.DB, n jobName, j *runpb.Job, o *runpb.RunJobRequest_Overrides, token string, jobOp *longrunningpb.Operation) (*runpb.Execution, *longrunningpb.Operation, error) {
	template, count, err := applyOverrides(j, o)
	if err != nil {
		return nil, nil, err
	}
	now := s.opts.Now()
	ts := timestamppb.New(now)
	id := executionID(n.ID)
	if token != "" {
		id = n.ID + "-" + token
		if exists, err := loadSpec(db, "run_executions", n.String()+"/executions/"+id, &runpb.Execution{}); err != nil {
			return nil, nil, err
		} else if exists {
			return nil, nil, status.Errorf(codes.AlreadyExists, "Execution %s already exists.", id)
		}
	}
	e := &runpb.Execution{
		Name: n.String() + "/executions/" + id, Uid: randomUUID(), Creator: "gcp-local", Generation: 1,
		Labels: j.Template.Labels, Annotations: j.Template.Annotations,
		CreateTime: ts, UpdateTime: ts, LaunchStage: j.LaunchStage, Job: n.ID,
		Parallelism: j.Template.Parallelism, TaskCount: count, Template: template, ObservedGeneration: 1,
		Reconciling: true, Etag: `"` + strconv.FormatInt(now.UnixNano(), 36) + `"`,
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	tasks := make([]*runpb.Task, count)
	for i := range tasks {
		tasks[i] = &runpb.Task{
			Name: taskName(e.Name, i), Uid: randomUUID(), Generation: 1, Labels: e.Labels,
			CreateTime: ts, UpdateTime: ts, Job: n.ID, Execution: id,
			Containers: template.Containers, MaxRetries: template.GetMaxRetries(), Timeout: template.Timeout,
			ServiceAccount: template.ServiceAccount, Index: int32(i), ObservedGeneration: 1,
		}
		if err := saveSpec(tx, "run_tasks", tasks[i].Name, "execution", e.Name, tasks[i]); err != nil {
			return nil, nil, err
		}
	}
	tally(e, tasks, now)
	if err := saveSpec(tx, "run_executions", e.Name, "job", n.String(), e); err != nil {
		return nil, nil, err
	}
	next := proto.Clone(j).(*runpb.Job)
	next.ExecutionCount++
	next.LatestCreatedExecution = &runpb.ExecutionReference{Name: e.Name, CreateTime: ts, CompletionStatus: completionStatus(e)}
	if err := saveSpec(tx, "run_jobs", j.Name, "", "", next); err != nil {
		return nil, nil, err
	}
	op, err := s.jobOpLocked(tx, "projects/"+n.Project+"/locations/"+n.Location, e)
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	j.ExecutionCount, j.LatestCreatedExecution = next.ExecutionCount, next.LatestCreatedExecution
	ctx, cancel := context.WithCancel(s.ctx)
	run := &running{cancel: cancel, done: make(chan struct{})}
	s.executions[e.Name] = run
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer close(run.done)
		defer cancel()
		s.runExecution(ctx, n, e.Name, op, jobOp, j.Uid, j.Generation)
	}()
	return e, op, nil
}

// ---- Running an execution ----

func (s *Service) runExecution(ctx context.Context, n jobName, name string, op, jobOp *longrunningpb.Operation, uid string, generation int64) {
	s.mu.Lock()
	db, e, err := s.executionLocked(name)
	if err != nil {
		s.mu.Unlock()
		return
	}
	tasks, _ := tasksLocked(db, name)
	e.StartTime = timestamppb.New(s.opts.Now())
	saveSpec(db, "run_executions", name, "job", n.String(), e)
	s.mu.Unlock()

	limit := int(e.Parallelism)
	if limit <= 0 || limit > len(tasks) {
		limit = len(tasks)
	}
	slots := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for _, t := range tasks {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			defer func() { <-slots }()
			s.runTask(ctx, n, name, index, len(tasks))
		}(int(t.Index))
	}
	wg.Wait()

	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.executions, name)
	db, e, err = s.executionLocked(name)
	if err != nil {
		return // deleted meanwhile
	}
	tasks, _ = tasksLocked(db, name)
	now := s.opts.Now()
	// Tasks that never started were cancelled, or gcp-local stopped.
	for _, t := range tasks {
		if o := outcomeOf(t); o == taskPending || o == taskRunning {
			s.endTask(t, now, runpb.Condition_CANCELLED, "The execution was cancelled.")
			if s.ctx.Err() != nil {
				s.endTask(t, now, runpb.Condition_EXECUTION_REASON_UNDEFINED, jobStoppedMessage)
			}
			saveSpec(db, "run_tasks", t.Name, "execution", name, t)
		}
	}
	tally(e, tasks, now)
	e.UpdateTime = timestamppb.New(now)
	saveSpec(db, "run_executions", name, "job", n.String(), e)
	s.updateLatestLocked(db, n, e)
	var failure *status.Status
	switch completionStatus(e) {
	case runpb.ExecutionReference_EXECUTION_CANCELLED:
		failure = status.New(codes.Canceled, e.Conditions[0].Message)
	case runpb.ExecutionReference_EXECUTION_FAILED:
		failure = status.New(codes.Aborted, e.Conditions[0].Message)
	}
	s.FinishLocked(db, op, e, failure)
	if jobOp != nil {
		_, j, err := s.jobLocked(n)
		if err != nil || j.Uid != uid || j.Generation != generation {
			s.FinishLocked(db, jobOp, nil, status.New(codes.Aborted, "The job changed before its execution finished."))
		} else {
			s.finishJobLocked(db, jobOp, j, failure)
		}
	}
}

// updateLatestLocked refreshes a job's reference to its latest execution.
func (s *Service) updateLatestLocked(db *sql.DB, n jobName, e *runpb.Execution) {
	_, j, err := s.jobLocked(n)
	if err != nil || j.GetLatestCreatedExecution().GetName() != e.Name {
		return
	}
	j.LatestCreatedExecution.CompletionTime = e.CompletionTime
	j.LatestCreatedExecution.CompletionStatus = completionStatus(e)
	saveSpec(db, "run_jobs", j.Name, "", "", j)
}

// endTask marks a task finished; reason is CANCELLED, NON_ZERO_EXIT_CODE,
// or undefined for success.
func (s *Service) endTask(t *runpb.Task, now time.Time, reason runpb.Condition_ExecutionReason, message string) {
	ts := timestamppb.New(now)
	c := &runpb.Condition{Type: "Completed", State: runpb.Condition_CONDITION_FAILED, Message: message, LastTransitionTime: ts}
	switch reason {
	case runpb.Condition_EXECUTION_REASON_UNDEFINED:
		if message == "" {
			c.State, c.Message = runpb.Condition_CONDITION_SUCCEEDED, "Task completed successfully."
		}
	default:
		c.Reasons = &runpb.Condition_ExecutionReason_{ExecutionReason: reason}
	}
	t.Conditions = []*runpb.Condition{c}
	t.CompletionTime, t.UpdateTime = ts, ts
}

func (s *Service) saveTaskLocked(n jobName, execution string, t *runpb.Task) (*sql.DB, bool) {
	db, e, err := s.executionLocked(execution)
	if err != nil {
		return nil, false // deleted meanwhile
	}
	saveSpec(db, "run_tasks", t.Name, "execution", execution, t)
	tasks, _ := tasksLocked(db, execution)
	tally(e, tasks, s.opts.Now())
	e.CompletionTime = nil // set when every task has finished
	saveSpec(db, "run_executions", execution, "job", n.String(), e)
	return db, true
}

// runTask runs a task's attempts until one succeeds or its retries run out.
func (s *Service) runTask(ctx context.Context, n jobName, execution string, index, count int) {
	name := taskName(execution, index)
	s.mu.Lock()
	db, e, err := s.executionLocked(execution)
	t := &runpb.Task{}
	if err == nil {
		_, err = loadSpec(db, "run_tasks", name, t)
	}
	s.mu.Unlock()
	if err != nil {
		return
	}
	logPath := s.taskLogPath(n, execution, index)
	os.MkdirAll(filepath.Dir(logPath), 0o755)
	logFile, err := os.Create(logPath)
	if err != nil {
		return
	}
	defer logFile.Close()
	log := &cappedWriter{w: logFile, left: maxTaskLog}

	for attempt := 0; ; attempt++ {
		now := s.opts.Now()
		s.mu.Lock()
		if t.StartTime == nil {
			t.StartTime = timestamppb.New(now)
		}
		t.Conditions = []*runpb.Condition{{Type: "Completed", State: runpb.Condition_CONDITION_RECONCILING, LastTransitionTime: timestamppb.New(now)}}
		_, ok := s.saveTaskLocked(n, execution, t)
		s.mu.Unlock()
		if !ok {
			return
		}

		code, timedOut, err := s.attemptTask(ctx, n, execution, t, e.Template.Volumes, attempt, count, log)

		s.mu.Lock()
		now = s.opts.Now()
		result := &runpb.TaskAttemptResult{ExitCode: int32(code), Status: &statuspb.Status{}}
		switch {
		case ctx.Err() != nil:
			reason, msg := runpb.Condition_CANCELLED, "The execution was cancelled."
			if s.ctx.Err() != nil {
				reason, msg = runpb.Condition_EXECUTION_REASON_UNDEFINED, jobStoppedMessage
			}
			s.endTask(t, now, reason, msg)
			s.saveTaskLocked(n, execution, t)
			s.mu.Unlock()
			return
		case err != nil:
			result.Status = &statuspb.Status{Code: int32(codes.FailedPrecondition), Message: err.Error()}
		case timedOut:
			result.Status = &statuspb.Status{Code: int32(codes.DeadlineExceeded), Message: fmt.Sprintf("The task ran longer than its %s timeout.", t.GetTimeout().AsDuration())}
		case code != 0:
			result.Status = &statuspb.Status{Code: int32(codes.Unknown), Message: fmt.Sprintf("The container exited with code %d.", code)}
		}
		t.LastAttemptResult = result
		if result.Status.Code == 0 {
			s.endTask(t, now, runpb.Condition_EXECUTION_REASON_UNDEFINED, "")
			s.saveTaskLocked(n, execution, t)
			s.mu.Unlock()
			return
		}
		if attempt >= int(t.MaxRetries) {
			s.endTask(t, now, runpb.Condition_NON_ZERO_EXIT_CODE, result.Status.Message)
			s.saveTaskLocked(n, execution, t)
			s.mu.Unlock()
			return
		}
		t.Retried++
		s.mu.Unlock()
	}
}

// attemptTask runs one attempt of a task's container.
func (s *Service) attemptTask(ctx context.Context, n jobName, execution string, t *runpb.Task, volumes []*runpb.Volume, attempt, count int, log io.Writer) (code int, timedOut bool, err error) {
	if s.opts.Runtime == nil {
		return 0, false, fmt.Errorf("gcp-local can't run Cloud Run jobs: no container runtime is set up")
	}
	execID := execution[strings.LastIndex(execution, "/")+1:]
	fmt.Fprintf(log, "--- attempt %d ---\n", attempt+1)
	attemptCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	expired := make(chan struct{})
	go func() {
		select {
		case <-s.after(t.GetTimeout().AsDuration()):
			close(expired)
			cancel()
		case <-attemptCtx.Done():
		}
	}()
	name := "gcp-local-job-" + s.stateKey + "-" + n.Project + "-" + execID + "-" + strconv.Itoa(int(t.Index))
	labels := s.containerLabels()
	labels["gcp-local.execution"] = execution
	group := containerGroup{
		containers: t.Containers, volumes: volumes, foreground: 0,
		spec: func(ctx context.Context, i int) (containers.Container, error) {
			c := t.Containers[i]
			env, err := s.containerEnv(ctx, n.Project, c)
			if err != nil {
				return containers.Container{}, err
			}
			for k, v := range taskEnv(n.ID, execID, int(t.Index), attempt, count) {
				env[k] = v
			}
			ctr := containers.Container{Image: s.localImage(c.Image), Command: c.Command, Args: c.Args, Env: env}
			if s.opts.Logs != nil {
				// As Cloud Run logs a task: about its job, labelled with the
				// execution, task and attempt.
				src := logging.Source{Project: n.Project,
					Resource: &monitoredres.MonitoredResource{Type: "cloud_run_job", Labels: map[string]string{"project_id": n.Project, "job_name": n.ID, "location": n.Location}},
					Labels: map[string]string{"run.googleapis.com/execution_name": execID, "run.googleapis.com/task_index": strconv.Itoa(int(t.Index)),
						"run.googleapis.com/task_attempt": strconv.Itoa(attempt)}}
				ctr.Stdout = logging.OutputWriter(s.opts.Logs, s.opts.Now, src, "stdout")
				ctr.Stderr = logging.OutputWriter(s.opts.Logs, s.opts.Now, src, "stderr")
			}
			return ctr, nil
		},
		run: func(ctx context.Context, ctr containers.Container) error {
			var err error
			code, err = s.opts.Runtime.Run(ctx, ctr, log)
			return err
		},
	}
	_, stop, err := s.startGroup(attemptCtx, serviceName(n), name, labels, group)
	if stop != nil {
		stop(context.WithoutCancel(ctx))
	}
	select {
	case <-expired:
		return code, true, nil
	default:
	}
	if ctx.Err() != nil {
		return code, false, nil
	}
	return code, false, err
}

func (s *Service) after(d time.Duration) <-chan time.Time {
	if s.opts.After != nil {
		return s.opts.After(d)
	}
	return time.After(d)
}

// cappedWriter keeps the first left bytes of what's written.
type cappedWriter struct {
	w    io.Writer
	left int
}

func (c *cappedWriter) Write(p []byte) (int, error) {
	if c.left > 0 {
		n := min(len(p), c.left)
		c.w.Write(p[:n])
		c.left -= n
	}
	return len(p), nil
}

func (s *Service) jobLogDir(n jobName) string {
	return filepath.Join(gcplocal.ProjectDir(s.stateDir, n.Project), "run", "jobs", n.Location, n.ID)
}

func (s *Service) taskLogPath(n jobName, execution string, index int) string {
	return filepath.Join(s.jobLogDir(n), execution[strings.LastIndex(execution, "/")+1:], "task"+strconv.Itoa(index)+".log")
}

// TaskLog is what a task's latest run printed.
func (s *Service) TaskLog(task string) (string, error) {
	execution, _, ok := strings.Cut(task, "/tasks/")
	n, _, err := parseExecutionName(execution)
	if !ok || err != nil {
		return "", status.Errorf(codes.InvalidArgument, "Invalid task name %q.", task)
	}
	idx := task[strings.LastIndex(task, "-task")+len("-task"):]
	i, err := strconv.Atoi(idx)
	if err != nil {
		return "", status.Errorf(codes.InvalidArgument, "Invalid task name %q.", task)
	}
	data, err := os.ReadFile(s.taskLogPath(n, execution, i))
	if os.IsNotExist(err) {
		return "", nil
	}
	return string(data), err
}

// ---- Executions API ----

func (s *Service) GetExecution(_ context.Context, r *runpb.GetExecutionRequest) (*runpb.Execution, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, e, err := s.executionLocked(r.GetName())
	return e, err
}

func (s *Service) ListExecutions(_ context.Context, r *runpb.ListExecutionsRequest) (*runpb.ListExecutionsResponse, error) {
	parent := r.GetParent()
	n, err := parseJobName(parent)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT spec FROM run_executions WHERE job = ?`, n.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &runpb.ListExecutionsResponse{}
	for rows.Next() {
		var spec string
		rows.Scan(&spec)
		e := &runpb.Execution{}
		if err := protojson.Unmarshal([]byte(spec), e); err != nil {
			return nil, err
		}
		out.Executions = append(out.Executions, e)
	}
	// Newest first.
	sort.Slice(out.Executions, func(i, k int) bool {
		return out.Executions[i].CreateTime.AsTime().After(out.Executions[k].CreateTime.AsTime())
	})
	return out, nil
}

// stopExecution cancels a running execution and waits until it has
// stopped. Callers hold s.mu; it's released while waiting.
func (s *Service) stopExecutionLocked(name string) {
	run, ok := s.executions[name]
	if !ok {
		return
	}
	run.cancel()
	s.mu.Unlock()
	<-run.done
	s.mu.Lock()
}

func (s *Service) CancelExecution(_ context.Context, r *runpb.CancelExecutionRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, e, err := s.executionLocked(r.GetName())
	if err != nil {
		return nil, err
	}
	if e.CompletionTime != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "Execution %s has already finished.", e.Name[strings.LastIndex(e.Name, "/")+1:])
	}
	if r.GetValidateOnly() {
		md, _ := anypb.New(e)
		return &longrunningpb.Operation{Name: e.Name + "/operations/cancel", Done: true, Result: &longrunningpb.Operation_Response{Response: md}}, nil
	}
	s.stopExecutionLocked(e.Name)
	db, e, err = s.executionLocked(r.GetName())
	if err != nil {
		return nil, err
	}
	n, _, _ := parseExecutionName(e.Name)
	op, err := s.jobOpLocked(db, "projects/"+n.Project+"/locations/"+n.Location, e)
	if err != nil {
		return nil, err
	}
	if err := s.FinishLocked(db, op, e, nil); err != nil {
		return nil, err
	}
	return op, nil
}

func (s *Service) DeleteExecution(_ context.Context, r *runpb.DeleteExecutionRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, e, err := s.executionLocked(r.GetName())
	if err != nil {
		return nil, err
	}
	if r.GetValidateOnly() {
		md, _ := anypb.New(e)
		return &longrunningpb.Operation{Name: e.Name + "/operations/delete", Done: true, Result: &longrunningpb.Operation_Response{Response: md}}, nil
	}
	s.stopExecutionLocked(e.Name)
	n, id, _ := parseExecutionName(e.Name)
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	db.Exec(`DELETE FROM run_tasks WHERE execution = ?`, e.Name)
	db.Exec(`DELETE FROM run_executions WHERE name = ?`, e.Name)
	os.RemoveAll(filepath.Join(s.jobLogDir(n), id))
	op, err := s.jobOpLocked(db, "projects/"+n.Project+"/locations/"+n.Location, e)
	if err != nil {
		return nil, err
	}
	if err := s.FinishLocked(db, op, e, nil); err != nil {
		return nil, err
	}
	return op, nil
}

// ---- Tasks API ----

func (s *Service) GetTask(_ context.Context, r *runpb.GetTaskRequest) (*runpb.Task, error) {
	execution, _, ok := strings.Cut(r.GetName(), "/tasks/")
	if !ok {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid task name %q: use EXECUTION_NAME/tasks/TASK_ID.", r.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, _, err := s.executionLocked(execution)
	if err != nil {
		return nil, err
	}
	t := &runpb.Task{}
	found, err := loadSpec(db, "run_tasks", r.GetName(), t)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, status.Errorf(codes.NotFound, "Task %s doesn't exist.", r.GetName()[strings.LastIndex(r.GetName(), "/")+1:])
	}
	return t, nil
}

func (s *Service) ListTasks(_ context.Context, r *runpb.ListTasksRequest) (*runpb.ListTasksResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, _, err := s.executionLocked(r.GetParent())
	if err != nil {
		return nil, err
	}
	tasks, err := tasksLocked(db, r.GetParent())
	if err != nil {
		return nil, err
	}
	return &runpb.ListTasksResponse{Tasks: tasks}, nil
}

// ---- Recovery ----

// recoverJobsLocked fails what gcp-local stopped in the middle of: jobs
// still pulling their image, and executions still running.
func (s *Service) recoverJobsLocked(db *sql.DB) error {
	now := s.opts.Now()
	rows, err := db.Query(`SELECT spec FROM run_jobs`)
	if err != nil {
		return err
	}
	var jobs []*runpb.Job
	for rows.Next() {
		var spec string
		rows.Scan(&spec)
		j := &runpb.Job{}
		if protojson.Unmarshal([]byte(spec), j) == nil {
			jobs = append(jobs, j)
		}
	}
	rows.Close()
	for _, j := range jobs {
		if j.Reconciling {
			j.Reconciling, j.ObservedGeneration = false, j.Generation
			j.TerminalCondition = &runpb.Condition{Type: "Ready", State: runpb.Condition_CONDITION_FAILED, Message: "gcp-local stopped before the job was ready. Update it again.", LastTransitionTime: timestamppb.New(now)}
			saveSpec(db, "run_jobs", j.Name, "", "", j)
		}
	}
	rows, err = db.Query(`SELECT spec FROM run_executions`)
	if err != nil {
		return err
	}
	var open []*runpb.Execution
	for rows.Next() {
		var spec string
		rows.Scan(&spec)
		e := &runpb.Execution{}
		if protojson.Unmarshal([]byte(spec), e) == nil && e.CompletionTime == nil {
			open = append(open, e)
		}
	}
	rows.Close()
	for _, e := range open {
		tasks, err := tasksLocked(db, e.Name)
		if err != nil {
			return err
		}
		for _, t := range tasks {
			if o := outcomeOf(t); o == taskPending || o == taskRunning {
				s.endTask(t, now, runpb.Condition_EXECUTION_REASON_UNDEFINED, jobStoppedMessage)
				saveSpec(db, "run_tasks", t.Name, "execution", e.Name, t)
			}
		}
		tally(e, tasks, now)
		n, _, _ := parseExecutionName(e.Name)
		saveSpec(db, "run_executions", e.Name, "job", n.String(), e)
		s.updateLatestLocked(db, n, e)
	}
	return nil
}
