package run

import (
	"cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/protobuf/encoding/protojson"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// Summary is a service as the console shows it.
type Summary struct {
	Service *runpb.Service
	Running bool // a container is serving it
}

// Summaries returns a project's services, in name order.
func (s *Service) Summaries(project string) ([]Summary, error) {
	if err := gcplocal.ValidateProjectID(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	svcs, err := s.listLocked(db, "projects/"+project+"/")
	if err != nil {
		return nil, err
	}
	var out []Summary
	for _, svc := range svcs {
		out = append(out, Summary{Service: svc, Running: s.pool.Running(svc.Name)})
	}
	return out, nil
}

// JobSummary describes a job and its latest execution for the console.
type JobSummary struct {
	ID, Location, Image, State, Message string
	Executions                          int32
	// Last is the latest execution: its ID, status and when it started.
	Last        string
	LastStatus  string
	LastStarted time.Time
	Tasks       []TaskSummary
}

// TaskSummary is one task of a job's latest execution.
type TaskSummary struct {
	Name    string
	Index   int32
	Status  string
	Retried int32
}

// JobSummaries lists a project's jobs.
func (s *Service) JobSummaries(project string) ([]JobSummary, error) {
	if err := gcplocal.ValidateProjectID(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT spec FROM run_jobs ORDER BY name`)
	if err != nil {
		return nil, err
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
	var out []JobSummary
	for _, j := range jobs {
		n, _ := parseJobName(j.Name)
		sum := JobSummary{ID: n.ID, Location: n.Location, Image: j.GetTemplate().GetTemplate().GetContainers()[0].GetImage(), Executions: j.ExecutionCount}
		switch {
		case j.Reconciling:
			sum.State = "creating"
		case j.GetTerminalCondition().GetState() == runpb.Condition_CONDITION_FAILED:
			sum.State, sum.Message = "failed", j.TerminalCondition.Message
		default:
			sum.State = "ready"
		}
		if ref := j.GetLatestCreatedExecution(); ref != nil {
			if _, e, err := s.executionLocked(ref.Name); err == nil {
				sum.Last = ref.Name[strings.LastIndex(ref.Name, "/")+1:]
				sum.LastStatus = strings.ToLower(strings.TrimPrefix(completionStatus(e).String(), "EXECUTION_"))
				sum.LastStarted = e.GetCreateTime().AsTime()
				tasks, _ := tasksLocked(db, ref.Name)
				for _, t := range tasks {
					status := map[taskOutcome]string{taskPending: "waiting", taskRunning: "running", taskSucceeded: "succeeded", taskFailed: "failed", taskCancelled: "cancelled"}[outcomeOf(t)]
					sum.Tasks = append(sum.Tasks, TaskSummary{Name: t.Name, Index: t.Index, Status: status, Retried: t.Retried})
				}
			}
		}
		out = append(out, sum)
	}
	return out, nil
}
