package secretsmanager_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awssm "github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager/types"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const rotationLambda = "arn:aws:lambda:us-east-1:000000000000:function:rotate"

// rotationRuntime is a fake Lambda runtime running the standard four-step
// rotation function: it talks to Secrets Manager through the SDK, as the
// real function does.
type rotationRuntime struct {
	e *env

	mu     sync.Mutex
	steps  []string
	events []map[string]string
	// failAt names the step that returns an error.
	failAt string
	count  int
}

func newRuntime(e *env) *rotationRuntime {
	r := &rotationRuntime{e: e}
	e.targets.Register("lambda", r)
	return r
}

func (r *rotationRuntime) Receive(context.Context, string, awslocal.Message) error { return nil }

func (r *rotationRuntime) stepNames() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.steps)
}

func (r *rotationRuntime) InvokeTarget(ctx context.Context, _ string, payload []byte) ([]byte, error) {
	var ev map[string]string
	if err := json.Unmarshal(payload, &ev); err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.steps = append(r.steps, ev["Step"])
	r.events = append(r.events, ev)
	fail := r.failAt == ev["Step"]
	r.mu.Unlock()
	if fail {
		return nil, fmt.Errorf("%s: the new password was refused", ev["Step"])
	}
	sm, id, token := r.e.sm, ev["SecretId"], ev["ClientRequestToken"]
	switch ev["Step"] {
	case "createSecret":
		_, err := sm.GetSecretValue(ctx, &awssm.GetSecretValueInput{SecretId: &id, VersionId: &token, VersionStage: aws.String("AWSPENDING")})
		if code(err) == "ResourceNotFoundException" {
			r.mu.Lock()
			r.count++
			next := fmt.Sprintf("rotated-%d", r.count)
			r.mu.Unlock()
			_, err = sm.PutSecretValue(ctx, &awssm.PutSecretValueInput{SecretId: &id, ClientRequestToken: &token,
				SecretString: &next, VersionStages: []string{"AWSPENDING"}})
		}
		return nil, err
	case "finishSecret":
		d, err := sm.DescribeSecret(ctx, &awssm.DescribeSecretInput{SecretId: &id})
		if err != nil {
			return nil, err
		}
		var from string
		for v, stages := range d.VersionIdsToStages {
			if slices.Contains(stages, "AWSCURRENT") {
				from = v
			}
		}
		_, err = sm.UpdateSecretVersionStage(ctx, &awssm.UpdateSecretVersionStageInput{SecretId: &id, VersionStage: aws.String("AWSCURRENT"),
			MoveToVersionId: &token, RemoveFromVersionId: &from})
		return nil, err
	}
	return nil, nil
}

// rotationError reads the last rotation's error as the default account.
func rotationError(e *env, name string) (string, error) {
	ctx := protocol.WithCaller(context.Background(), protocol.Caller{Account: "000000000000", Region: awslocal.DefaultRegion})
	return e.svc.RotationError(ctx, name)
}

func secret(t *testing.T, e *env, name, value string) {
	t.Helper()
	if _, err := e.sm.CreateSecret(context.Background(), &awssm.CreateSecretInput{Name: aws.String(name), SecretString: aws.String(value)}); err != nil {
		t.Fatal(err)
	}
}

func current(t *testing.T, e *env, name string) string {
	t.Helper()
	return aws.ToString(value(t, e.sm, &awssm.GetSecretValueInput{SecretId: aws.String(name)}).SecretString)
}

func TestRotateSecretRunsTheFourStepsAndMovesCurrent(t *testing.T) {
	e := start(t)
	rt := newRuntime(e)
	ctx := context.Background()
	secret(t, e, "db", "old")

	out, err := e.sm.RotateSecret(ctx, &awssm.RotateSecretInput{SecretId: aws.String("db"), RotationLambdaARN: aws.String(rotationLambda)})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(out.VersionId) == "" {
		t.Error("RotateSecret returned no VersionId")
	}
	want := []string{"createSecret", "setSecret", "testSecret", "finishSecret"}
	if got := rt.stepNames(); !slices.Equal(got, want) {
		t.Fatalf("steps = %v, want %v", got, want)
	}
	for _, ev := range rt.events {
		if ev["SecretId"] != aws.ToString(out.ARN) || ev["ClientRequestToken"] != aws.ToString(out.VersionId) {
			t.Errorf("event = %v, want the secret ARN and token %s", ev, aws.ToString(out.VersionId))
		}
	}
	if got := current(t, e, "db"); got != "rotated-1" {
		t.Errorf("AWSCURRENT = %q, want rotated-1", got)
	}
	if got := aws.ToString(value(t, e.sm, &awssm.GetSecretValueInput{SecretId: aws.String("db"), VersionStage: aws.String("AWSPREVIOUS")}).SecretString); got != "old" {
		t.Errorf("AWSPREVIOUS = %q, want old", got)
	}
	d, _ := e.sm.DescribeSecret(ctx, &awssm.DescribeSecretInput{SecretId: aws.String("db")})
	if !aws.ToBool(d.RotationEnabled) || d.LastRotatedDate == nil || !d.LastRotatedDate.Equal(e.clock.Now()) {
		t.Errorf("describe = enabled %v, last rotated %v", aws.ToBool(d.RotationEnabled), d.LastRotatedDate)
	}
	if msg, _ := rotationError(e, "db"); msg != "" {
		t.Errorf("RotationError = %q after a rotation that worked", msg)
	}
}

func TestRotateSecretWithoutImmediateRunOnlyStoresTheSchedule(t *testing.T) {
	e := start(t)
	rt := newRuntime(e)
	secret(t, e, "db", "old")
	_, err := e.sm.RotateSecret(context.Background(), &awssm.RotateSecretInput{SecretId: aws.String("db"), RotationLambdaARN: aws.String(rotationLambda),
		RotateImmediately: aws.Bool(false)})
	if err != nil {
		t.Fatal(err)
	}
	if got := rt.stepNames(); len(got) != 0 {
		t.Errorf("steps = %v, want none", got)
	}
}

func TestRotateSecretNeedsAFunction(t *testing.T) {
	e := start(t)
	newRuntime(e)
	secret(t, e, "db", "old")
	_, err := e.sm.RotateSecret(context.Background(), &awssm.RotateSecretInput{SecretId: aws.String("db")})
	if code(err) != "InvalidRequestException" {
		t.Errorf("RotateSecret with no function: %v", err)
	}
	_, err = e.sm.RotateSecret(context.Background(), &awssm.RotateSecretInput{SecretId: aws.String("db"), RotationLambdaARN: aws.String(rotationLambda),
		RotationRules: &types.RotationRulesType{AutomaticallyAfterDays: aws.Int64(1), ScheduleExpression: aws.String("rate(4 hours)")}})
	if code(err) != "InvalidParameterException" {
		t.Errorf("both days and schedule: %v", err)
	}
	_, err = e.sm.RotateSecret(context.Background(), &awssm.RotateSecretInput{SecretId: aws.String("db"), RotationLambdaARN: aws.String(rotationLambda),
		RotationRules: &types.RotationRulesType{ScheduleExpression: aws.String("every day")}})
	if code(err) != "InvalidParameterException" {
		t.Errorf("bad schedule: %v", err)
	}
}

func TestFailedStepLeavesPendingAndRecordsTheError(t *testing.T) {
	e := start(t)
	rt := newRuntime(e)
	rt.failAt = "testSecret"
	ctx := context.Background()
	secret(t, e, "db", "old")

	out, err := e.sm.RotateSecret(ctx, &awssm.RotateSecretInput{SecretId: aws.String("db"), RotationLambdaARN: aws.String(rotationLambda)})
	if err != nil {
		t.Fatalf("RotateSecret returned the function's failure: %v", err)
	}
	if got, want := rt.stepNames(), []string{"createSecret", "setSecret", "testSecret"}; !slices.Equal(got, want) {
		t.Errorf("steps = %v, want %v", got, want)
	}
	if got := current(t, e, "db"); got != "old" {
		t.Errorf("AWSCURRENT = %q, want old", got)
	}
	pending := value(t, e.sm, &awssm.GetSecretValueInput{SecretId: aws.String("db"), VersionStage: aws.String("AWSPENDING")})
	if aws.ToString(pending.SecretString) != "rotated-1" || aws.ToString(pending.VersionId) != aws.ToString(out.VersionId) {
		t.Errorf("AWSPENDING = %v", pending)
	}
	msg, err := rotationError(e, "db")
	if err != nil || msg != "testSecret failed: testSecret: the new password was refused" {
		t.Errorf("RotationError = %q, %v", msg, err)
	}
	d, _ := e.sm.DescribeSecret(ctx, &awssm.DescribeSecretInput{SecretId: aws.String("db")})
	if d.LastRotatedDate != nil {
		t.Errorf("LastRotatedDate = %v after a failed rotation", d.LastRotatedDate)
	}

	// The next rotation, with the step working, reuses nothing and finishes.
	rt.failAt = ""
	if _, err := e.sm.RotateSecret(ctx, &awssm.RotateSecretInput{SecretId: aws.String("db")}); err != nil {
		t.Fatal(err)
	}
	if got := current(t, e, "db"); got != "rotated-2" {
		t.Errorf("AWSCURRENT = %q, want rotated-2", got)
	}
	if msg, _ := rotationError(e, "db"); msg != "" {
		t.Errorf("RotationError = %q after a rotation that worked", msg)
	}
}

func TestScheduledRotationFiresAfterTheDaysOnTheServiceClock(t *testing.T) {
	e := start(t)
	rt := newRuntime(e)
	ctx := context.Background()
	secret(t, e, "db", "old")
	if _, err := e.sm.RotateSecret(ctx, &awssm.RotateSecretInput{SecretId: aws.String("db"), RotationLambdaARN: aws.String(rotationLambda),
		RotateImmediately: aws.Bool(false), RotationRules: &types.RotationRulesType{AutomaticallyAfterDays: aws.Int64(2)}}); err != nil {
		t.Fatal(err)
	}
	d, _ := e.sm.DescribeSecret(ctx, &awssm.DescribeSecretInput{SecretId: aws.String("db")})
	if d.NextRotationDate == nil || !d.NextRotationDate.Equal(e.clock.Now().AddDate(0, 0, 2)) {
		t.Fatalf("NextRotationDate = %v", d.NextRotationDate)
	}

	e.clock.Advance(47 * time.Hour)
	e.svc.Tick(ctx)
	if got := rt.stepNames(); len(got) != 0 {
		t.Fatalf("rotated before the time: %v", got)
	}
	e.clock.Advance(time.Hour)
	e.svc.Tick(ctx)
	if got := current(t, e, "db"); got != "rotated-1" {
		t.Fatalf("AWSCURRENT = %q after the schedule fired", got)
	}
	d, _ = e.sm.DescribeSecret(ctx, &awssm.DescribeSecretInput{SecretId: aws.String("db")})
	if !d.LastRotatedDate.Equal(e.clock.Now()) || !d.NextRotationDate.Equal(e.clock.Now().AddDate(0, 0, 2)) {
		t.Errorf("last rotated %v, next %v", d.LastRotatedDate, d.NextRotationDate)
	}
	e.svc.Tick(ctx)
	if got := len(rt.stepNames()); got != 4 {
		t.Errorf("a second tick at the same time ran %d steps in all, want 4", got)
	}
}

func TestScheduleExpressionRate(t *testing.T) {
	e := start(t)
	newRuntime(e)
	ctx := context.Background()
	secret(t, e, "db", "old")
	if _, err := e.sm.RotateSecret(ctx, &awssm.RotateSecretInput{SecretId: aws.String("db"), RotationLambdaARN: aws.String(rotationLambda),
		RotateImmediately: aws.Bool(false), RotationRules: &types.RotationRulesType{ScheduleExpression: aws.String("rate(4 hours)")}}); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(4 * time.Hour)
	e.svc.Tick(ctx)
	if got := current(t, e, "db"); got != "rotated-1" {
		t.Errorf("AWSCURRENT = %q after rate(4 hours)", got)
	}
	d, _ := e.sm.DescribeSecret(ctx, &awssm.DescribeSecretInput{SecretId: aws.String("db")})
	if !d.NextRotationDate.Equal(e.clock.Now().Add(4 * time.Hour)) {
		t.Errorf("NextRotationDate = %v", d.NextRotationDate)
	}
}

func TestScheduleExpressionCron(t *testing.T) {
	e := start(t)
	newRuntime(e)
	ctx := context.Background()
	secret(t, e, "db", "old")
	// The clock starts at 2026-12-04 12:00 UTC.
	if _, err := e.sm.RotateSecret(ctx, &awssm.RotateSecretInput{SecretId: aws.String("db"), RotationLambdaARN: aws.String(rotationLambda),
		RotateImmediately: aws.Bool(false), RotationRules: &types.RotationRulesType{ScheduleExpression: aws.String("cron(0 8 ? * MON *)")}}); err != nil {
		t.Fatal(err)
	}
	d, _ := e.sm.DescribeSecret(ctx, &awssm.DescribeSecretInput{SecretId: aws.String("db")})
	if want := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC); !d.NextRotationDate.Equal(want) {
		t.Errorf("NextRotationDate = %v, want %v", d.NextRotationDate, want)
	}
}

func TestFailedScheduledRotationWaitsAnHourBeforeRetrying(t *testing.T) {
	e := start(t)
	rt := newRuntime(e)
	rt.failAt = "setSecret"
	ctx := context.Background()
	secret(t, e, "db", "old")
	if _, err := e.sm.RotateSecret(ctx, &awssm.RotateSecretInput{SecretId: aws.String("db"), RotationLambdaARN: aws.String(rotationLambda),
		RotateImmediately: aws.Bool(false), RotationRules: &types.RotationRulesType{AutomaticallyAfterDays: aws.Int64(1)}}); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(24 * time.Hour)
	e.svc.Tick(ctx)
	e.svc.Tick(ctx)
	if got := len(rt.stepNames()); got != 2 {
		t.Fatalf("two ticks ran %d steps, want 2 (createSecret, setSecret)", got)
	}
	e.clock.Advance(time.Hour)
	rt.failAt = ""
	e.svc.Tick(ctx)
	// The failed attempt made rotated-1 as AWSPENDING; the retry has its own token.
	if got := current(t, e, "db"); got != "rotated-2" {
		t.Errorf("AWSCURRENT = %q after the retry", got)
	}
}

func TestCancelRotateSecretStopsTheSchedule(t *testing.T) {
	e := start(t)
	rt := newRuntime(e)
	ctx := context.Background()
	secret(t, e, "db", "old")
	if _, err := e.sm.RotateSecret(ctx, &awssm.RotateSecretInput{SecretId: aws.String("db"), RotationLambdaARN: aws.String(rotationLambda),
		RotateImmediately: aws.Bool(false), RotationRules: &types.RotationRulesType{AutomaticallyAfterDays: aws.Int64(1)}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.sm.CancelRotateSecret(ctx, &awssm.CancelRotateSecretInput{SecretId: aws.String("db")}); err != nil {
		t.Fatal(err)
	}
	d, _ := e.sm.DescribeSecret(ctx, &awssm.DescribeSecretInput{SecretId: aws.String("db")})
	if aws.ToBool(d.RotationEnabled) || d.NextRotationDate != nil {
		t.Errorf("after cancel: enabled %v, next %v", aws.ToBool(d.RotationEnabled), d.NextRotationDate)
	}
	e.clock.Advance(72 * time.Hour)
	e.svc.Tick(ctx)
	if got := rt.stepNames(); len(got) != 0 {
		t.Errorf("rotated after CancelRotateSecret: %v", got)
	}
}
