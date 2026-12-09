// Package elbv2 emulates Application and Network Load Balancers.
package elbv2

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/local"
)

//go:generate python3 -I genwire/main.py

const (
	Name  = "elasticloadbalancing"
	XMLNS = "http://elasticloadbalancing.amazonaws.com/doc/2015-12-01/"
)

type Lambda interface {
	Invoke(context.Context, string, []byte) ([]byte, string, error)
}

type Options struct {
	Certificate func(protocol.Caller, string) (*tls.Certificate, error)
	Objects     interface {
		PutObject(context.Context, string, string, string, string, []byte) error
		GetObject(context.Context, string, string, string, string, string) ([]byte, error)
	}

	Instances InstanceResolver
	Pick      func(int) int
	Lambda    Lambda
	Targets   *awslocal.Targets
	Cognito   Cognito
	PortBase  int
}

type Service struct {
	dir          string
	now          func() time.Time
	opts         Options
	dbs          *awslocal.DBs
	table        *protocol.Table
	mu           sync.Mutex
	closed       bool
	listeners    map[string]*socket
	authFlows    map[string]authFlow
	authSessions map[string]authSession
	authKey      [32]byte
	claimKey     *ecdsa.PrivateKey
	keyID        string
	roundRobin   map[string]uint64
	logMu        sync.Mutex
	accessLogs   map[logBatch]*logBuffer
}

type fields map[string]any

func (d fields) str(k string) string { v, _ := d[k].(string); return v }
func (d fields) num(k string) int    { v, _ := d[k].(float64); return int(v) }
func (d fields) flag(k string) bool  { v, _ := d[k].(bool); return v }
func (d fields) list(k string) []any { v, _ := d[k].([]any); return v }
func (d fields) obj(k string) fields {
	switch v := d[k].(type) {
	case fields:
		return v
	case map[string]any:
		return v
	}
	return nil
}
func (d fields) defaults(values fields) {
	for k, v := range values {
		if _, ok := d[k]; !ok {
			d[k] = v
		}
	}
}

func convert(from, to any) error {
	data, err := json.Marshal(from)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, to)
}

type resource struct {
	Kind, ARN, Parent, Name string
	Data                    fields
	Tags, Attributes        map[string]string
	Targets                 []*target
	LocalPort               int
}

type target struct {
	Owner               string
	BackendHost         string
	BackendPort         int
	Host                string `json:"-"`
	Description         TargetDescription
	State, Reason       string
	Registration        string
	Next, DrainUntil    time.Time
	Successes, Failures int
}

type resources map[string]*resource

type session struct {
	*Service
	ctx context.Context
	protocol.Caller
	items resources
}

func Open(dir string, now func() time.Time, options ...Options) *Service {
	if now == nil {
		now = time.Now
	}
	var opts Options
	if len(options) != 0 {
		opts = options[0]
	}
	if opts.Pick == nil {
		opts.Pick = mathrand.IntN
	}
	s := &Service{
		dir: dir, now: now, opts: opts, table: protocol.NewTable(Name),
		dbs:       awslocal.NewDBs(dir, Name, []string{`CREATE TABLE elbv2_regions (region TEXT PRIMARY KEY, state BLOB NOT NULL)`}),
		listeners: make(map[string]*socket), roundRobin: make(map[string]uint64), authFlows: make(map[string]authFlow), authSessions: make(map[string]authSession),
	}
	rand.Read(s.authKey[:])
	s.claimKey, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	s.keyID = id()
	s.table.NamedEmptyResults = true
	s.register()
	return s
}

func (s *Service) Table() *protocol.Table { return s.table }
func (s *Service) Handler() http.Handler  { return protocol.QueryHandler(s.table, XMLNS) }

func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for arn := range s.listeners {
		s.stop(arn)
	}
	return s.dbs.Close()
}

func load(ctx context.Context, db *sql.DB, region string) (resources, error) {
	items := make(resources)
	var raw []byte
	err := db.QueryRowContext(ctx, `SELECT state FROM elbv2_regions WHERE region=?`, region).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return items, nil
	}
	if err != nil {
		return nil, err
	}
	return items, json.Unmarshal(raw, &items)
}

func save(ctx context.Context, db *sql.DB, region string, items resources) error {
	raw, err := json.Marshal(items)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO elbv2_regions VALUES (?,?) ON CONFLICT(region) DO UPDATE SET state=excluded.state`, region, raw)
	return err
}

func register[I, O any](s *Service, operation string) {
	protocol.Register(s.table, operation, func(ctx context.Context, in *I) (*O, error) {
		var data fields
		if err := convert(in, &data); err != nil {
			return nil, err
		}
		caller := protocol.CallerFrom(ctx)
		if !awslocal.ValidRegion(caller.Region) {
			return nil, invalid("Invalid region: %s", caller.Region)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed {
			return nil, net.ErrClosed
		}
		db, err := s.dbs.For(caller.Account)
		if err != nil {
			return nil, err
		}
		items, err := load(ctx, db, caller.Region)
		if err != nil {
			return nil, err
		}
		q := session{s, ctx, caller, items}
		out, err := q.call(operation, data)
		if err != nil {
			return nil, err
		}
		result := new(O)
		if err := convert(out, result); err != nil {
			return nil, err
		}
		if isRead(operation) {
			return result, nil
		}
		if err := q.syncSockets(db); err != nil {
			return nil, err
		}
		return result, nil
	})
}

func (q session) syncSockets(db *sql.DB) error {
	pending := map[string]net.Listener{}
	defer func() {
		for _, ln := range pending {
			ln.Close()
		}
	}()
	for _, r := range q.items.sorted("Listener") {
		if q.listeners[r.ARN] != nil {
			continue
		}
		ln, port, err := local.ListenPort("127.0.0.1", r.LocalPort, q.opts.PortBase)
		if err != nil {
			return err
		}
		r.LocalPort = port
		pending[r.ARN] = ln
	}
	if err := save(q.ctx, db, q.Region, q.items); err != nil {
		return err
	}
	for arn := range q.roundRobin {
		if a, err := awslocal.ParseARN(arn); err == nil && a.Account == q.Account && a.Region == q.Region && q.items[arn] == nil {
			delete(q.roundRobin, arn)
		}
	}
	for arn, run := range q.listeners {
		if run.account == q.Account && run.region == q.Region && q.items[arn] == nil {
			q.stop(arn)
		} else if item := q.items[arn]; item != nil {
			run.scheme = strings.ToLower(item.Data.str("Protocol"))
			run.secure.Store(secure(item.Data.str("Protocol")))
		}
	}
	for arn, ln := range pending {
		q.start(q.items[arn], ln)
		delete(pending, arn)
	}
	return nil
}

// Restore reopens listeners recorded in the account databases.
func (s *Service) Restore(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.eachRegion(ctx, func(q session, db *sql.DB) error {
		return q.syncSockets(db)
	})
}

func (s *Service) eachRegion(ctx context.Context, visit func(session, *sql.DB) error) error {
	accounts, err := awslocal.ListAccounts(s.dir)
	if err != nil {
		return err
	}
	for _, account := range accounts {
		db, err := s.dbs.For(account)
		if err != nil {
			return err
		}
		rows, err := db.QueryContext(ctx, `SELECT region,state FROM elbv2_regions ORDER BY region`)
		if err != nil {
			return err
		}
		var sessions []session
		for rows.Next() {
			var region string
			var raw []byte
			if err := rows.Scan(&region, &raw); err != nil {
				rows.Close()
				return err
			}
			var items resources
			if err := json.Unmarshal(raw, &items); err != nil {
				rows.Close()
				return err
			}
			sessions = append(sessions, session{s, ctx, protocol.Caller{Account: account, Region: region}, items})
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		for _, q := range sessions {
			if err := visit(q, db); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) report(err error) {
	if err != nil {
		log.Printf("elbv2: %v", err)
	}
}

func (items resources) sorted(kind string) []*resource {
	var result []*resource
	for _, v := range items {
		if kind == "" || v.Kind == kind {
			result = append(result, v)
		}
	}
	slices.SortFunc(result, func(a, b *resource) int { return compare(a.ARN, b.ARN) })
	return result
}

func id() string { var b [16]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }
