// Package sqs emulates Amazon SQS: standard and FIFO queues, dead-letter
// redrive, long polling and message attributes. Current SDKs speak awsJson
// 1.0 (with the awsQuery error codes in x-amzn-query-error), older clients
// awsQuery, sometimes POSTing to the queue URL; Handler serves both and picks
// by the X-Amz-Target header.
//
// Queues and messages are SQLite rows per account. Every time-based rule
// (delays, visibility timeouts, retention, the FIFO deduplication window) is
// a comparison against the injected clock, so tests step the clock instead
// of waiting. Tick deletes expired messages and moves the ones that ran out
// of receives to their dead-letter queue; receiving does the same for its
// queue first, so the result never depends on when Tick last ran.
package sqs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// XMLNS is SQS's awsQuery namespace.
const XMLNS = "http://queue.amazonaws.com/doc/2012-11-05/"

// TargetPrefix is the X-Amz-Target prefix of the JSON protocol.
const TargetPrefix = "AmazonSQS"

var steps = []string{
	`CREATE TABLE sqs_queues (
		region TEXT NOT NULL,
		name TEXT NOT NULL,
		attrs TEXT NOT NULL,
		tags TEXT NOT NULL,
		created INTEGER NOT NULL,
		modified INTEGER NOT NULL,
		seq INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (region, name)
	)`,
	`CREATE TABLE sqs_messages (
		seq INTEGER PRIMARY KEY AUTOINCREMENT,
		id TEXT NOT NULL UNIQUE,
		region TEXT NOT NULL,
		queue TEXT NOT NULL,
		body TEXT NOT NULL,
		md5 TEXT NOT NULL,
		attrs TEXT NOT NULL,
		md5_attrs TEXT NOT NULL,
		trace TEXT NOT NULL DEFAULT '',
		sender TEXT NOT NULL,
		sent INTEGER NOT NULL,
		visible_at INTEGER NOT NULL,
		first_received INTEGER NOT NULL DEFAULT 0,
		receive_count INTEGER NOT NULL DEFAULT 0,
		handle TEXT NOT NULL DEFAULT '',
		group_id TEXT NOT NULL DEFAULT '',
		dedup_id TEXT NOT NULL DEFAULT '',
		fifo_seq TEXT NOT NULL DEFAULT '',
		dlq_source TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE INDEX sqs_messages_queue ON sqs_messages (region, queue, visible_at)`,
	`CREATE TABLE sqs_dedup (
		region TEXT NOT NULL,
		queue TEXT NOT NULL,
		key TEXT NOT NULL,
		message_id TEXT NOT NULL,
		fifo_seq TEXT NOT NULL,
		expires INTEGER NOT NULL,
		PRIMARY KEY (region, queue, key)
	)`,
	`CREATE TABLE sqs_attempts (
		region TEXT NOT NULL,
		queue TEXT NOT NULL,
		attempt TEXT NOT NULL,
		expires INTEGER NOT NULL,
		ids TEXT NOT NULL,
		PRIMARY KEY (region, queue, attempt)
	)`,
	`ALTER TABLE sqs_queues ADD COLUMN last_purge INTEGER`,
	`CREATE TABLE sqs_move_tasks (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		handle TEXT NOT NULL UNIQUE,
		region TEXT NOT NULL,
		queue TEXT NOT NULL,
		destination TEXT NOT NULL,
		rate INTEGER,
		started INTEGER NOT NULL,
		last_tick INTEGER NOT NULL,
		status TEXT NOT NULL,
		moved INTEGER NOT NULL DEFAULT 0,
		initial_count INTEGER NOT NULL,
		failure TEXT NOT NULL DEFAULT '',
		FOREIGN KEY (region, queue) REFERENCES sqs_queues (region, name) ON DELETE CASCADE
	)`,
	`CREATE INDEX sqs_move_tasks_source ON sqs_move_tasks (region, queue, id)`,
}

// Service is SQS.
type Service struct {
	endpoint func() string
	metrics  queueMetrics
	stateDir string
	dbs      *awslocal.DBs
	now      func() time.Time
	table    *protocol.Table
	wake     waker
}

// Open opens SQS's state.
func Open(stateDir string, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{stateDir: stateDir, dbs: awslocal.NewDBs(stateDir, "sqs", steps), now: now, table: protocol.NewTable("sqs")}
	s.wake.ch = make(chan struct{})
	s.registerQueues()
	s.registerMessages()
	return s
}

// Close closes the databases.
func (s *Service) Close() error { return s.dbs.Close() }

// Table is SQS's operations.
func (s *Service) Table() *protocol.Table { return s.table }

type baseKey struct{}

// Handler serves SQS: awsJson when X-Amz-Target is set, awsQuery otherwise.
// Queue URLs in responses use the Host the request came to.
func (s *Service) Handler() http.Handler {
	jsonH := protocol.JSONHandler(s.table, TargetPrefix, "1.0")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		r = r.WithContext(context.WithValue(r.Context(), baseKey{}, scheme+"://"+r.Host))
		if r.Header.Get("X-Amz-Target") != "" {
			jsonH.ServeHTTP(w, r)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 16<<20)
		if err := r.ParseForm(); err != nil {
			protocol.WriteQueryError(w, XMLNS, protocol.Errorf(http.StatusBadRequest, "MalformedQueryString", "Couldn't read the request: %v", err))
			return
		}
		form := r.Form
		// Older clients POST to the queue URL and leave QueueUrl out.
		if form.Get("QueueUrl") == "" && strings.Count(strings.Trim(r.URL.Path, "/"), "/") == 1 {
			form.Set("QueueUrl", r.URL.Path)
		}
		protocol.ServeQuery(w, r, s.table, XMLNS, form)
	})
}

// waker wakes long-polling receives when a message arrives.
type waker struct {
	mu sync.Mutex
	ch chan struct{}
}

func (w *waker) wait() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ch
}

func (w *waker) notify() {
	w.mu.Lock()
	defer w.mu.Unlock()
	close(w.ch)
	w.ch = make(chan struct{})
}

// queueRef names a queue: queues are per account and region.
type queueRef struct{ account, region, name string }

func (r queueRef) arn() string { return awslocal.MakeARN("sqs", r.region, r.account, r.name) }

func refFromARN(arn string) (queueRef, error) {
	a, err := awslocal.ParseARN(arn)
	if err != nil || a.Service != "sqs" || a.Resource == "" {
		return queueRef{}, errInvalidParam("%q isn't the ARN of an SQS queue.", arn)
	}
	return queueRef{a.Account, a.Region, a.Resource}, nil
}

// refFromURL resolves a queue URL: any host, then /account/name. The region
// is the caller's, since a URL doesn't carry it here.
func refFromURL(ctx context.Context, raw string) (queueRef, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return queueRef{}, qerr("InvalidAddress", "InvalidAddress", "The address %s is not valid for this endpoint.", raw)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 2 || !awslocal.ValidAccount(parts[0]) || parts[1] == "" {
		return queueRef{}, qerr("InvalidAddress", "InvalidAddress", "The address %s is not valid for this endpoint.", raw)
	}
	return queueRef{account: parts[0], region: protocol.CallerFrom(ctx).Region, name: parts[1]}, nil
}

// SetEndpoint supplies the edge URL for operations called through the table.
func (s *Service) SetEndpoint(endpoint func() string) { s.endpoint = endpoint }

func (s *Service) queueURL(ctx context.Context, ref queueRef) string {
	base, _ := ctx.Value(baseKey{}).(string)
	if base == "" && s.endpoint != nil {
		base = s.endpoint()
	}
	if base == "" {
		base = "http://localhost:4566"
	}
	return base + "/" + ref.account + "/" + ref.name
}

type queue struct {
	ref               queueRef
	attrs, tags       map[string]string
	created, modified int64 // unix seconds
	seq               int64 // FIFO sequence number counter
}

func (q *queue) fifo() bool { return strings.HasSuffix(q.ref.name, ".fifo") }

func (q *queue) eff() map[string]string { return effectiveAttrs(q.attrs, q.fifo()) }

func (q *queue) intAttr(name string) int {
	n, _ := strconv.Atoi(q.eff()[name])
	return n
}

type querier interface {
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
}

// loadQueue reads a queue, or returns QueueDoesNotExist.
func loadQueue(ctx context.Context, db querier, ref queueRef) (*queue, error) {
	q := &queue{ref: ref}
	var attrs, tags string
	err := db.QueryRowContext(ctx, `SELECT attrs, tags, created, modified, seq FROM sqs_queues WHERE region = ? AND name = ?`, ref.region, ref.name).
		Scan(&attrs, &tags, &q.created, &q.modified, &q.seq)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNoQueue()
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(attrs), &q.attrs); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(tags), &q.tags); err != nil {
		return nil, err
	}
	return q, nil
}

func (q *queue) save(ctx context.Context, tx *sql.Tx) error {
	attrs, _ := json.Marshal(q.attrs)
	tags, _ := json.Marshal(q.tags)
	_, err := tx.ExecContext(ctx, `UPDATE sqs_queues SET attrs = ?, tags = ?, modified = ?, seq = ? WHERE region = ? AND name = ?`,
		string(attrs), string(tags), q.modified, q.seq, q.ref.region, q.ref.name)
	return err
}

// inTx runs f in a transaction on an account's database.
func (s *Service) inTx(ctx context.Context, account string, f func(tx *sql.Tx) error) error {
	db, err := s.dbs.For(account)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := f(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// inQueue runs f in a transaction with the queue loaded.
func (s *Service) inQueue(ctx context.Context, ref queueRef, f func(tx *sql.Tx, q *queue) error) error {
	return s.inTx(ctx, ref.account, func(tx *sql.Tx) error {
		q, err := loadQueue(ctx, tx, ref)
		if err != nil {
			return err
		}
		return f(tx, q)
	})
}

func (s *Service) nowMs() int64 { return s.now().UnixMilli() }

// Tick sweeps queues before advancing redrive tasks so expired messages
// cannot be returned to a destination queue.
func (s *Service) Tick(ctx context.Context) {
	gaugeTime, emitGauges := s.gaugeTime()
	accounts, err := awslocal.ListAccounts(s.stateDir)
	if err != nil {
		return
	}
	for _, account := range accounts {
		db, err := s.dbs.For(account)
		if err != nil {
			continue
		}
		var refs []queueRef
		rows, err := db.QueryContext(ctx, `SELECT region, name FROM sqs_queues`)
		if err != nil {
			continue
		}
		for rows.Next() {
			r := queueRef{account: account}
			if rows.Scan(&r.region, &r.name) == nil {
				refs = append(refs, r)
			}
		}
		rows.Close()
		for _, ref := range refs {
			err := s.inQueue(ctx, ref, func(tx *sql.Tx, q *queue) error { return s.sweep(ctx, tx, q, s.nowMs()) })
			if err == nil && emitGauges {
				s.emitGauges(ctx, db, ref, gaugeTime)
			}
		}
		s.tickMoveTasks(ctx, account, db)
	}
}
