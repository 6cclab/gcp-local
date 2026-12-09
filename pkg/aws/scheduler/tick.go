package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/events"
	"github.com/6cclab/stackyard/pkg/aws/protocol"

	"github.com/google/uuid"
)

type invocation struct {
	Scheduled, FirstDue, Due time.Time
	ID, ExecutionID          string
	Attempts                 int
	ErrorCode, ErrorMessage  string
}

func pickWindow(at time.Time, w window, random func(int64) int64) time.Time {
	if w.Mode != "FLEXIBLE" {
		return at
	}
	return at.Add(time.Duration(random(int64(time.Duration(w.MaximumWindowInMinutes) * time.Minute))))
}

func (r *record) setNext(expr events.Schedule, anchor, after time.Time) {
	r.Next = expr.NextScheduler(anchor, after)
	if !expr.OneTime() && r.Config.EndDate != nil && r.Next.After(r.Config.EndDate.Time) {
		r.Next = time.Time{}
	}
}

func (s *Service) setDue(r *record) {
	r.Due = r.Next
	if r.Next.IsZero() {
		return
	}
	s.randomMu.Lock()
	defer s.randomMu.Unlock()
	r.Due = pickWindow(r.Next, *r.Config.FlexibleTimeWindow, s.opts.Random)
}

type scheduledRow struct {
	region, revision string
	record
}

func (s *Service) Tick(ctx context.Context) {
	// Calls to targets run outside SQLite transactions, including calls back
	// into Scheduler. Revisions keep an in-flight tick from overwriting an API update.
	s.tickMu.Lock()
	defer s.tickMu.Unlock()
	now := s.now().UTC()
	accounts, err := awslocal.ListAccounts(s.dir)
	if err != nil {
		slog.Warn("Scheduler could not list accounts", "error", err)
		return
	}
	for _, account := range accounts {
		if err := s.tickAccount(ctx, account, now); err != nil && ctx.Err() == nil {
			slog.Warn("Scheduler tick failed", "account", account, "error", err)
		}
	}
}

func (s *Service) tickAccount(ctx context.Context, account string, now time.Time) error {
	db, err := s.dbs.For(account)
	if err != nil {
		return err
	}
	items, err := dueSchedules(ctx, db)
	if err != nil {
		return err
	}
	for _, item := range items {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		caller := protocol.Caller{Account: account, Region: item.region, Arn: "arn:aws:iam::" + account + ":root"}
		if err := s.tickSchedule(protocol.WithCaller(ctx, caller), db, item, now); err != nil && ctx.Err() == nil {
			slog.Warn("Scheduler could not process schedule", "schedule", item.Config.Name, "error", err)
		}
	}
	return nil
}

func dueSchedules(ctx context.Context, db *sql.DB) ([]scheduledRow, error) {
	rows, err := db.QueryContext(ctx, `SELECT region,revision,data FROM schedules
		WHERE json_extract(data,'$.Config.State') = 'ENABLED' ORDER BY region,group_name,name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []scheduledRow
	for rows.Next() {
		var item scheduledRow
		var data []byte
		if err := rows.Scan(&item.region, &item.revision, &data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &item.record); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Service) tickSchedule(ctx context.Context, db *sql.DB, item scheduledRow, now time.Time) error {
	r := item.record
	cfg := r.Config
	changed := false
	if !r.Next.IsZero() && !r.Next.After(now) {
		expr, err := events.ParseScheduleInZone(cfg.ScheduleExpression, cfg.ScheduleExpressionTimezone)
		if err != nil {
			return err
		}
		anchor := r.Modified
		if !expr.OneTime() && cfg.StartDate != nil {
			anchor = cfg.StartDate.Time
		}
		// Bound catch-up after a large clock step and resume on the next tick.
		for i := 0; i < 1000 && !r.Next.IsZero() && !r.Next.After(now); i++ {
			r.Pending = append(r.Pending, invocation{Scheduled: r.Next, FirstDue: r.Due, Due: r.Due, ID: uuid.NewString()})
			r.setNext(expr, anchor, r.Next)
			s.setDue(&r)
		}
		changed = true
	}

	pending := r.Pending[:0]
	for _, inv := range r.Pending {
		if !inv.Due.After(now) {
			// A preceding delivery could have deleted or updated this schedule.
			var revision string
			err := db.QueryRowContext(ctx, `SELECT revision FROM schedules WHERE region=? AND group_name=? AND name=?`,
				item.region, cfg.GroupName, cfg.Name).Scan(&revision)
			if err == sql.ErrNoRows || (err == nil && revision != item.revision) {
				return nil
			}
			if err != nil {
				return err
			}
			changed = true
			if !s.runInvocation(ctx, cfg, &inv, now) {
				continue
			}
		}
		pending = append(pending, inv)
	}
	r.Pending = pending
	if r.Next.IsZero() && len(r.Pending) == 0 && cfg.ActionAfterCompletion == "DELETE" &&
		(changed || cfg.EndDate != nil && !now.Before(cfg.EndDate.Time)) {
		_, err := db.ExecContext(ctx, `DELETE FROM schedules WHERE region=? AND group_name=? AND name=? AND revision=?`,
			item.region, cfg.GroupName, cfg.Name, item.revision)
		return err
	}
	if !changed {
		return nil
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `UPDATE schedules SET data=? WHERE region=? AND group_name=? AND name=? AND revision=?`,
		data, item.region, cfg.GroupName, cfg.Name, item.revision)
	return err
}

func (s *Service) runInvocation(ctx context.Context, cfg schedule, inv *invocation, now time.Time) (retry bool) {
	c := protocol.CallerFrom(ctx)
	source := scheduleARN(c, cfg.GroupName, cfg.Name)
	t := cfg.Target
	maxRetries, maxAge := t.RetryPolicy.limits()
	expires := inv.FirstDue.Add(time.Duration(maxAge) * time.Second)
	message := awslocal.Message{Source: source, SourceAccount: c.Account, RoleARN: t.RoleArn}
	if now.Before(expires) {
		inv.Attempts++
		inv.ExecutionID = uuid.NewString()
		message.Body = payload(t, source, *inv)
		s.metric(ctx, cfg, now, "InvocationAttemptCount")
		err := s.deliver(ctx, *t, message, inv.ID)
		if err == nil {
			return false
		}
		failure := protocol.AsError(err)
		inv.ErrorCode, inv.ErrorMessage = failure.Code, failure.Message
		s.metric(ctx, cfg, now, "TargetErrorCount")
	}
	condition := "MaximumEventAgeInSeconds"
	if now.Before(expires) {
		if inv.Attempts <= maxRetries {
			delay := time.Second << min(inv.Attempts-1, 8)
			inv.Due = now.Add(delay)
			if inv.Due.After(expires) {
				inv.Due = expires
			}
			return true
		}
		condition = "MaximumRetryAttempts"
	}

	s.metric(ctx, cfg, now, "InvocationDroppedCount")
	if t.DeadLetterConfig != nil && t.DeadLetterConfig.Arn != "" {
		if inv.ErrorCode == "" {
			inv.ErrorCode, inv.ErrorMessage = "AWS.Scheduler.InternalServerError", "The event expired before delivery."
		}
		message.Body = payload(t, source, *inv)
		message.Attributes = map[string]string{
			"ERROR_CODE":                inv.ErrorCode,
			"ERROR_MESSAGE":             inv.ErrorMessage,
			"EXECUTION_ID":              inv.ExecutionID,
			"EXHAUSTED_RETRY_CONDITION": condition,
			"IS_PAYLOAD_TRUNCATED":      "false",
			"RETRY_ATTEMPTS":            strconv.Itoa(max(0, inv.Attempts-1)),
			"SCHEDULED_TIME":            inv.Scheduled.UTC().Format(time.RFC3339),
			"SCHEDULE_ARN":              source,
			"TARGET_ARN":                deadLetterTargetARN(t.Arn),
		}
		if err := s.opts.Targets.Send(ctx, t.DeadLetterConfig.Arn, message); err != nil {
			slog.Warn("Scheduler could not deliver to dead-letter queue", "schedule", source, "error", err)
		}
	}
	return false
}

func payload(t *target, source string, inv invocation) []byte {
	input := "{}"
	if t.Input != nil {
		input = *t.Input
	}
	values := []string{
		"schedule-arn", source,
		"scheduled-time", inv.Scheduled.UTC().Format(time.RFC3339),
		"execution-id", inv.ExecutionID,
		"attempt-number", strconv.Itoa(inv.Attempts),
	}
	var replacements []string
	isJSON := json.Valid([]byte(input))
	for i := 0; i < len(values); i += 2 {
		token, value := "aws.scheduler."+values[i], values[i+1]
		replacements = append(replacements, "<"+token+">", value)
		if isJSON {
			// JSON encoders may escape the angle brackets inside the input document.
			for _, left := range []string{"\\u003c", "\\u003C"} {
				for _, right := range []string{"\\u003e", "\\u003E"} {
					replacements = append(replacements, left+token+right, value)
				}
			}
		}
	}
	return []byte(strings.NewReplacer(replacements...).Replace(input))
}

func (s *Service) metric(ctx context.Context, cfg schedule, now time.Time, name string) {
	if s.opts.Metrics == nil {
		return
	}
	c := protocol.CallerFrom(ctx)
	_ = s.opts.Metrics.EmitMetrics(ctx, c.Account, c.Region, awslocal.Metric{
		Namespace: "AWS/Scheduler", Name: name, Unit: "Count", Timestamp: now, Value: 1,
		Dimensions: map[string]string{"ScheduleGroup": cfg.GroupName},
	})
}
