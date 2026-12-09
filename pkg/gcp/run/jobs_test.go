package run

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"

	"cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/6cclab/stackyard/pkg/containers"
)

func (e *env) createJob(id string, j *runpb.Job) *runpb.Job {
	e.t.Helper()
	op, err := e.jobs.CreateJob(context.Background(), &runpb.CreateJobRequest{Parent: parent, JobId: id, Job: j})
	if err != nil {
		e.t.Fatal(err)
	}
	if res := e.wait(op.Name()); res.GetError() != nil {
		e.t.Fatalf("create job %s: %v", id, res.GetError())
	}
	got, err := op.Wait(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

// runJob starts an execution and returns its operation's name and the
// execution's name.
func (e *env) runJob(name string, o *runpb.RunJobRequest_Overrides) (string, string) {
	e.t.Helper()
	op, err := e.jobs.RunJob(context.Background(), &runpb.RunJobRequest{Name: name, Overrides: o})
	if err != nil {
		e.t.Fatal(err)
	}
	md, err := op.Metadata()
	if err != nil {
		e.t.Fatal(err)
	}
	return op.Name(), md.Name
}

func (e *env) execution(name string) *runpb.Execution {
	e.t.Helper()
	got, err := e.execs.GetExecution(context.Background(), &runpb.GetExecutionRequest{Name: name})
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

func (e *env) tasksOf(execution string) []*runpb.Task {
	e.t.Helper()
	var out []*runpb.Task
	it := e.tasks.ListTasks(context.Background(), &runpb.ListTasksRequest{Parent: execution})
	for {
		t, err := it.Next()
		if err != nil {
			break
		}
		out = append(out, t)
	}
	return out
}

// gate holds task containers until released, and tells when each starts.
type gate struct {
	started chan containers.Container
	release chan struct{}
	exit    func(c containers.Container) int
}

func newGate() *gate {
	return &gate{started: make(chan containers.Container, 100), release: make(chan struct{})}
}

func (g *gate) run(ctx context.Context, c containers.Container, log io.Writer) (int, error) {
	g.started <- c
	select {
	case <-g.release:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	fmt.Fprintf(log, "task %s attempt %s\n", c.Env["CLOUD_RUN_TASK_INDEX"], c.Env["CLOUD_RUN_TASK_ATTEMPT"])
	if g.exit != nil {
		return g.exit(c), nil
	}
	return 0, nil
}

func (g *gate) next(t *testing.T) containers.Container {
	t.Helper()
	select {
	case c := <-g.started:
		return c
	case <-time.After(30 * time.Second): // backstop
		t.Fatal("no task started")
		return containers.Container{}
	}
}

func TestJobExecution(t *testing.T) {
	e := newEnv(t)
	g := newGate()
	e.rt.RunFunc = g.run
	j := jobOf("europe-west1-docker.pkg.dev/my-project/docker/worker:1")
	j.Template.TaskCount, j.Template.Parallelism = 3, 2
	job := e.createJob("reindex", j)
	if job.TerminalCondition.GetState() != runpb.Condition_CONDITION_SUCCEEDED || job.Reconciling || job.Template.Template.GetMaxRetries() != 3 {
		t.Fatalf("job: %v", job)
	}

	opName, execName := e.runJob(job.Name, nil)
	// Two tasks run at once; the third waits for a slot.
	first, second := g.next(t), g.next(t)
	e.rt.Mu.Lock()
	ran := len(e.rt.Ran)
	e.rt.Mu.Unlock()
	if ran != 2 {
		t.Errorf("with parallelism 2, %d tasks started", ran)
	}
	if ex := e.execution(execName); ex.RunningCount != 2 || ex.CompletionTime != nil || !ex.Reconciling || ex.TaskCount != 3 {
		t.Errorf("while running: %v", ex)
	}
	if first.Image != "localhost:9012/my-project/docker/worker:1" || first.Env["CLOUD_RUN_JOB"] != "reindex" || first.Env["CLOUD_RUN_TASK_COUNT"] != "3" ||
		first.Env["MODE"] != "full" || first.Env["PUBSUB_EMULATOR_HOST"] != "host.docker.internal:9002" || strings.Join(first.Args, " ") != "--all" {
		t.Errorf("container: %+v", first)
	}
	indexes := map[string]bool{first.Env["CLOUD_RUN_TASK_INDEX"]: true, second.Env["CLOUD_RUN_TASK_INDEX"]: true}
	close(g.release)
	indexes[g.next(t).Env["CLOUD_RUN_TASK_INDEX"]] = true
	if len(indexes) != 3 {
		t.Errorf("task indexes: %v", indexes)
	}

	if res := e.wait(opName); res.GetError() != nil {
		t.Fatalf("execution failed: %v", res.GetError())
	}
	ex := e.execution(execName)
	if ex.SucceededCount != 3 || ex.CompletionTime == nil || ex.Reconciling || ex.Conditions[0].State != runpb.Condition_CONDITION_SUCCEEDED || ex.StartTime == nil {
		t.Errorf("finished: %v", ex)
	}
	tasks := e.tasksOf(execName)
	if len(tasks) != 3 || tasks[0].Index != 0 || tasks[2].Name != execName+"/tasks/"+ex.Name[strings.LastIndex(ex.Name, "/")+1:]+"-task2" ||
		tasks[1].LastAttemptResult.GetExitCode() != 0 || tasks[1].CompletionTime == nil {
		t.Errorf("tasks: %v", tasks)
	}
	if log, _ := e.svc.TaskLog(tasks[1].Name); !strings.Contains(log, "task 1 attempt 0") {
		t.Errorf("task log: %q", log)
	}
	got, _ := e.jobs.GetJob(context.Background(), &runpb.GetJobRequest{Name: job.Name})
	if got.ExecutionCount != 1 || got.LatestCreatedExecution.GetName() != execName ||
		got.LatestCreatedExecution.CompletionStatus != runpb.ExecutionReference_EXECUTION_SUCCEEDED {
		t.Errorf("job after the run: %v", got)
	}

	// Overrides change one execution, not the job.
	_, exec2 := e.runJob(job.Name, &runpb.RunJobRequest_Overrides{TaskCount: 1,
		ContainerOverrides: []*runpb.RunJobRequest_Overrides_ContainerOverride{{Args: []string{"--only", "eu"}}}})
	c := g.next(t)
	if strings.Join(c.Args, " ") != "--only eu" || c.Env["CLOUD_RUN_TASK_COUNT"] != "1" {
		t.Errorf("overridden container: %+v", c)
	}
	if ex := e.execution(exec2); ex.TaskCount != 1 {
		t.Errorf("overridden execution: %d tasks", ex.TaskCount)
	}
}

// What a task prints is logged about its job, labelled with the
// execution, task and attempt, as Cloud Run logs it.
func TestJobLogs(t *testing.T) {
	e := newEnv(t)
	e.rt.RunFunc = func(_ context.Context, c containers.Container, log io.Writer) (int, error) {
		fmt.Fprintf(log, "task %s says hi\n", c.Env["CLOUD_RUN_TASK_INDEX"])
		if c.Env["CLOUD_RUN_TASK_INDEX"] == "0" && c.Env["CLOUD_RUN_TASK_ATTEMPT"] == "0" {
			return 1, nil // task 0 fails once
		}
		return 0, nil
	}
	j := jobOf("example.com/worker:1")
	j.Template.TaskCount = 2
	job := e.createJob("reindex", j)
	opName, execName := e.runJob(job.Name, nil)
	e.wait(opName)
	execID := execName[strings.LastIndex(execName, "/")+1:]
	second := e.logs.waitFor(t, "stdout", func(x *loggingpb.LogEntry) bool { return x.GetTextPayload() == "task 1 says hi" })
	if second.Resource.Type != "cloud_run_job" || second.Resource.Labels["job_name"] != "reindex" || second.Resource.Labels["location"] != "europe-west1" ||
		second.Labels["run.googleapis.com/execution_name"] != execID || second.Labels["run.googleapis.com/task_index"] != "1" ||
		second.Labels["run.googleapis.com/task_attempt"] != "0" {
		t.Errorf("task log entry: %v", second)
	}
	e.logs.waitFor(t, "stdout", func(x *loggingpb.LogEntry) bool {
		return x.GetTextPayload() == "task 0 says hi" && x.Labels["run.googleapis.com/task_attempt"] == "1"
	})
}

func TestJobRetriesAndTimeouts(t *testing.T) {
	e := newEnv(t)
	g := newGate()
	close(g.release)
	// Attempts 0 and 1 fail; attempt 2 succeeds.
	g.exit = func(c containers.Container) int {
		if c.Env["CLOUD_RUN_TASK_ATTEMPT"] != "2" {
			return 1
		}
		return 0
	}
	e.rt.RunFunc = g.run
	job := e.createJob("flaky", jobOf("worker:1"))
	op, exec := e.runJob(job.Name, nil)
	if res := e.wait(op); res.GetError() != nil {
		t.Fatalf("flaky job: %v", res.GetError())
	}
	if ex := e.execution(exec); ex.SucceededCount != 1 || ex.RetriedCount != 2 {
		t.Errorf("retried execution: %v", ex)
	}
	if tasks := e.tasksOf(exec); tasks[0].Retried != 2 {
		t.Errorf("task retries: %d", tasks[0].Retried)
	}

	// Out of retries, the execution fails with the exit code.
	g.exit = func(containers.Container) int { return 7 }
	j := jobOf("worker:1")
	j.Template.Template.Retries = &runpb.TaskTemplate_MaxRetries{MaxRetries: 1}
	failing := e.createJob("failing", j)
	op, exec = e.runJob(failing.Name, nil)
	if res := e.wait(op); res.GetError() == nil || !strings.Contains(res.GetError().Message, "1 of 1 tasks failed") {
		t.Errorf("failing job: %v", res)
	}
	tasks := e.tasksOf(exec)
	if tasks[0].Retried != 1 || tasks[0].LastAttemptResult.GetExitCode() != 7 || tasks[0].Conditions[0].GetExecutionReason() != runpb.Condition_NON_ZERO_EXIT_CODE {
		t.Errorf("failed task: %v", tasks[0])
	}
	got, _ := e.jobs.GetJob(context.Background(), &runpb.GetJobRequest{Name: failing.Name})
	if got.LatestCreatedExecution.CompletionStatus != runpb.ExecutionReference_EXECUTION_FAILED {
		t.Errorf("job status: %v", got.LatestCreatedExecution)
	}

	// A task that outlives its timeout is stopped and fails.
	slow := newGate()
	e.rt.RunFunc = slow.run
	j = jobOf("worker:1")
	j.Template.Template.Retries = &runpb.TaskTemplate_MaxRetries{MaxRetries: 0}
	j.Template.Template.Timeout = durationpb.New(90 * time.Second)
	timed := e.createJob("slow", j)
	op, exec = e.runJob(timed.Name, nil)
	slow.next(t)
	// Earlier attempts started 10-minute timeouts; this one's is 90s.
	for d := <-e.timers.added; d != 90*time.Second; d = <-e.timers.added {
		if d != 10*time.Minute {
			t.Fatalf("timeout: %s", d)
		}
	}
	e.timers.fire()
	if res := e.wait(op); res.GetError() == nil {
		t.Error("a timed-out task succeeded")
	}
	if tasks := e.tasksOf(exec); tasks[0].LastAttemptResult.GetStatus().GetCode() != int32(codes.DeadlineExceeded) {
		t.Errorf("timed-out task: %v", tasks[0].LastAttemptResult)
	}
}

func TestJobCancelDeleteAndRestart(t *testing.T) {
	e := newEnv(t)
	g := newGate()
	e.rt.RunFunc = g.run
	j := jobOf("worker:1")
	j.Template.TaskCount, j.Template.Parallelism = 3, 1
	job := e.createJob("export", j)

	// Cancelling stops the running task; the waiting ones never start.
	op, exec := e.runJob(job.Name, nil)
	g.next(t)
	cop, err := e.execs.CancelExecution(context.Background(), &runpb.CancelExecutionRequest{Name: exec})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cop.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if res := e.wait(op); res.GetError().GetCode() != int32(codes.Canceled) {
		t.Errorf("cancelled run: %v", res)
	}
	ex := e.execution(exec)
	if ex.CancelledCount != 3 || ex.CompletionTime == nil {
		t.Errorf("cancelled execution: %v", ex)
	}
	e.rt.Mu.Lock()
	if len(e.rt.Ran) != 1 {
		t.Errorf("%d tasks started", len(e.rt.Ran))
	}
	e.rt.Mu.Unlock()
	if _, err := e.execs.CancelExecution(context.Background(), &runpb.CancelExecutionRequest{Name: exec}); err == nil {
		t.Error("cancelled a finished execution")
	}

	// IAM on a job, over REST as Terraform calls it.
	body := `{"policy":{"bindings":[{"role":"roles/run.invoker","members":["serviceAccount:cron@my-project.iam.gserviceaccount.com"]}]}}`
	res, err := http.Post(e.srv.URL+"/v2/"+job.Name+":setIamPolicy", "application/json", strings.NewReader(body))
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("set policy: %v %v", res, err)
	}
	res.Body.Close()

	// Deleting a job stops its execution and removes it.
	_, exec2 := e.runJob(job.Name, nil)
	g.next(t)
	dop, err := e.jobs.DeleteJob(context.Background(), &runpb.DeleteJobRequest{Name: job.Name})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dop.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.execs.GetExecution(context.Background(), &runpb.GetExecutionRequest{Name: exec2}); err == nil {
		t.Error("an execution of a deleted job remains")
	}

	// gcp-local stopping in the middle of an execution fails its tasks.
	job = e.createJob("export", j)
	op, exec = e.runJob(job.Name, nil)
	g.next(t)
	e.svc.Close()
	reopened, err := Open(e.svc.stateDir, Options{BaseURL: "http://localhost:9006", Runtime: e.rt, After: e.timers.after})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got, err := reopened.GetExecution(context.Background(), &runpb.GetExecutionRequest{Name: exec})
	if err != nil || got.CompletionTime == nil || got.FailedCount != 3 || !strings.Contains(got.Conditions[0].Message, "3 of 3 tasks failed") {
		t.Errorf("after a restart: %v %v", got, err)
	}
	tasks, _ := reopened.ListTasks(context.Background(), &runpb.ListTasksRequest{Parent: exec})
	if tasks.Tasks[0].Conditions[0].Message != jobStoppedMessage {
		t.Errorf("stopped task: %v", tasks.Tasks[0].Conditions[0])
	}
}

// A start token on the job runs it when the job is created, and again only
// when the token changes.
func TestJobExecutionToken(t *testing.T) {
	e := newEnv(t)
	j := jobOf("worker:1")
	j.CreateExecution = &runpb.Job_StartExecutionToken{StartExecutionToken: "t1"}
	job := e.createJob("migrate", j)
	if job.ExecutionCount != 1 || job.LatestCreatedExecution == nil {
		t.Fatalf("created with a token: %v", job)
	}
	update := func(token string) *runpb.Job {
		job.Labels = map[string]string{"rev": token}
		job.CreateExecution = &runpb.Job_StartExecutionToken{StartExecutionToken: token}
		op, err := e.jobs.UpdateJob(context.Background(), &runpb.UpdateJobRequest{Job: job})
		if err != nil {
			t.Fatal(err)
		}
		got, err := op.Wait(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := update("t1"); got.ExecutionCount != 1 {
		t.Errorf("same token ran again: %d executions", got.ExecutionCount)
	}
	if got := update("t2"); got.ExecutionCount != 2 {
		t.Errorf("new token: %d executions", got.ExecutionCount)
	}
}

// An execution gcp-local was killed in the middle of (no clean stop) is
// failed when it starts again.
func TestJobRecoverAfterCrash(t *testing.T) {
	e := newEnv(t)
	job := e.createJob("crash", jobOf("worker:1"))
	op, exec := e.runJob(job.Name, nil)
	e.wait(op)
	// Rewrite the finished execution as running, as a crash would leave it.
	e.svc.mu.Lock()
	db, ex, _ := e.svc.executionLocked(exec)
	ex.CompletionTime, ex.Reconciling = nil, true
	saveSpec(db, "run_executions", exec, "job", job.Name, ex)
	tasks, _ := tasksLocked(db, exec)
	tasks[0].Conditions = []*runpb.Condition{{Type: "Completed", State: runpb.Condition_CONDITION_RECONCILING}}
	saveSpec(db, "run_tasks", tasks[0].Name, "execution", exec, tasks[0])
	e.svc.mu.Unlock()
	e.svc.Close()

	reopened, err := Open(e.svc.stateDir, Options{BaseURL: "http://localhost:9006", Runtime: e.rt})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got, _ := reopened.GetExecution(context.Background(), &runpb.GetExecutionRequest{Name: exec})
	if got.CompletionTime == nil || got.FailedCount != 1 {
		t.Errorf("recovered execution: %v", got)
	}
	j, _ := reopened.GetJob(context.Background(), &runpb.GetJobRequest{Name: job.Name})
	if j.LatestCreatedExecution.CompletionStatus != runpb.ExecutionReference_EXECUTION_FAILED {
		t.Errorf("job's latest execution: %v", j.LatestCreatedExecution)
	}
}

func TestJobImageMissing(t *testing.T) {
	e := newEnv(t)
	e.rt.Missing = map[string]bool{"nope:1": true}
	op, err := e.jobs.CreateJob(context.Background(), &runpb.CreateJobRequest{Parent: parent, JobId: "broken", Job: jobOf("nope:1")})
	if err != nil {
		t.Fatal(err)
	}
	if res := e.wait(op.Name()); res.GetError() == nil {
		t.Fatal("a job with a missing image was created")
	}
	if _, err := e.jobs.RunJob(context.Background(), &runpb.RunJobRequest{Name: parent + "/jobs/broken"}); err == nil || !strings.Contains(err.Error(), "isn't ready") {
		t.Errorf("run a broken job: %v", err)
	}
}

// A service's container and a job's tasks get the Cloud SQL socket volume at
// the path they mount it; containers without a mount get none.
func TestCloudSQLVolume(t *testing.T) {
	e := newEnv(t)
	want := map[string]string{containers.CloudSQLVolume(e.svc.stateKey): "/sockets"}
	mount := func(t *runpb.RevisionTemplate) {
		t.Volumes = []*runpb.Volume{sqlVolume("cloudsql", "my-project:europe-west1:orders-db")}
		t.Containers[0].VolumeMounts = []*runpb.VolumeMount{{Name: "cloudsql", MountPath: "/sockets"}}
	}
	s := webService("example.com/web:1")
	mount(s.Template)
	e.create("web", s)
	e.create("plain", webService("example.com/web:1"))
	e.call("GET", "", "/my-project/europe-west1/web/") // services start on their first request
	e.call("GET", "", "/my-project/europe-west1/plain/")

	j := jobOf("example.com/worker:1")
	j.Template.Template.Volumes = []*runpb.Volume{sqlVolume("cloudsql", "my-project:europe-west1:orders-db")}
	j.Template.Template.Containers[0].VolumeMounts = []*runpb.VolumeMount{{Name: "cloudsql", MountPath: "/sockets"}}
	job := e.createJob("migrate", j)
	op, _ := e.runJob(job.Name, nil)
	e.wait(op)

	e.rt.Mu.Lock()
	defer e.rt.Mu.Unlock()
	if len(e.rt.Started) != 2 || !maps.Equal(e.rt.Started[0].Mounts, want) || len(e.rt.Started[1].Mounts) != 0 {
		t.Errorf("services' mounts: %v", e.rt.Started)
	}
	if len(e.rt.Ran) != 1 || !maps.Equal(e.rt.Ran[0].Mounts, want) {
		t.Errorf("task's mounts: %v", e.rt.Ran)
	}
}
