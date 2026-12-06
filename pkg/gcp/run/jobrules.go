package run

// The rules for Cloud Run jobs, as pure functions: names, defaults,
// overrides, each task's environment, and an execution's status from its
// tasks'.

import (
	"crypto/rand"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/genproto/googleapis/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	defaultTaskTimeout = 10 * time.Minute
	maxTaskTimeout     = 168 * time.Hour
	defaultMaxRetries  = 3
	maxTaskCount       = 10000
)

// jobName is projects/{project}/locations/{location}/jobs/{id}.
type jobName struct{ Project, Location, ID string }

func (n jobName) String() string {
	return "projects/" + n.Project + "/locations/" + n.Location + "/jobs/" + n.ID
}

func parseJobName(name string) (jobName, error) {
	p := strings.Split(name, "/")
	if len(p) < 6 || p[4] != "jobs" {
		return jobName{}, status.Errorf(codes.InvalidArgument, "Invalid job name %q: use projects/PROJECT_ID/locations/REGION/jobs/JOB_ID.", name)
	}
	project, location, err := parseParent(strings.Join(p[:4], "/"))
	if err != nil {
		return jobName{}, err
	}
	if !serviceIDPattern.MatchString(p[5]) {
		return jobName{}, status.Errorf(codes.InvalidArgument, "Invalid job ID %q: use up to 49 lowercase letters, digits and hyphens, starting with a letter and not ending with a hyphen.", p[5])
	}
	return jobName{project, location, p[5]}, nil
}

// parseExecutionName splits JOB/executions/ID.
func parseExecutionName(name string) (jobName, string, error) {
	job, id, ok := strings.Cut(name, "/executions/")
	if !ok || id == "" || strings.Contains(id, "/") {
		return jobName{}, "", status.Errorf(codes.InvalidArgument, "Invalid execution name %q: use JOB_NAME/executions/EXECUTION_ID.", name)
	}
	n, err := parseJobName(job)
	return n, id, err
}

// executionID names a job's execution: hello-x7k2q.
func executionID(job string) string {
	const letters = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 5)
	rand.Read(b)
	for i := range b {
		b[i] = letters[int(b[i])%len(letters)]
	}
	return job + "-" + string(b)
}

// taskName names an execution's task by index.
func taskName(execution string, index int) string {
	return execution + "/tasks/" + execution[strings.LastIndex(execution, "/")+1:] + "-task" + strconv.Itoa(index)
}

// validateJob checks what gcp-local can run: one container from an image,
// configured with environment variables and a command.
func validateJob(j *runpb.Job) error {
	t := j.GetTemplate().GetTemplate()
	if t == nil || len(t.Containers) == 0 {
		return status.Error(codes.InvalidArgument, "The job needs template.template with a container.")
	}
	if len(t.Containers) > 1 {
		return status.Error(codes.Unimplemented, "gcp-local runs one container per task; sidecars aren't emulated.")
	}
	for _, vol := range t.Volumes {
		if vol.GetCloudSqlInstance() == nil {
			return status.Errorf(codes.Unimplemented, "gcp-local mounts Cloud SQL volumes only for jobs; volume %q is another kind.", vol.Name)
		}
	}
	if len(t.Containers[0].VolumeMounts) > 1 {
		return status.Error(codes.Unimplemented, "gcp-local mounts Cloud SQL sockets at one path per job container.")
	}
	if err := checkVolumes(t.Volumes, t.Containers[0].VolumeMounts); err != nil {
		return err
	}
	c := t.Containers[0]
	if c.Image == "" {
		return status.Error(codes.InvalidArgument, "The container needs an image.")
	}
	for _, e := range c.Env {
		if !envNamePattern.MatchString(e.Name) {
			return status.Errorf(codes.InvalidArgument, "Invalid environment variable name %q.", e.Name)
		}
		if src := e.GetValueSource(); src != nil && src.GetSecretKeyRef().GetSecret() == "" {
			return status.Errorf(codes.InvalidArgument, "Environment variable %s needs value_source.secret_key_ref.secret.", e.Name)
		}
	}
	et := j.Template
	if et.TaskCount < 0 || et.TaskCount > maxTaskCount {
		return status.Errorf(codes.InvalidArgument, "task_count is %d: use 1 to %d.", et.TaskCount, maxTaskCount)
	}
	if et.Parallelism < 0 {
		return status.Errorf(codes.InvalidArgument, "parallelism is %d: use 0 (as many as possible) or more.", et.Parallelism)
	}
	if r, ok := t.Retries.(*runpb.TaskTemplate_MaxRetries); ok && (r.MaxRetries < 0 || r.MaxRetries > 10) {
		return status.Errorf(codes.InvalidArgument, "max_retries is %d: use 0 to 10.", r.MaxRetries)
	}
	if d := t.GetTimeout().AsDuration(); t.Timeout != nil && (d <= 0 || d > maxTaskTimeout) {
		return status.Errorf(codes.InvalidArgument, "timeout is %s: use up to 168h.", d)
	}
	return nil
}

// fillJobDefaults sets what Cloud Run fills in on a new generation of a
// job. The job is reconciling until its image is pulled.
func fillJobDefaults(j *runpb.Job, n jobName, generation int64, now time.Time) {
	ts := timestamppb.New(now)
	j.Name = n.String()
	j.Generation = generation
	if j.Uid == "" {
		j.Uid = randomUUID()
	}
	if j.CreateTime == nil {
		j.CreateTime = ts
		j.Creator = "gcp-local"
	}
	j.UpdateTime = ts
	j.LastModifier = "gcp-local"
	if j.LaunchStage == api.LaunchStage_LAUNCH_STAGE_UNSPECIFIED {
		j.LaunchStage = api.LaunchStage_GA
	}
	et := j.Template
	if et.TaskCount == 0 {
		et.TaskCount = 1
	}
	t := et.Template
	if t.Retries == nil {
		t.Retries = &runpb.TaskTemplate_MaxRetries{MaxRetries: defaultMaxRetries}
	}
	if t.Timeout == nil {
		t.Timeout = durationpb.New(defaultTaskTimeout)
	}
	if t.ServiceAccount == "" {
		t.ServiceAccount = computeServiceAccount(n.Project)
	}
	c := t.Containers[0]
	if c.Resources == nil {
		c.Resources = &runpb.ResourceRequirements{}
	}
	if len(c.Resources.Limits) == 0 {
		c.Resources.Limits = map[string]string{"cpu": "1000m", "memory": "512Mi"}
	}
	j.Reconciling = true
	j.TerminalCondition = &runpb.Condition{Type: "Ready", State: runpb.Condition_CONDITION_PENDING, LastTransitionTime: ts}
	j.Etag = `"` + strconv.FormatInt(now.UnixNano(), 36) + `"`
}

// applyOverrides returns an execution's task template and count: the job's,
// with a run's overrides.
func applyOverrides(j *runpb.Job, o *runpb.RunJobRequest_Overrides) (*runpb.TaskTemplate, int32, error) {
	t := proto.Clone(j.GetTemplate().GetTemplate()).(*runpb.TaskTemplate)
	count := j.GetTemplate().GetTaskCount()
	if o == nil {
		return t, count, nil
	}
	if o.TaskCount < 0 || o.TaskCount > maxTaskCount {
		return nil, 0, status.Errorf(codes.InvalidArgument, "task_count is %d: use 1 to %d.", o.TaskCount, maxTaskCount)
	}
	if o.TaskCount > 0 {
		count = o.TaskCount
	}
	if o.Timeout != nil {
		if d := o.Timeout.AsDuration(); d <= 0 || d > maxTaskTimeout {
			return nil, 0, status.Errorf(codes.InvalidArgument, "timeout is %s: use up to 168h.", d)
		}
		t.Timeout = o.Timeout
	}
	for _, co := range o.ContainerOverrides {
		if co.Name != "" && co.Name != t.Containers[0].Name {
			return nil, 0, status.Errorf(codes.InvalidArgument, "The job has no container named %q.", co.Name)
		}
		c := t.Containers[0]
		if co.ClearArgs {
			c.Args = nil
		}
		if len(co.Args) > 0 {
			c.Args = co.Args
		}
		for _, e := range co.Env {
			replaced := false
			for i, cur := range c.Env {
				if cur.Name == e.Name {
					c.Env[i], replaced = e, true
				}
			}
			if !replaced {
				c.Env = append(c.Env, e)
			}
		}
	}
	return t, count, nil
}

// taskEnv is what Cloud Run tells a task about itself.
func taskEnv(job, execution string, index, attempt, count int) map[string]string {
	return map[string]string{
		"CLOUD_RUN_JOB":          job,
		"CLOUD_RUN_EXECUTION":    execution,
		"CLOUD_RUN_TASK_INDEX":   strconv.Itoa(index),
		"CLOUD_RUN_TASK_ATTEMPT": strconv.Itoa(attempt),
		"CLOUD_RUN_TASK_COUNT":   strconv.Itoa(count),
	}
}

// taskOutcome is how a task ended, or that it hasn't.
type taskOutcome int

const (
	taskPending taskOutcome = iota
	taskRunning
	taskSucceeded
	taskFailed
	taskCancelled
)

// outcomeOf reads a task's outcome from its conditions.
func outcomeOf(t *runpb.Task) taskOutcome {
	for _, c := range t.Conditions {
		if c.Type != "Completed" {
			continue
		}
		switch c.State {
		case runpb.Condition_CONDITION_SUCCEEDED:
			return taskSucceeded
		case runpb.Condition_CONDITION_FAILED:
			if c.GetExecutionReason() == runpb.Condition_CANCELLED {
				return taskCancelled
			}
			return taskFailed
		case runpb.Condition_CONDITION_RECONCILING:
			return taskRunning
		}
	}
	return taskPending
}

// tally fills an execution's counts and conditions from its tasks, and
// reports whether it has finished.
func tally(e *runpb.Execution, tasks []*runpb.Task, now time.Time) bool {
	e.RunningCount, e.SucceededCount, e.FailedCount, e.CancelledCount, e.RetriedCount = 0, 0, 0, 0, 0
	for _, t := range tasks {
		e.RetriedCount += t.Retried
		switch outcomeOf(t) {
		case taskRunning:
			e.RunningCount++
		case taskSucceeded:
			e.SucceededCount++
		case taskFailed:
			e.FailedCount++
		case taskCancelled:
			e.CancelledCount++
		}
	}
	done := int(e.SucceededCount+e.FailedCount+e.CancelledCount) == len(tasks)
	ts := timestamppb.New(now)
	completed := &runpb.Condition{Type: "Completed", LastTransitionTime: ts}
	switch {
	case !done:
		completed.State = runpb.Condition_CONDITION_PENDING
		completed.Message = strconv.Itoa(int(e.SucceededCount)) + " of " + strconv.Itoa(len(tasks)) + " tasks done."
	case e.CancelledCount > 0:
		completed.State = runpb.Condition_CONDITION_FAILED
		completed.Reasons = &runpb.Condition_ExecutionReason_{ExecutionReason: runpb.Condition_CANCELLED}
		completed.Message = "The execution was cancelled."
	case e.FailedCount > 0:
		completed.State = runpb.Condition_CONDITION_FAILED
		completed.Reasons = &runpb.Condition_ExecutionReason_{ExecutionReason: runpb.Condition_NON_ZERO_EXIT_CODE}
		completed.Message = strconv.Itoa(int(e.FailedCount)) + " of " + strconv.Itoa(len(tasks)) + " tasks failed."
	default:
		completed.State = runpb.Condition_CONDITION_SUCCEEDED
		completed.Message = "Execution completed successfully."
	}
	e.Conditions = []*runpb.Condition{completed}
	e.Reconciling = !done
	if done && e.CompletionTime == nil {
		e.CompletionTime = ts
	}
	return done
}

// completionStatus is how a job reports its latest execution.
func completionStatus(e *runpb.Execution) runpb.ExecutionReference_CompletionStatus {
	if e.CompletionTime == nil {
		if e.StartTime == nil {
			return runpb.ExecutionReference_EXECUTION_PENDING
		}
		return runpb.ExecutionReference_EXECUTION_RUNNING
	}
	switch {
	case e.CancelledCount > 0:
		return runpb.ExecutionReference_EXECUTION_CANCELLED
	case e.FailedCount > 0:
		return runpb.ExecutionReference_EXECUTION_FAILED
	}
	return runpb.ExecutionReference_EXECUTION_SUCCEEDED
}
