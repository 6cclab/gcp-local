// Package events emulates Amazon EventBridge (awsJson 1.1): event buses
// (the default bus exists in every account and region), rules matched by
// event pattern or fired on a schedule, targets with input transformation,
// and PutEvents. Matched events go to targets through awslocal.Targets; a
// bus is itself a target, and receives events other services send it.
package events

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// TargetPrefix is the X-Amz-Target prefix of EventBridge.
const TargetPrefix = "AWSEvents"

// DefaultBus is the bus every account and region has.
const DefaultBus = "default"

var steps = []string{
	// records holds buses, rules, targets, archives, connections and API
	// destinations as small JSON documents.
	`CREATE TABLE events_records (
		kind TEXT NOT NULL,
		region TEXT NOT NULL,
		parent TEXT NOT NULL,
		name TEXT NOT NULL,
		data TEXT NOT NULL,
		PRIMARY KEY (kind, region, parent, name)
	)`,
}

const (
	kindBus     = "bus"
	kindRule    = "rule"
	kindTarget  = "target"
	kindArchive = "archive"
	kindConn    = "connection"
	kindAPIDest = "api-destination"
)

// parentSep joins a bus and a rule into a target's parent: bus names may
// contain "/", so that can't be the separator.
const parentSep = "\n"

// Service is EventBridge.
type Service struct {
	dbs     *awslocal.DBs
	targets *awslocal.Targets
	state   string
	now     func() time.Time
	table   *protocol.Table
}

// Open opens the service's state. targets delivers events to rule targets.
func Open(stateDir string, targets *awslocal.Targets, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{
		dbs: awslocal.NewDBs(stateDir, "events", steps), targets: targets,
		state: stateDir, now: now, table: protocol.NewTable("events"),
	}
	s.registerBuses()
	s.registerRules()
	s.registerPut()
	s.registerMisc()
	s.registerConnections()
	return s
}

// Close closes the databases.
func (s *Service) Close() error { return s.dbs.Close() }

// Table is the service's operations.
func (s *Service) Table() *protocol.Table { return s.table }

// Handler serves EventBridge over awsJson 1.1.
func (s *Service) Handler() http.Handler {
	return protocol.JSONHandler(s.table, TargetPrefix, "1.1")
}

func (s *Service) db(account string) (*sql.DB, error) { return s.dbs.For(account) }

// --- errors ---

func validation(format string, args ...any) *protocol.Error {
	return protocol.Errorf(http.StatusBadRequest, "ValidationException", format, args...)
}

func notFound(format string, args ...any) *protocol.Error {
	return protocol.Errorf(http.StatusBadRequest, "ResourceNotFoundException", format, args...)
}

func alreadyExists(format string, args ...any) *protocol.Error {
	return protocol.Errorf(http.StatusBadRequest, "ResourceAlreadyExistsException", format, args...)
}

// --- records ---

type execer interface {
	ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
}

type querier interface {
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
}

func putRec(ctx context.Context, q execer, kind, region, parent, name string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `INSERT OR REPLACE INTO events_records (kind, region, parent, name, data) VALUES (?, ?, ?, ?, ?)`,
		kind, region, parent, name, string(data))
	return err
}

func getRec(ctx context.Context, q querier, kind, region, parent, name string, v any) (bool, error) {
	var data string
	err := q.QueryRowContext(ctx, `SELECT data FROM events_records WHERE kind = ? AND region = ? AND parent = ? AND name = ?`,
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
	res, err := q.ExecContext(ctx, `DELETE FROM events_records WHERE kind = ? AND region = ? AND parent = ? AND name = ?`, kind, region, parent, name)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

type row[T any] struct {
	Region, Parent, Name string
	V                    T
}

// listRecs returns a kind's records in name order. region "*" means every
// region (for the scheduler), parent "*" any parent.
func listRecs[T any](ctx context.Context, q querier, kind, region, parent string) ([]row[T], error) {
	query := `SELECT region, parent, name, data FROM events_records WHERE kind = ?`
	args := []any{kind}
	if region != "*" {
		query += ` AND region = ?`
		args = append(args, region)
	}
	if parent != "*" {
		query += ` AND parent = ?`
		args = append(args, parent)
	}
	rows, err := q.QueryContext(ctx, query+` ORDER BY region, parent, name`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []row[T]
	for rows.Next() {
		var r row[T]
		var data string
		if err := rows.Scan(&r.Region, &r.Parent, &r.Name, &data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(data), &r.V); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// --- paging ---

func page(token *string, limit *int32, def, max int) (start, n int, err error) {
	n = def
	if limit != nil {
		if *limit < 1 || int(*limit) > max {
			return 0, 0, validation("1 validation error detected: Value '%d' at 'limit' failed to satisfy constraint: Member must have value less than or equal to %d", *limit, max)
		}
		n = int(*limit)
	}
	if token != nil && *token != "" {
		start, err = strconv.Atoi(*token)
		if err != nil || start < 0 {
			return 0, 0, protocol.Errorf(http.StatusBadRequest, "InvalidNextTokenException", "The specified NextToken is invalid.")
		}
	}
	return start, n, nil
}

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

var (
	ruleNamePattern = regexp.MustCompile(`^[.\-_A-Za-z0-9]{1,64}$`)
	busNamePattern  = regexp.MustCompile(`^[/.\-_A-Za-z0-9]{1,256}$`)
)

// busName resolves an EventBusName: empty is the default bus, and an ARN
// stands for the bus it names.
func busName(v *string) string {
	if v == nil || *v == "" {
		return DefaultBus
	}
	if strings.HasPrefix(*v, "arn:") {
		if a, err := awslocal.ParseARN(*v); err == nil {
			if name, ok := strings.CutPrefix(a.Resource, "event-bus/"); ok {
				return name
			}
		}
	}
	return *v
}

func busARN(region, account, name string) string {
	return awslocal.MakeARN("events", region, account, "event-bus/"+name)
}

func ruleARN(region, account, bus, name string) string {
	if bus == DefaultBus {
		return awslocal.MakeARN("events", region, account, "rule/"+name)
	}
	return awslocal.MakeARN("events", region, account, "rule/"+bus+"/"+name)
}

func ruleParent(bus, rule string) string { return bus + parentSep + rule }

func ms(t time.Time) int64 { return t.UnixMilli() }

func tm(millis int64) *protocol.Time {
	if millis == 0 {
		return nil
	}
	return protocol.TimePtr(time.UnixMilli(millis))
}
