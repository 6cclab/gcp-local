package secretsmanager

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/events"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// rotationSteps are the four calls Secrets Manager makes to the rotation
// function, in order.
var rotationSteps = []string{"createSecret", "setSecret", "testSecret", "finishSecret"}

// retryAfter is how long a scheduled rotation that failed waits before the
// next attempt.
const retryAfter = time.Hour

// rotations holds the secrets being rotated now, so one rotation runs at a
// time per secret.
type rotations struct {
	mu   sync.Mutex
	busy map[string]bool
}

func (r *rotations) begin(arn string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.busy[arn] {
		return false
	}
	if r.busy == nil {
		r.busy = map[string]bool{}
	}
	r.busy[arn] = true
	return true
}

func (r *rotations) end(arn string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.busy, arn)
}

// checkRules validates RotationRules: a number of days or a schedule
// expression, not both.
func checkRules(rules *RotationRules) error {
	if rules == nil {
		return nil
	}
	if rules.AutomaticallyAfterDays < 0 || rules.AutomaticallyAfterDays > 1000 {
		return invalidParam("AutomaticallyAfterDays must be between 1 and 1000.")
	}
	if rules.AutomaticallyAfterDays > 0 && rules.ScheduleExpression != "" {
		return invalidParam("You can't set both AutomaticallyAfterDays and ScheduleExpression.")
	}
	if rules.ScheduleExpression != "" {
		if _, err := events.ParseSchedule(rules.ScheduleExpression); err != nil {
			return invalidParam("ScheduleExpression isn't valid: %s.", err.Error())
		}
	}
	return nil
}

// nextRotation is when the rules next rotate a secret, counted from "from".
// nil means the rules set no schedule.
func nextRotation(rules *RotationRules, from time.Time) *Time {
	if rules == nil {
		return nil
	}
	if rules.ScheduleExpression != "" {
		sched, err := events.ParseSchedule(rules.ScheduleExpression)
		if err != nil {
			return nil
		}
		if next := sched.Next(from, from); !next.IsZero() {
			return protocol.TimePtr(next)
		}
		return nil
	}
	if rules.AutomaticallyAfterDays > 0 {
		return protocol.TimePtr(from.AddDate(0, 0, int(rules.AutomaticallyAfterDays)))
	}
	return nil
}

// authorizeInvoke asks whether Secrets Manager may call the rotation
// function: under IAM enforcement, the function's resource policy must allow
// secretsmanager.amazonaws.com.
func (s *Service) authorizeInvoke(ctx context.Context, r *secretRec) error {
	if s.targets == nil {
		return nil
	}
	err := s.targets.Authorize(ctx, r.RotationLambda, awslocal.Message{
		Source: r.ARN, SourceAccount: r.account(), Action: "lambda:InvokeFunction"})
	if err != nil {
		return smerr("AccessDeniedException", "Secrets Manager cannot invoke the specified Lambda function. Ensure that the function policy grants access to the principal secretsmanager.amazonaws.com.")
	}
	return nil
}

// rotate runs the rotation function's four steps for the version token. A
// failure stops the run, leaves AWSPENDING where the function put it and is
// recorded on the secret (see RotationError); it isn't returned to the
// caller of RotateSecret, as in AWS, where the run is asynchronous.
func (s *Service) rotate(ctx context.Context, arn, token string) {
	if !s.rotating.begin(arn) {
		return
	}
	defer s.rotating.end(arn)
	a, err := awslocal.ParseARN(arn)
	if err != nil {
		return
	}
	ctx = protocol.WithCaller(ctx, protocol.Caller{Account: a.Account, Region: a.Region})
	r, err := s.read(ctx, arn)
	if err != nil || isDeleted(r) || r.RotationLambda == "" {
		return
	}
	failure := s.runSteps(ctx, r, token)
	s.modify(ctx, arn, false, func(_ protocol.Caller, r *secretRec) error {
		now := s.now()
		if failure != "" {
			r.RotationError = failure
			r.RetryAfter = protocol.TimePtr(now.Add(retryAfter))
			return nil
		}
		r.RotationError, r.RetryAfter = "", nil
		r.LastRotated = protocol.TimePtr(now)
		r.NextRotation = nextRotation(r.RotationRules, now)
		return nil
	})
}

// runSteps invokes the function for each step and returns the first
// failure, as text, or "".
func (s *Service) runSteps(ctx context.Context, r *secretRec, token string) string {
	if err := s.authorizeInvoke(ctx, r); err != nil {
		return protocol.AsError(err).Message
	}
	if s.targets == nil {
		return "aws-local can't invoke the rotation function: Lambda isn't running."
	}
	fn, _ := awslocal.ParseARN(r.RotationLambda)
	for _, step := range rotationSteps {
		event := map[string]string{"Step": step, "SecretId": r.ARN, "ClientRequestToken": token}
		if fn.Account != r.account() {
			event["RotationToken"] = token
		}
		payload, _ := json.Marshal(event)
		if _, err := s.targets.Invoke(ctx, r.RotationLambda, payload); err != nil {
			return fmt.Sprintf("%s failed: %s", step, err.Error())
		}
	}
	return ""
}

// RotationError is why the secret's last rotation failed: the step and what
// the function returned. It's empty when the last rotation succeeded or none
// has run. AWS doesn't show this in DescribeSecret.
func (s *Service) RotationError(ctx context.Context, secretID string) (string, error) {
	r, err := s.read(ctx, secretID)
	if err != nil {
		return "", err
	}
	return r.RotationError, nil
}

// rotateDue rotates the secrets of one account whose scheduled time has
// passed and that aren't waiting out a failed attempt.
func (s *Service) rotateDue(ctx context.Context, db *sql.DB, now time.Time) {
	rows, err := db.QueryContext(ctx, `SELECT data FROM sm_secrets WHERE data LIKE '%"next_rotation"%'`)
	if err != nil {
		return
	}
	var arns []string
	for rows.Next() {
		var data string
		var r secretRec
		if rows.Scan(&data) == nil && json.Unmarshal([]byte(data), &r) == nil &&
			r.RotationEnabled && r.RotationLambda != "" && !isDeleted(&r) &&
			r.NextRotation != nil && !r.NextRotation.After(now) &&
			(r.RetryAfter == nil || !r.RetryAfter.After(now)) {
			arns = append(arns, r.ARN)
		}
	}
	rows.Close()
	for _, arn := range arns {
		s.rotate(ctx, arn, uuid.NewString())
	}
}
