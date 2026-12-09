package sfn

import (
	"context"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/sfn/asl"
)

func (s *Service) registerActivities() {
	s.registerStored("CreateActivity", s.createActivity)
	s.registerStored("DescribeActivity", s.describeActivity)
	s.registerStored("ListActivities", s.listActivities)
	s.registerStored("DeleteActivity", func(d store, in document) (document, error) {
		return nil, d.delete("activity", asl.String(in, "activityArn"))
	})
	s.registerOperation("GetActivityTask", s.getActivityTask)
	s.registerStored("SendTaskSuccess", s.sendTaskSuccess)
	s.registerStored("SendTaskFailure", s.sendTaskFailure)
	s.registerStored("SendTaskHeartbeat", s.sendTaskHeartbeat)
}

func (s *Service) createActivity(d store, in document) (document, error) {
	name := asl.String(in, "name")
	if err := checkName(name); err != nil {
		return nil, err
	}
	arn := d.arn("activity:" + name)
	if previous, err := d.get("activity", arn); err == nil {
		return selectFields(previous, "activityArn", "creationDate"), nil
	} else if !missing(err) {
		return nil, err
	}
	activity := document{"activityArn": arn, "name": name, "creationDate": numberTime(s.now()), "encryptionConfiguration": document{"type": "AWS_OWNED_KEY"}}
	updateFields(activity, in, "tags", "encryptionConfiguration")
	return selectFields(activity, "activityArn", "creationDate"), d.put("activity", arn, activity)
}
func (s *Service) describeActivity(d store, in document) (document, error) {
	out, err := d.get("activity", asl.String(in, "activityArn"))
	delete(out, "tags")
	return out, err
}
func (s *Service) listActivities(d store, in document) (document, error) {
	rows, err := d.list("activity")
	if err != nil {
		return nil, err
	}
	for i, row := range rows {
		rows[i] = selectFields(row, "activityArn", "name", "creationDate")
	}
	return page(in, "activities", rows)
}
func (s *Service) getActivityTask(ctx context.Context, in document) (document, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.store(ctx)
	if err != nil {
		return nil, err
	}
	arn := asl.String(in, "activityArn")
	if _, err := d.get("activity", arn); err != nil {
		return nil, err
	}
	deadline := s.now().Add(60 * time.Second)
	for !s.closed {
		now := s.now()
		var next *task
		for _, task := range s.tokens {
			if task.activity != arn || task.claimed || task.result != nil || task.expired(now) {
				continue
			}
			if next == nil || task.queued.Before(next.queued) || task.queued.Equal(next.queued) && task.token < next.token {
				next = task
			}
		}
		if next != nil {
			next.claimed = true
			if next.heartbeat > 0 {
				next.beatDue = now.Add(next.heartbeat)
			}
			next.emit("ActivityStarted", document{"workerName": asl.String(in, "workerName")})
			return document{"taskToken": next.token, "input": jsonString(next.input)}, nil
		}
		if !now.Before(deadline) {
			return document{}, nil
		}
		wake := s.wake
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			s.mu.Lock()
			return nil, ctx.Err()
		case <-wake:
		}
		s.mu.Lock()
	}
	return nil, problem("ServiceUnavailable", "Step Functions is closing.")
}

func (s *Service) lookupToken(d store, in document) (*task, error) {
	token := asl.String(in, "taskToken")
	if strings.TrimSpace(token) == "" {
		return nil, problem("InvalidToken", "Invalid Token: '%s'", token)
	}
	t := s.tokens[token]
	if t == nil || t.caller.Account != d.caller.Account || t.caller.Region != d.caller.Region {
		return nil, problem("TaskDoesNotExist", "The task does not exist.")
	}
	now := s.now()
	if t.result != nil || t.expired(now) {
		return nil, problem("TaskTimedOut", "The task has already timed out or has been closed.")
	}
	return t, nil
}

func (s *Service) sendTaskSuccess(d store, in document) (document, error) {
	t, err := s.lookupToken(d, in)
	if err != nil {
		return nil, err
	}
	_, output, err := decodeInput(document{"input": in["output"]})
	if err != nil {
		return nil, problem("InvalidOutput", "Invalid task output: %v", in["output"])
	}
	t.result = &asl.Result{Value: output}
	s.notify()
	return nil, nil
}
func (s *Service) sendTaskFailure(d store, in document) (document, error) {
	t, err := s.lookupToken(d, in)
	if err != nil {
		return nil, err
	}
	result := failed(asl.String(in, "error"), asl.String(in, "cause"))
	t.result = &result
	s.notify()
	return nil, nil
}
func (s *Service) sendTaskHeartbeat(d store, in document) (document, error) {
	t, err := s.lookupToken(d, in)
	if err != nil {
		return nil, err
	}
	if t.heartbeat > 0 {
		t.beatDue = s.now().Add(t.heartbeat)
	}
	return nil, nil
}
