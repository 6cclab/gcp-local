package run

import (
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func jobOf(image string) *runpb.Job {
	return &runpb.Job{Template: &runpb.ExecutionTemplate{Template: &runpb.TaskTemplate{Containers: []*runpb.Container{{
		Name: "worker", Image: image, Args: []string{"--all"},
		Env: []*runpb.EnvVar{{Name: "MODE", Values: &runpb.EnvVar_Value{Value: "full"}}, {Name: "KEEP", Values: &runpb.EnvVar_Value{Value: "1"}}},
	}}}}}
}

func TestJobDefaults(t *testing.T) {
	j := jobOf("app:1")
	if err := validateJob(j); err != nil {
		t.Fatal(err)
	}
	fillJobDefaults(j, jobName{"my-project", "europe-west1", "nightly"}, 1, time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC))
	tt := j.Template.Template
	if j.Template.TaskCount != 1 || tt.GetMaxRetries() != 3 || tt.Timeout.AsDuration() != 10*time.Minute ||
		!strings.HasSuffix(tt.ServiceAccount, "-compute@developer.gserviceaccount.com") || !j.Reconciling || j.Name != "projects/my-project/locations/europe-west1/jobs/nightly" {
		t.Errorf("defaults: %v", j)
	}
	// An explicit 0 retries stays 0.
	j = jobOf("app:1")
	j.Template.Template.Retries = &runpb.TaskTemplate_MaxRetries{MaxRetries: 0}
	fillJobDefaults(j, jobName{"my-project", "europe-west1", "nightly"}, 1, time.Now())
	if j.Template.Template.GetMaxRetries() != 0 {
		t.Errorf("max_retries 0 became %d", j.Template.Template.GetMaxRetries())
	}

	bad := []func(*runpb.Job){
		func(j *runpb.Job) { j.Template.Template.Containers[0].Image = "" },
		func(j *runpb.Job) {
			j.Template.Template.Containers = append(j.Template.Template.Containers, &runpb.Container{Image: "x", DependsOn: []string{"unknown"}})
		},
		func(j *runpb.Job) { j.Template.TaskCount = -1 },
		func(j *runpb.Job) { j.Template.Template.Retries = &runpb.TaskTemplate_MaxRetries{MaxRetries: 11} },
		func(j *runpb.Job) { j.Template.Template.Timeout = durationpb.New(200 * time.Hour) },
		func(j *runpb.Job) { j.Template.Template.Containers[0].Env[0].Name = "1BAD" },
	}
	for i, mutate := range bad {
		j := jobOf("app:1")
		mutate(j)
		if err := validateJob(j); err == nil {
			t.Errorf("case %d accepted", i)
		}
	}
}

func TestApplyOverrides(t *testing.T) {
	j := jobOf("app:1")
	j.Template.TaskCount = 2
	tt, count, err := applyOverrides(j, &runpb.RunJobRequest_Overrides{TaskCount: 5, Timeout: durationpb.New(time.Minute),
		ContainerOverrides: []*runpb.RunJobRequest_Overrides_ContainerOverride{{
			Args: []string{"--only", "eu"},
			Env:  []*runpb.EnvVar{{Name: "MODE", Values: &runpb.EnvVar_Value{Value: "quick"}}, {Name: "NEW", Values: &runpb.EnvVar_Value{Value: "x"}}},
		}}})
	if err != nil {
		t.Fatal(err)
	}
	c := tt.Containers[0]
	env := map[string]string{}
	for _, e := range c.Env {
		env[e.Name] = e.GetValue()
	}
	if count != 5 || tt.Timeout.AsDuration() != time.Minute || strings.Join(c.Args, " ") != "--only eu" ||
		env["MODE"] != "quick" || env["KEEP"] != "1" || env["NEW"] != "x" || len(c.Env) != 3 {
		t.Errorf("overrides: count %d, %v", count, tt)
	}
	if j.Template.Template.Containers[0].Args[0] != "--all" {
		t.Error("the job's own template changed")
	}
	tt, _, _ = applyOverrides(j, &runpb.RunJobRequest_Overrides{ContainerOverrides: []*runpb.RunJobRequest_Overrides_ContainerOverride{{ClearArgs: true}}})
	if len(tt.Containers[0].Args) != 0 {
		t.Errorf("clear_args: %v", tt.Containers[0].Args)
	}
	if _, _, err := applyOverrides(j, &runpb.RunJobRequest_Overrides{ContainerOverrides: []*runpb.RunJobRequest_Overrides_ContainerOverride{{Name: "other"}}}); err == nil {
		t.Error("override of a missing container accepted")
	}
	if _, count, _ := applyOverrides(j, nil); count != 2 {
		t.Errorf("no overrides: count %d", count)
	}
}

func TestTally(t *testing.T) {
	task := func(state runpb.Condition_State, reason runpb.Condition_ExecutionReason, retried int32) *runpb.Task {
		c := &runpb.Condition{Type: "Completed", State: state}
		if reason != 0 {
			c.Reasons = &runpb.Condition_ExecutionReason_{ExecutionReason: reason}
		}
		return &runpb.Task{Conditions: []*runpb.Condition{c}, Retried: retried}
	}
	ok := task(runpb.Condition_CONDITION_SUCCEEDED, 0, 1)
	failed := task(runpb.Condition_CONDITION_FAILED, runpb.Condition_NON_ZERO_EXIT_CODE, 2)
	cancelled := task(runpb.Condition_CONDITION_FAILED, runpb.Condition_CANCELLED, 0)
	runningT := task(runpb.Condition_CONDITION_RECONCILING, 0, 0)
	now := time.Now()
	for _, c := range []struct {
		tasks  []*runpb.Task
		done   bool
		status runpb.ExecutionReference_CompletionStatus
	}{
		{[]*runpb.Task{ok, ok}, true, runpb.ExecutionReference_EXECUTION_SUCCEEDED},
		{[]*runpb.Task{ok, failed}, true, runpb.ExecutionReference_EXECUTION_FAILED},
		{[]*runpb.Task{failed, cancelled}, true, runpb.ExecutionReference_EXECUTION_CANCELLED},
		{[]*runpb.Task{ok, runningT}, false, runpb.ExecutionReference_EXECUTION_RUNNING},
		{[]*runpb.Task{ok, {}}, false, runpb.ExecutionReference_EXECUTION_RUNNING},
	} {
		e := &runpb.Execution{StartTime: nil}
		if !c.done {
			e.StartTime = timestamppb.New(now)
		}
		if done := tally(e, c.tasks, now); done != c.done || completionStatus(e) != c.status || e.Reconciling == c.done {
			t.Errorf("%d tasks: done %v status %s", len(c.tasks), done, completionStatus(e))
		}
	}
	// Cancelled wins over failed in the condition, as Cloud Run reports it.
	e := &runpb.Execution{}
	tally(e, []*runpb.Task{failed, cancelled}, now)
	if e.Conditions[0].GetExecutionReason() != runpb.Condition_CANCELLED {
		t.Errorf("cancelled condition: %v", e.Conditions[0])
	}
	e = &runpb.Execution{}
	tally(e, []*runpb.Task{ok, failed, runningT}, now)
	if e.SucceededCount != 1 || e.FailedCount != 1 || e.RunningCount != 1 || e.RetriedCount != 3 {
		t.Errorf("counts: %v", e)
	}
}

func TestTaskNames(t *testing.T) {
	e := "projects/p1-xyz/locations/europe-west1/jobs/nightly/executions/nightly-ab12c"
	if got := taskName(e, 3); got != e+"/tasks/nightly-ab12c-task3" {
		t.Errorf("task name: %s", got)
	}
	if id := executionID("nightly"); !strings.HasPrefix(id, "nightly-") || len(id) != len("nightly-")+5 {
		t.Errorf("execution ID: %s", id)
	}
	n, id, err := parseExecutionName(e)
	if err != nil || n.ID != "nightly" || id != "nightly-ab12c" {
		t.Errorf("execution name: %v %s %v", n, id, err)
	}
	env := taskEnv("nightly", "nightly-ab12c", 2, 1, 5)
	if env["CLOUD_RUN_TASK_INDEX"] != "2" || env["CLOUD_RUN_TASK_ATTEMPT"] != "1" || env["CLOUD_RUN_TASK_COUNT"] != "5" || env["CLOUD_RUN_EXECUTION"] != "nightly-ab12c" {
		t.Errorf("task env: %v", env)
	}
}
