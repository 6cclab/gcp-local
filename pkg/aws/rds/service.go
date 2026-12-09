// Package rds emulates RDS using persistent database containers.
package rds

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/local"
)

//go:generate python3 genwire/main.py

const XMLNS = "http://rds.amazonaws.com/doc/2014-10-31/"

var schema = []string{`CREATE TABLE rds_resources (
 region TEXT NOT NULL, kind TEXT NOT NULL, name TEXT NOT NULL, state BLOB NOT NULL,
 PRIMARY KEY (region, kind, name)
)`}

type fields map[string]any

func (f fields) str(key string) string {
	value, _ := f[key].(string)
	return value
}

func (f fields) flag(key string) bool {
	value, _ := f[key].(bool)
	return value
}

func (f fields) number(key string) int {
	switch value := f[key].(type) {
	case float64:
		return int(value)
	case int:
		return value
	}
	return 0
}

type resource struct {
	Region, Kind, Name     string
	Data                   fields
	Password, Status, Next string
	Pending                fields
	Due                    time.Time
	Port                   int
	Created                time.Time
	Maintenance            time.Time
}

var identifiers = map[string]string{
	"db": "DBInstanceIdentifier", "cluster": "DBClusterIdentifier",
	"snapshot": "DBSnapshotIdentifier", "cluster-snapshot": "DBClusterSnapshotIdentifier",
	"pg": "DBParameterGroupName", "cluster-pg": "DBClusterParameterGroupName",
	"subgrp": "DBSubnetGroupName", "og": "OptionGroupName",
}

var faults = map[string]string{
	"db": "DBInstance", "cluster": "DBCluster", "snapshot": "DBSnapshot",
	"cluster-snapshot": "DBClusterSnapshot", "pg": "DBParameterGroup",
	"cluster-pg": "DBParameterGroup", "subgrp": "DBSubnetGroup", "og": "OptionGroup",
}

func (r *resource) arn(account string) string {
	return "arn:aws:rds:" + r.Region + ":" + account + ":" + r.Kind + ":" + r.Name
}

func identifier(name string) string {
	if strings.HasPrefix(name, "arn:") {
		name = name[strings.LastIndexByte(name, ':')+1:]
	}
	return strings.ToLower(name)
}

func notFound(kind, name string) error {
	return protocol.Errorf(404, faultCode(kind, "NotFound"), "%s %s not found.", faults[kind], name)
}

func exists(kind, name string) error {
	return protocol.Errorf(400, faultCode(kind, "AlreadyExists"), "%s %s already exists.", faults[kind], name)
}

func faultCode(kind, suffix string) string {
	switch kind {
	case "cluster", "cluster-snapshot", "og":
		suffix += "Fault"
	case "subgrp":
		if suffix == "NotFound" {
			suffix += "Fault"
		}
	}
	return faults[kind] + suffix
}

func invalid(message string, args ...any) error {
	return protocol.Errorf(400, "InvalidParameterCombination", message, args...)
}

// Options configures the database runtime.
type Options struct {
	Runtime     containers.Runtime
	Credentials *awslocal.Credentials
	// Dial overrides the admin probe in tests.
	Dial func(context.Context, string, string, string, string) (*sql.DB, error)
}

type Service struct {
	mu                 sync.Mutex
	stateDir, stateKey string
	dbs                *awslocal.DBs
	now                func() time.Time
	opts               Options
	table              *protocol.Table
	runs               map[string]*server
	connect            atomic.Pointer[ConnectAuthorizer]
}

func Open(stateDir string, now func() time.Time, opts Options) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{stateDir: stateDir, stateKey: local.StateKey(stateDir), dbs: awslocal.NewDBs(stateDir, "rds", schema), now: now, opts: opts, table: protocol.NewTable("rds"), runs: make(map[string]*server)}
	s.table.NamedEmptyResults = true
	s.register()
	return s
}

func (s *Service) Table() *protocol.Table { return s.table }
func (s *Service) Handler() http.Handler  { return protocol.QueryHandler(s.table, XMLNS) }

func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, run := range s.runs {
		run.close()
	}
	var err error
	if s.opts.Runtime != nil && len(s.runs) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		err = s.opts.Runtime.StopAll(ctx, s.labels())
	}
	return errors.Join(err, s.dbs.Close())
}

type session struct {
	*Service
	ctx             context.Context
	account, region string
	db              *sql.DB
}

func register[I, O any](s *Service, op string) {
	protocol.Register(s.table, op, func(ctx context.Context, in *I) (*O, error) {
		var data fields
		if err := convert(in, &data); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		caller := protocol.CallerFrom(ctx)
		if !awslocal.ValidRegion(caller.Region) {
			return nil, invalid("Invalid region: %s.", caller.Region)
		}
		db, err := s.dbs.For(caller.Account)
		if err != nil {
			return nil, err
		}
		request := session{s, ctx, caller.Account, caller.Region, db}
		if err := request.advance(); err != nil {
			return nil, err
		}
		out, err := request.call(op, data)
		if err != nil {
			return nil, err
		}
		result := new(O)
		return result, convert(out, result)
	})
}

func convert(from, to any) error {
	raw, err := json.Marshal(from)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, to)
}

func (q session) get(kind, name string) (*resource, error) {
	if strings.HasPrefix(name, "arn:") && name != ("arn:aws:rds:"+q.region+":"+q.account+":"+kind+":"+identifier(name)) {
		return nil, notFound(kind, name)
	}
	name = identifier(name)
	var raw []byte
	err := q.db.QueryRowContext(q.ctx, `SELECT state FROM rds_resources WHERE region=? AND kind=? AND name=?`, q.region, kind, name).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound(kind, name)
	}
	if err != nil {
		return nil, err
	}
	r := new(resource)
	return r, json.Unmarshal(raw, r)
}

func (q session) resources(kind string) ([]*resource, error) {
	rows, err := q.db.QueryContext(q.ctx, `SELECT state FROM rds_resources WHERE (region=? OR ?='') AND (kind=? OR ?='') ORDER BY kind,name`, q.region, q.region, kind, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*resource
	for rows.Next() {
		var raw []byte
		r := new(resource)
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (q session) save(r *resource) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = q.db.ExecContext(q.ctx, `INSERT INTO rds_resources(region,kind,name,state) VALUES (?,?,?,?)
 ON CONFLICT(region,kind,name) DO UPDATE SET state=excluded.state`, r.Region, r.Kind, r.Name, raw)
	return err
}

func (q session) erase(r *resource) error {
	_, err := q.db.ExecContext(q.ctx, `DELETE FROM rds_resources WHERE region=? AND kind=? AND name=?`, r.Region, r.Kind, r.Name)
	return err
}

func (s *Service) Tick(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	accounts, err := awslocal.ListAccounts(s.stateDir)
	if err != nil {
		log.Printf("rds: %v", err)
		return
	}
	for _, account := range accounts {
		db, err := s.dbs.For(account)
		if err == nil {
			err = (session{s, ctx, account, "", db}).advance()
		}
		if err != nil {
			log.Printf("rds: %s: %v", account, err)
		}
	}
}

func (q session) advance() error {
	rows, err := q.resources("")
	if err != nil {
		return err
	}
	for _, r := range rows {
		region := q
		region.region = r.Region
		if err := region.advanceResource(r); err != nil {
			log.Printf("rds: %s: %v", r.arn(q.account), err)
		}
	}
	return nil
}

func (q session) dir(r *resource) string {
	return filepath.Join(awslocal.AccountDir(q.stateDir, q.account), "rds", r.Region, r.Kind, r.Name)
}
