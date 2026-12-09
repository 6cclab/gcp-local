package scheduler

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/events"
	"github.com/6cclab/stackyard/pkg/aws/protocol"

	"github.com/google/uuid"
)

const defaultGroup = "default"

var schema = []string{
	`CREATE TABLE schedule_groups (
		region TEXT NOT NULL, name TEXT NOT NULL, data BLOB NOT NULL,
		PRIMARY KEY (region, name)
	);
	CREATE TABLE schedules (
		region TEXT NOT NULL, group_name TEXT NOT NULL, name TEXT NOT NULL,
		revision TEXT NOT NULL, data BLOB NOT NULL,
		PRIMARY KEY (region, group_name, name)
	)`,
}

// Options supplies the in-process target router, API caller and clock dependencies.
type Options struct {
	Targets *awslocal.Targets
	Call    func(context.Context, awslocal.Message, string, string, []byte) ([]byte, error)
	Random  func(int64) int64
	Metrics awslocal.MetricSink
}

type Service struct {
	dir      string
	now      func() time.Time
	dbs      *awslocal.DBs
	table    *protocol.Table
	opts     Options
	tickMu   sync.Mutex
	randomMu sync.Mutex
}

func Open(stateDir string, now func() time.Time, options ...Options) *Service {
	s := &Service{dir: stateDir, now: now, dbs: awslocal.NewDBs(stateDir, "scheduler", schema), table: protocol.NewTable("scheduler")}
	if len(options) != 0 {
		s.opts = options[0]
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.opts.Random == nil {
		s.opts.Random = rand.Int64N
	}
	if s.opts.Targets == nil {
		s.opts.Targets = awslocal.NewTargets()
	}
	s.register()
	return s
}

func (s *Service) Close() error           { return s.dbs.Close() }
func (s *Service) Table() *protocol.Table { return s.table }

type record struct {
	Config                   schedule
	Created, Modified        time.Time
	CreateToken, UpdateToken string
	Next, Due                time.Time
	Pending                  []invocation
}

func groupName(name string) string {
	if name == "" {
		return defaultGroup
	}
	return name
}

func scheduleARN(c protocol.Caller, group, name string) string {
	return awslocal.MakeARN("scheduler", c.Region, c.Account, "schedule/"+group+"/"+name)
}

func groupARN(c protocol.Caller, name string) string {
	return awslocal.MakeARN("scheduler", c.Region, c.Account, "schedule-group/"+name)
}

var validName = regexp.MustCompile(`^[0-9A-Za-z_.-]{1,64}$`)

func invalid(format string, args ...any) error {
	return protocol.Errorf(400, "ValidationException", format, args...)
}

func missing(kind, name string) error {
	return protocol.NotFound("ResourceNotFoundException", "%s %s does not exist.", kind, name)
}

func conflict(kind, name string) error {
	return protocol.Conflict("ConflictException", "%s %s already exists.", kind, name)
}

func rawRecord(row interface{ Scan(...any) error }) (record, error) {
	var r record
	var data []byte
	if err := row.Scan(&data); err != nil {
		return r, err
	}
	return r, json.Unmarshal(data, &r)
}

func (s *Service) createSchedule(ctx context.Context, in *putInput) (*scheduleOutput, error) {
	return s.putSchedule(ctx, in, false)
}

func (s *Service) updateSchedule(ctx context.Context, in *putInput) (*scheduleOutput, error) {
	return s.putSchedule(ctx, in, true)
}

func (s *Service) putSchedule(ctx context.Context, in *putInput, update bool) (*scheduleOutput, error) {
	c := protocol.CallerFrom(ctx)
	cfg := in.schedule
	cfg.GroupName = groupName(cfg.GroupName)
	expr, err := validate(&cfg)
	if err != nil {
		return nil, err
	}

	db, err := s.dbs.For(c.Account)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if cfg.GroupName != defaultGroup {
		if _, err := loadGroup(ctx, tx, c.Region, cfg.GroupName); err != nil {
			return nil, err
		}
	}

	out := &scheduleOutput{ScheduleArn: scheduleARN(c, cfg.GroupName, cfg.Name)}
	old, err := rawRecord(tx.QueryRowContext(ctx, `SELECT data FROM schedules WHERE region=? AND group_name=? AND name=?`, c.Region, cfg.GroupName, cfg.Name))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	switch {
	case update && errors.Is(err, sql.ErrNoRows):
		return nil, missing("Schedule", cfg.Name)
	case in.ClientToken != "" && ((!update && in.ClientToken == old.CreateToken) || (update && in.ClientToken == old.UpdateToken)):
		return out, nil
	case !update && err == nil:
		return nil, conflict("Schedule", cfg.Name)
	}

	now := s.now().UTC()
	r := record{Config: cfg, Created: now, Modified: now, CreateToken: in.ClientToken}
	if update {
		r.Created, r.CreateToken, r.UpdateToken = old.Created, old.CreateToken, in.ClientToken
	}
	if cfg.State == "ENABLED" {
		anchor, after := now, now.Add(-time.Nanosecond)
		if !expr.OneTime() && cfg.StartDate != nil {
			anchor = cfg.StartDate.Time
			if anchor.After(now) {
				after = anchor.Add(-time.Nanosecond)
			}
		}
		r.setNext(expr, anchor, after)
		s.setDue(&r)
	}
	data, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO schedules (region,group_name,name,revision,data) VALUES (?,?,?,?,?)
		ON CONFLICT(region,group_name,name) DO UPDATE SET revision=excluded.revision,data=excluded.data`,
		c.Region, cfg.GroupName, cfg.Name, uuid.NewString(), data)
	if err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

func validate(cfg *schedule) (events.Schedule, error) {
	invalidSchedule := func(message string) (events.Schedule, error) {
		return events.Schedule{}, invalid("%s", message)
	}
	if !validName.MatchString(cfg.Name) || !validName.MatchString(cfg.GroupName) {
		return invalidSchedule("Invalid schedule or schedule group name.")
	}
	if len(cfg.Description) > 512 {
		return invalidSchedule("Description must have length less than or equal to 512.")
	}
	expr, err := events.ParseScheduleInZone(cfg.ScheduleExpression, cfg.ScheduleExpressionTimezone)
	if err != nil {
		return invalidSchedule(err.Error())
	}
	if cfg.State == "" {
		cfg.State = "ENABLED"
	}
	if cfg.State != "ENABLED" && cfg.State != "DISABLED" {
		return invalidSchedule("State must be ENABLED or DISABLED.")
	}
	if cfg.ActionAfterCompletion == "" {
		cfg.ActionAfterCompletion = "NONE"
	}
	if cfg.ActionAfterCompletion != "NONE" && cfg.ActionAfterCompletion != "DELETE" {
		return invalidSchedule("ActionAfterCompletion must be NONE or DELETE.")
	}
	if !expr.OneTime() && cfg.StartDate != nil && cfg.EndDate != nil && !cfg.EndDate.After(cfg.StartDate.Time) {
		return invalidSchedule("EndDate must be after StartDate.")
	}
	w := cfg.FlexibleTimeWindow
	if w == nil || (w.Mode != "OFF" && w.Mode != "FLEXIBLE") {
		return invalidSchedule("FlexibleTimeWindow requires mode OFF or FLEXIBLE.")
	}
	if w.MaximumWindowInMinutes < 0 || w.MaximumWindowInMinutes > 1440 || (w.Mode == "FLEXIBLE" && w.MaximumWindowInMinutes == 0) {
		return invalidSchedule("MaximumWindowInMinutes must be between 1 and 1440.")
	}
	if cfg.Target == nil {
		return invalidSchedule("Target is required.")
	}
	t := cfg.Target
	arn, err := awslocal.ParseARN(t.Arn)
	if err != nil || arn.Resource == "" {
		return invalidSchedule("Invalid target ARN.")
	}
	if arn.Service == "scheduler" {
		if _, _, ok := universalTarget(arn.Resource); !ok {
			return invalidSchedule("Invalid universal target ARN.")
		}
	}
	role, err := awslocal.ParseARN(t.RoleArn)
	if err != nil || role.Service != "iam" || !strings.HasPrefix(role.Resource, "role/") {
		return invalidSchedule("Invalid execution role ARN.")
	}
	if t.DeadLetterConfig != nil && t.DeadLetterConfig.Arn != "" {
		queue, err := awslocal.ParseARN(t.DeadLetterConfig.Arn)
		if err != nil || queue.Service != "sqs" || strings.HasSuffix(queue.Resource, ".fifo") {
			return invalidSchedule("DeadLetterConfig requires a standard SQS queue ARN.")
		}
	}
	if p := t.RetryPolicy; p != nil {
		if p.MaximumRetryAttempts != nil && (*p.MaximumRetryAttempts < 0 || *p.MaximumRetryAttempts > 185) {
			return invalidSchedule("MaximumRetryAttempts must be between 0 and 185.")
		}
		if p.MaximumEventAgeInSeconds != nil && (*p.MaximumEventAgeInSeconds < 60 || *p.MaximumEventAgeInSeconds > 86400) {
			return invalidSchedule("MaximumEventAgeInSeconds must be between 60 and 86400.")
		}
	}
	return expr, nil
}

func (s *Service) getSchedule(ctx context.Context, in *scheduleKey) (*scheduleView, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return nil, err
	}
	group := groupName(in.GroupName)
	r, err := rawRecord(db.QueryRowContext(ctx, `SELECT data FROM schedules WHERE region=? AND group_name=? AND name=?`, c.Region, group, in.Name))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, missing("Schedule", in.Name)
	}
	if err != nil {
		return nil, err
	}
	cfg := r.Config
	if cfg.ScheduleExpressionTimezone == "" {
		cfg.ScheduleExpressionTimezone = "UTC"
	}
	viewTarget := *cfg.Target
	maxRetries, maxAge := viewTarget.RetryPolicy.limits()
	viewTarget.RetryPolicy = &retryPolicy{MaximumRetryAttempts: &maxRetries, MaximumEventAgeInSeconds: &maxAge}
	cfg.Target = &viewTarget
	return &scheduleView{schedule: cfg, Arn: scheduleARN(c, group, in.Name),
		CreationDate: protocol.At(r.Created), LastModificationDate: protocol.At(r.Modified)}, nil
}

func (s *Service) deleteSchedule(ctx context.Context, in *scheduleKey) (*empty, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return nil, err
	}
	_, err = db.ExecContext(ctx, `DELETE FROM schedules WHERE region=? AND group_name=? AND name=?`, c.Region, groupName(in.GroupName), in.Name)
	return &empty{}, err
}

func listPage(in *listInput) (int, string, error) {
	max := in.MaxResults
	if max == 0 {
		max = 50
	}
	if max < 1 || max > 100 {
		return 0, "", invalid("MaxResults must be between 1 and 100.")
	}
	token, err := base64.RawURLEncoding.DecodeString(in.NextToken)
	if err != nil {
		return 0, "", invalid("Invalid NextToken.")
	}
	return max, string(token), nil
}

func (s *Service) listSchedules(ctx context.Context, in *listInput) (*listSchedulesOutput, error) {
	max, token, err := listPage(in)
	if err != nil {
		return nil, err
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT data FROM schedules WHERE region=?
		AND (?='' OR group_name=?) AND substr(name,1,length(?))=?
		AND (?='' OR json_extract(data,'$.Config.State')=?)
		AND group_name || '/' || name > ? ORDER BY group_name || '/' || name LIMIT ?`,
		c.Region, in.GroupName, in.GroupName, in.NamePrefix, in.NamePrefix, in.State, in.State, token, max+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &listSchedulesOutput{Schedules: []scheduleSummary{}}
	for rows.Next() {
		if len(out.Schedules) == max {
			last := out.Schedules[max-1]
			out.NextToken = base64.RawURLEncoding.EncodeToString([]byte(last.GroupName + "/" + last.Name))
			break
		}
		r, err := rawRecord(rows)
		if err != nil {
			return nil, err
		}
		cfg := r.Config
		item := scheduleSummary{Arn: scheduleARN(c, cfg.GroupName, cfg.Name), Name: cfg.Name, GroupName: cfg.GroupName, State: cfg.State,
			CreationDate: protocol.At(r.Created), LastModificationDate: protocol.At(r.Modified)}
		item.Target.Arn = cfg.Target.Arn
		out.Schedules = append(out.Schedules, item)
	}
	return out, rows.Err()
}
