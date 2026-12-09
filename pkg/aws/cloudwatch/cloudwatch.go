// Package cloudwatch serves CloudWatch metrics, alarms, and dashboards.
package cloudwatch

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const TargetPrefix = "GraniteServiceVersion20100801"
const retention = 15 * 24 * time.Hour

type responseHeaders struct{}

var schema = []string{`
CREATE TABLE cw_samples (
 region TEXT NOT NULL, namespace TEXT NOT NULL, name TEXT NOT NULL,
 dimensions TEXT NOT NULL, unit TEXT NOT NULL, ts INTEGER NOT NULL, data TEXT NOT NULL
);
CREATE INDEX cw_samples_lookup ON cw_samples(region, namespace, name, dimensions, ts);
CREATE INDEX cw_samples_expiry ON cw_samples(ts);
CREATE TABLE cw_objects (
 region TEXT NOT NULL, kind TEXT NOT NULL, name TEXT NOT NULL, data TEXT NOT NULL,
 PRIMARY KEY(region, kind, name)
);
CREATE TABLE cw_history (
 region TEXT NOT NULL, name TEXT NOT NULL, ts INTEGER NOT NULL, data TEXT NOT NULL
);
CREATE INDEX cw_history_lookup ON cw_history(region, name, ts);
CREATE TABLE cw_entities (region TEXT NOT NULL, namespace TEXT NOT NULL, ts INTEGER NOT NULL, data TEXT NOT NULL);
`}

type Service struct {
	state            string
	now              func() time.Time
	dbs              *awslocal.DBs
	table            *protocol.Table
	targets          *awslocal.Targets
	logs             awslocal.LogEventReader
	alarmMu          sync.Mutex
	streamMu         sync.Mutex
	tickMu           sync.Mutex
	lastSweep        time.Time
	scalingActionsMu sync.Mutex
	scalingActions   map[string]time.Time
}

func Open(stateDir string, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{state: stateDir, now: now, dbs: awslocal.NewDBs(stateDir, "cloudwatch", schema), table: protocol.NewTable("monitoring")}
	s.register()
	return s
}

func (s *Service) SetTargets(targets *awslocal.Targets) { s.targets = targets }
func (s *Service) Close() error                         { return s.dbs.Close() }
func (s *Service) Table() *protocol.Table               { return s.table }
func (s *Service) Handler() http.Handler {
	query := protocol.QueryHandler(s.table, "http://monitoring.amazonaws.com/doc/2010-08-01/")
	js := protocol.JSONHandler(s.table, TargetPrefix, "1.0")
	rpc := protocol.RPCv2CBORHandler(s.table, TargetPrefix)
	return protocol.CompressedRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(context.WithValue(r.Context(), responseHeaders{}, w.Header()))
		switch {
		case r.Header.Get("Smithy-Protocol") == "rpc-v2-cbor":
			rpc.ServeHTTP(w, r)
		case r.Header.Get("X-Amz-Target") != "":
			js.ServeHTTP(w, r)
		default:
			query.ServeHTTP(w, r)
		}
	}))
}

func (s *Service) database(ctx context.Context) (*sql.DB, string, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(c.Account)
	return db, c.Region, err
}

func ptr[T any](v T) *T { return &v }
func value[T any](p *T) (v T) {
	if p != nil {
		return *p
	}
	return v
}

type object[T any] struct {
	region, name string
	data         T
}

func objects[T any](ctx context.Context, db *sql.DB, region, kind string) ([]object[T], error) {
	rows, err := db.QueryContext(ctx, `SELECT region,name,data FROM cw_objects WHERE kind = ? AND (? = '' OR region = ?) ORDER BY region,name`, kind, region, region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []object[T]
	for rows.Next() {
		var item object[T]
		var data []byte
		if err := rows.Scan(&item.region, &item.name, &data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &item.data); err != nil {
			return nil, err
		}
		all = append(all, item)
	}
	return all, rows.Err()
}

func getObject[T any](ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, region, kind, name string) (out T, found bool, err error) {
	var data []byte
	err = db.QueryRowContext(ctx, `SELECT data FROM cw_objects WHERE region=? AND kind=? AND name=?`, region, kind, name).Scan(&data)
	if err == sql.ErrNoRows {
		return out, false, nil
	}
	if err != nil {
		return out, false, err
	}
	return out, true, json.Unmarshal(data, &out)
}

type executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func putObject(ctx context.Context, db executor, region, kind, name string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO cw_objects VALUES (?,?,?,?) ON CONFLICT DO UPDATE SET data=excluded.data`, region, kind, name, data)
	return err
}

func deleteObjects(ctx context.Context, db *sql.DB, region, kind string, names []string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, name := range names {
		if _, err := tx.ExecContext(ctx, `DELETE FROM cw_objects WHERE region=? AND kind=? AND name=?`, region, kind, name); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func page(token string, limit, total int) (int, int, string, error) {
	start := 0
	if token != "" {
		n, err := strconv.Atoi(token)
		if err != nil || n < 0 || n > total {
			return 0, 0, "", protocol.Errorf(400, "InvalidNextToken", "The next token is invalid.")
		}
		start = n
	}
	end := total
	next := ""
	if limit > 0 && limit < total-start {
		end = start + limit
		next = strconv.Itoa(end)
	}
	return start, end, next, nil
}
