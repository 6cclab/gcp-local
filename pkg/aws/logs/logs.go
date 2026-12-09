// Package logs emulates CloudWatch Logs (awsJson 1.1): log groups and
// streams, events with filtering and Logs Insights queries, retention
// enforced on the clock, subscription filters that deliver to Lambda and
// Firehose, and the stored settings (metric filters, tags, resource
// policies). Lambda writes its output here through Service.Write.
package logs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// TargetPrefix is the X-Amz-Target prefix of CloudWatch Logs.
const TargetPrefix = "Logs_20140328"

var steps = []string{
	// records holds everything that is a small JSON document: groups,
	// streams, metric and subscription filters, resource policies, queries.
	`CREATE TABLE logs_records (
		kind TEXT NOT NULL,
		region TEXT NOT NULL,
		parent TEXT NOT NULL,
		name TEXT NOT NULL,
		data TEXT NOT NULL,
		PRIMARY KEY (kind, region, parent, name)
	)`,
	`CREATE TABLE logs_events (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		region TEXT NOT NULL,
		grp TEXT NOT NULL,
		stream TEXT NOT NULL,
		ts INTEGER NOT NULL,
		ingest INTEGER NOT NULL,
		msg TEXT NOT NULL
	)`,
	`CREATE INDEX logs_events_by_group ON logs_events (region, grp, ts, id)`,
	`CREATE INDEX logs_events_by_stream ON logs_events (region, grp, stream, ts, id)`,
	`CREATE TABLE logs_metric_minutes (
		region TEXT NOT NULL,
		grp TEXT NOT NULL,
		filter TEXT NOT NULL,
		namespace TEXT NOT NULL,
		name TEXT NOT NULL,
		unit TEXT NOT NULL,
		minute INTEGER NOT NULL,
		value REAL NOT NULL,
		matched INTEGER NOT NULL,
		PRIMARY KEY (region, grp, filter, namespace, name, unit, minute)
	);
	CREATE INDEX logs_metric_minutes_time ON logs_metric_minutes (minute)`,
}

const (
	kindGroup  = "group"
	kindStream = "stream"
	kindMetric = "metric-filter"
	kindSub    = "subscription-filter"
	kindPolicy = "policy"
	kindQuery  = "query"
)

// Event is a log event written through the Go API.
type Event struct {
	Timestamp time.Time
	Message   string
}

// Service is CloudWatch Logs.
type Service struct {
	metricSink awslocal.MetricSink
	dbs        *awslocal.DBs
	targets    *awslocal.Targets
	state      string
	now        func() time.Time
	table      *protocol.Table

	mu        sync.Mutex
	lastSweep time.Time
}

// Open opens the service's state. targets delivers subscription filter
// events; it may be nil when nothing receives them.
func Open(stateDir string, targets *awslocal.Targets, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{
		dbs: awslocal.NewDBs(stateDir, "logs", steps), targets: targets,
		state: stateDir, now: now, table: protocol.NewTable("logs"),
	}
	s.registerGroups()
	s.registerStreams()
	s.registerEvents()
	s.registerFilters()
	s.registerMisc()
	return s
}

// Close closes the databases.
func (s *Service) Close() error { return s.dbs.Close() }

// Table is the service's operations.
func (s *Service) Table() *protocol.Table { return s.table }

// Handler serves CloudWatch Logs over awsJson 1.1.
func (s *Service) Handler() http.Handler {
	return protocol.JSONHandler(s.table, TargetPrefix, "1.1")
}

func (s *Service) db(account string) (*sql.DB, error) { return s.dbs.For(account) }

func (s *Service) nowMillis() int64 { return s.now().UnixMilli() }

// --- errors, as CloudWatch Logs names them ---

func notFound(what string) *protocol.Error {
	return protocol.Errorf(http.StatusBadRequest, "ResourceNotFoundException", "The specified %s does not exist.", what)
}

func exists(what string) *protocol.Error {
	return protocol.Errorf(http.StatusBadRequest, "ResourceAlreadyExistsException", "The specified %s already exists", what)
}

func invalid(format string, args ...any) *protocol.Error {
	return protocol.Errorf(http.StatusBadRequest, "InvalidParameterException", format, args...)
}

// --- records ---

func putRec(ctx context.Context, q execer, kind, region, parent, name string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `INSERT OR REPLACE INTO logs_records (kind, region, parent, name, data) VALUES (?, ?, ?, ?, ?)`,
		kind, region, parent, name, string(data))
	return err
}

func getRec(ctx context.Context, q querier, kind, region, parent, name string, v any) (bool, error) {
	var data string
	err := q.QueryRowContext(ctx, `SELECT data FROM logs_records WHERE kind = ? AND region = ? AND parent = ? AND name = ?`,
		kind, region, parent, name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal([]byte(data), v)
}

func delRec(ctx context.Context, q execer, kind, region, parent, name string) (bool, error) {
	res, err := q.ExecContext(ctx, `DELETE FROM logs_records WHERE kind = ? AND region = ? AND parent = ? AND name = ?`, kind, region, parent, name)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

type row[T any] struct {
	Parent, Name string
	V            T
}

// listRecs returns a kind's records in name order; parent "*" means any.
func listRecs[T any](ctx context.Context, q querier, kind, region, parent string) ([]row[T], error) {
	query := `SELECT parent, name, data FROM logs_records WHERE kind = ? AND region = ?`
	args := []any{kind, region}
	if parent != "*" {
		query += ` AND parent = ?`
		args = append(args, parent)
	}
	rows, err := q.QueryContext(ctx, query+` ORDER BY parent, name`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []row[T]
	for rows.Next() {
		var parent, name, data string
		if err := rows.Scan(&parent, &name, &data); err != nil {
			return nil, err
		}
		var v T
		if err := json.Unmarshal([]byte(data), &v); err != nil {
			return nil, err
		}
		out = append(out, row[T]{parent, name, v})
	}
	return out, rows.Err()
}

type execer interface {
	ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
}

type querier interface {
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
}

// --- paging ---

// page reads NextToken (an offset) and the limit.
func page(token *string, limit *int32, def, max int) (start, n int, err error) {
	n = def
	if limit != nil {
		if *limit < 1 || int(*limit) > max {
			return 0, 0, invalid("1 validation error detected: Value '%d' at 'limit' failed to satisfy constraint: Member must have value less than or equal to %d and greater than or equal to 1", *limit, max)
		}
		n = int(*limit)
	}
	if token != nil && *token != "" {
		start, err = strconv.Atoi(*token)
		if err != nil || start < 0 {
			return 0, 0, invalid("The specified nextToken is invalid.")
		}
	}
	return start, n, nil
}

// slice cuts all to the page and returns the next token, nil on the last page.
func slice[T any](all []T, start, n int) ([]T, *string) {
	if start > len(all) {
		start = len(all)
	}
	end := start + n
	if end >= len(all) {
		return all[start:], nil
	}
	next := strconv.Itoa(end)
	return all[start:end], &next
}

// --- names and ARNs ---

var groupNamePattern = regexp.MustCompile(`^[.\-_/#A-Za-z0-9]+$`)

func checkGroupName(name string) error {
	if name == "" || len(name) > 512 || !groupNamePattern.MatchString(name) {
		return invalid("1 validation error detected: Value '%s' at 'logGroupName' failed to satisfy constraint: Member must satisfy regular expression pattern: [\\.\\-_/#A-Za-z0-9]+", name)
	}
	return nil
}

func checkStreamName(name string) error {
	if name == "" || len(name) > 512 || strings.ContainsAny(name, ":*") {
		return invalid("1 validation error detected: Value '%s' at 'logStreamName' failed to satisfy constraint: Member must satisfy regular expression pattern: [^:*]*", name)
	}
	return nil
}

func groupARN(region, account, name string) string {
	return awslocal.MakeARN("logs", region, account, "log-group:"+name)
}

// groupFrom resolves logGroupName or logGroupIdentifier (a name or an ARN).
func groupFrom(name, identifier *string) (string, error) {
	v := ""
	switch {
	case name != nil && *name != "":
		v = *name
	case identifier != nil && *identifier != "":
		v = *identifier
	default:
		return "", invalid("Either logGroupName or logGroupIdentifier must be specified.")
	}
	if strings.HasPrefix(v, "arn:") {
		return groupNameFromARN(v)
	}
	return v, nil
}

func groupNameFromARN(arn string) (string, error) {
	a, err := awslocal.ParseARN(arn)
	if err != nil || a.Service != "logs" || !strings.HasPrefix(a.Resource, "log-group:") {
		return "", invalid("%q isn't a log group ARN.", arn)
	}
	return strings.TrimSuffix(strings.TrimPrefix(a.Resource, "log-group:"), ":*"), nil
}

// --- group and stream records ---

type groupRec struct {
	Created    int64             `json:"created"`
	Retention  *int32            `json:"retention,omitempty"`
	KmsKeyID   string            `json:"kmsKeyId,omitempty"`
	Class      string            `json:"class,omitempty"`
	Protection bool              `json:"protection,omitempty"`
	Tags       map[string]string `json:"tags,omitempty"`
}

type streamRec struct {
	Created     int64 `json:"created"`
	First       int64 `json:"first,omitempty"`
	Last        int64 `json:"last,omitempty"`
	LastIngest  int64 `json:"lastIngest,omitempty"`
	StoredBytes int64 `json:"storedBytes,omitempty"`
	Sequence    int64 `json:"sequence,omitempty"`
}

func (s *Service) requireGroup(ctx context.Context, q querier, region, name string) (groupRec, error) {
	var g groupRec
	ok, err := getRec(ctx, q, kindGroup, region, "", name, &g)
	if err != nil {
		return g, err
	}
	if !ok {
		return g, notFound("log group")
	}
	return g, nil
}

// ensureStream creates the group and stream if they're missing: the Go API
// writes without asking for them first.
func (s *Service) ensure(ctx context.Context, db *sql.DB, region, group, stream string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var g groupRec
	if ok, err := getRec(ctx, tx, kindGroup, region, "", group, &g); err != nil {
		return err
	} else if !ok {
		if err := putRec(ctx, tx, kindGroup, region, "", group, groupRec{Created: s.nowMillis(), Class: "STANDARD"}); err != nil {
			return err
		}
	}
	var st streamRec
	if ok, err := getRec(ctx, tx, kindStream, region, group, stream, &st); err != nil {
		return err
	} else if !ok {
		if err := putRec(ctx, tx, kindStream, region, group, stream, streamRec{Created: s.nowMillis()}); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Write puts events in a stream, creating the group and stream when they
// don't exist. Lambda writes a function's output this way. Events outside
// CloudWatch's accepted window (older than 14 days, more than 2 hours ahead)
// are dropped, as PutLogEvents drops them.
func (s *Service) Write(ctx context.Context, account, region, group, stream string, events []Event) error {
	if err := checkGroupName(group); err != nil {
		return err
	}
	if err := checkStreamName(stream); err != nil {
		return err
	}
	db, err := s.db(account)
	if err != nil {
		return err
	}
	if err := s.ensure(ctx, db, region, group, stream); err != nil {
		return err
	}
	in := make([]inputEvent, len(events))
	for i, e := range events {
		in[i] = inputEvent{Timestamp: e.Timestamp.UnixMilli(), Message: e.Message}
	}
	sortEvents(in)
	_, err = s.put(ctx, account, region, group, stream, in)
	return err
}
