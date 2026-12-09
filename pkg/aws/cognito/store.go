package cognito

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

var steps = []string{
	// Everything that isn't a user: pools, clients, groups, resource servers,
	// domains, identity providers, identity pools and identities, as JSON by
	// pool (or identity pool) ID, kind and key.
	`CREATE TABLE cognito_objects (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		pool_id TEXT NOT NULL,
		kind TEXT NOT NULL,
		key TEXT NOT NULL,
		data BLOB NOT NULL,
		UNIQUE (pool_id, kind, key)
	)`,
	`CREATE INDEX cognito_objects_by_key ON cognito_objects (kind, key)`,
	`CREATE TABLE cognito_users (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		pool_id TEXT NOT NULL,
		username TEXT NOT NULL,
		data BLOB NOT NULL,
		UNIQUE (pool_id, username)
	)`,
	`CREATE TABLE cognito_members (
		pool_id TEXT NOT NULL,
		group_name TEXT NOT NULL,
		username TEXT NOT NULL,
		PRIMARY KEY (pool_id, group_name, username)
	)`,
	`CREATE TABLE cognito_tokens (
		token TEXT PRIMARY KEY,
		pool_id TEXT NOT NULL,
		client_id TEXT NOT NULL,
		username TEXT NOT NULL,
		origin_jti TEXT NOT NULL,
		auth_time INTEGER NOT NULL,
		expires INTEGER NOT NULL,
		revoked INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE INDEX cognito_tokens_by_user ON cognito_tokens (pool_id, username)`,
	`CREATE INDEX cognito_tokens_by_origin ON cognito_tokens (origin_jti)`,
	`CREATE TABLE cognito_sessions (
		session TEXT PRIMARY KEY,
		pool_id TEXT NOT NULL,
		data BLOB NOT NULL,
		expires INTEGER NOT NULL
	)`,
	awslocal.OutboxSchema("cognito"),
	`ALTER TABLE cognito_tokens ADD COLUMN oauth_scope TEXT`,
}

type queryer interface {
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
	ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
}

// putObj creates or replaces an object, keeping its place in listings.
func putObj(ctx context.Context, db queryer, pool, kind, key string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO cognito_objects (pool_id, kind, key, data) VALUES (?, ?, ?, ?)
		ON CONFLICT (pool_id, kind, key) DO UPDATE SET data = excluded.data`, pool, kind, key, data)
	return err
}

// getObj returns an object, or nil when there is none.
func getObj[T any](ctx context.Context, db queryer, pool, kind, key string) (*T, error) {
	var data []byte
	err := db.QueryRowContext(ctx, `SELECT data FROM cognito_objects WHERE pool_id = ? AND kind = ? AND key = ?`, pool, kind, key).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	v := new(T)
	return v, json.Unmarshal(data, v)
}

func delObj(ctx context.Context, db queryer, pool, kind, key string) error {
	_, err := db.ExecContext(ctx, `DELETE FROM cognito_objects WHERE pool_id = ? AND kind = ? AND key = ?`, pool, kind, key)
	return err
}

// listObjs returns a kind's objects in creation order. An empty pool lists
// every pool's.
func listObjs[T any](ctx context.Context, db queryer, pool, kind string) ([]T, error) {
	q, args := `SELECT data FROM cognito_objects WHERE kind = ? ORDER BY id`, []any{kind}
	if pool != "" {
		q, args = `SELECT data FROM cognito_objects WHERE kind = ? AND pool_id = ? ORDER BY id`, []any{kind, pool}
	}
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var data []byte
		var v T
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// findObj finds an object by kind and key in any pool, returning the pool.
func findObj[T any](ctx context.Context, db queryer, kind, key string) (*T, string, error) {
	var data []byte
	var pool string
	err := db.QueryRowContext(ctx, `SELECT pool_id, data FROM cognito_objects WHERE kind = ? AND key = ?`, kind, key).Scan(&pool, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	v := new(T)
	return v, pool, json.Unmarshal(data, v)
}

// paginate returns one page of items. A token is the offset to start at;
// callers treat it as opaque.
func paginate[T any](items []T, limit int, token string) (page []T, next string, err error) {
	start := 0
	if token != "" {
		raw, derr := base64.RawURLEncoding.DecodeString(token)
		n, nerr := strconv.Atoi(string(raw))
		if derr != nil || nerr != nil || n < 0 || n > len(items) {
			return nil, "", invalidParam("Invalid pagination token.")
		}
		start = n
	}
	if limit <= 0 {
		limit = 60
	}
	end := min(start+limit, len(items))
	if end < len(items) {
		next = base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(end)))
	}
	return items[start:end], next, nil
}
