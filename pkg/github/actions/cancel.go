package actions

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// cancelTimeout is how long the runner is told it has to cancel a job:
// GitHub's default for jobs.<id>.cancel-timeout-minutes.
const cancelTimeout = 5 * time.Minute

// jobCancellation is the broker message that cancels a job, as the
// listener reads it (Runner.Listener/Runner.cs, JobCancelMessage).
const jobCancellation = "JobCancellation"

var (
	errNoRun    = errors.New("there's no such run")
	errFinished = errors.New("the run has already finished")
)

// Cancel cancels a run, as GitHub's Cancel workflow does. Jobs that haven't
// started never do. A job whose runner hasn't picked it up yet stops at
// once. A running job is cancelled by its runner, which stops its steps and
// still runs the post steps and the steps with if: always(); if it hasn't
// finished after the grace period, its container is stopped.
func (s *Service) Cancel(id int64) (Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.find(id)
	if r == nil {
		return Run{}, fmt.Errorf("%w: %d", errNoRun, id)
	}
	if r.Status == StatusCompleted {
		return Run{}, fmt.Errorf("%w: run %d", errFinished, id)
	}
	if !r.Cancelling {
		r.Cancelling = true
		for _, j := range r.Jobs {
			switch {
			case j.Status == StatusCompleted || j.runnerToken == "":
				// Done already, or waiting for its needs: schedule
				// cancels it.
			case j.Status == StatusQueued:
				// Its runner hasn't acquired it: nothing to clean up.
				s.event(r, Event{Type: "line", Job: j.ID, Text: "The run was cancelled before this job started."})
				s.finishJob(j, ConclusionCancelled)
				j.stop()
			default:
				j := j
				time.AfterFunc(s.cancelGrace, func() {
					s.mu.Lock()
					defer s.mu.Unlock()
					if j.Status != StatusCompleted {
						j.stop()
					}
				})
			}
		}
		s.schedule(r)
		s.notify()
	}
	return s.copyRun(r), nil
}

// cancelMessage is the broker message that tells j's runner to cancel it,
// if it should get one now. s.mu is held.
func (s *Service) cancelMessage(j *Job) (map[string]any, bool) {
	if !j.run.Cancelling || j.Status != StatusInProgress || j.cancelSent {
		return nil, false
	}
	j.cancelSent = true
	// A .NET TimeSpan, as the listener reads it.
	timeout := fmt.Sprintf("%02d:%02d:%02d", int(cancelTimeout.Hours()), int(cancelTimeout.Minutes())%60, int(cancelTimeout.Seconds())%60)
	body, _ := json.Marshal(map[string]any{"jobId": j.guid, "timeout": timeout})
	return map[string]any{"messageId": j.requestID + 1, "messageType": jobCancellation, "body": string(body)}, true
}
