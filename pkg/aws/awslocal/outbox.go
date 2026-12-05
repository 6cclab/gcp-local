package awslocal

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

// Outbox exposes messages recorded by a local service within an account and region.
type Outbox interface {
	Messages(ctx context.Context, account, region string, filter MessageFilter) ([]OutboxMessage, error)
	ClearMessages(ctx context.Context, account, region string) error
}

// MessageFilter matches exact values. Empty fields match every value.
type MessageFilter struct {
	Service, Kind, To string
}

// OutboxMessage is one delivery to one destination.
type OutboxMessage struct {
	Service     string
	Kind        string
	ID          string
	Time        time.Time
	Source      string
	Destination string
	Subject     string
	Body        string
	Raw         []byte
	Attributes  map[string]string
}

// OutboxSchema is installed independently by each service.
func OutboxSchema(service string) string {
	return `CREATE TABLE ` + service + `_outbox (
		region TEXT NOT NULL, time INTEGER NOT NULL, kind TEXT NOT NULL,
		destination TEXT NOT NULL, message BLOB NOT NULL
	);
	CREATE INDEX ` + service + `_outbox_region_time ON ` + service + `_outbox(region, time DESC)`
}

// OutboxStore keeps records in the service's account databases.
type OutboxStore struct {
	DBs     *DBs
	Service string
}

// OutboxWriter allows a record to be written in the same transaction as a send.
type OutboxWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (s OutboxStore) Record(ctx context.Context, db OutboxWriter, region string, m OutboxMessage) error {
	m.Service = s.Service
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO `+s.Service+`_outbox VALUES (?, ?, ?, ?, ?)`, region, m.Time.UnixNano(), m.Kind, m.Destination, raw)
	return err
}

func (s OutboxStore) Messages(ctx context.Context, account, region string, filter MessageFilter) ([]OutboxMessage, error) {
	out := []OutboxMessage{}
	if filter.Service != "" && filter.Service != s.Service {
		return out, nil
	}
	db, err := s.DBs.For(account)
	if err != nil {
		return nil, err
	}
	query := `SELECT message FROM ` + s.Service + `_outbox WHERE region = ?`
	args := []any{region}
	if filter.Kind != "" {
		query += ` AND kind = ?`
		args = append(args, filter.Kind)
	}
	if filter.To != "" {
		query += ` AND destination = ?`
		args = append(args, filter.To)
	}
	rows, err := db.QueryContext(ctx, query+` ORDER BY time DESC, rowid DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		var m OutboxMessage
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s OutboxStore) ClearMessages(ctx context.Context, account, region string) error {
	db, err := s.DBs.For(account)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `DELETE FROM `+s.Service+`_outbox WHERE region = ?`, region)
	return err
}
