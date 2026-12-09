// Package route53 implements the global Route 53 API and authoritative DNS.
package route53

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"

	"github.com/google/uuid"
)

const (
	PathPrefix  = "/2013-04-01/"
	namespace   = "https://route53.amazonaws.com/doc/2013-04-01/"
	changeDelay = time.Second
)

type Service struct {
	mu       sync.Mutex
	dbs      *awslocal.DBs
	stateDir string
	now      func() time.Time
	table    *protocol.Table
	mux      *http.ServeMux

	region       string
	random       func(int64) int64
	metricSink   awslocal.MetricSink
	resolveAlias func(account string, target AliasTarget, typ string) []string
}

func Open(stateDir string, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{
		stateDir: stateDir, now: now, table: protocol.NewTable("route53"), mux: http.NewServeMux(),
		dbs: awslocal.NewDBs(stateDir, "route53", []string{
			"CREATE TABLE route53_state (id INTEGER PRIMARY KEY CHECK (id = 1), document BLOB NOT NULL)",
		}),
		region: awslocal.DefaultRegion, random: rand.Int64N,
	}
	s.register()
	return s
}

func (s *Service) Handler() http.Handler  { return s.mux }
func (s *Service) Table() *protocol.Table { return s.table }
func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dbs.Close()
}

func (s *Service) SetDefaultRegion(region string)         { s.region = region }
func (s *Service) SetRandom(random func(int64) int64)     { s.random = random }
func (s *Service) SetMetricSink(sink awslocal.MetricSink) { s.metricSink = sink }
func (s *Service) SetAliasResolver(resolve func(account string, target AliasTarget, typ string) []string) {
	s.resolveAlias = resolve
}

type zoneState struct {
	Zone       HostedZone
	VPCs       []VPC
	Delegation DelegationSet
	Records    []ResourceRecordSet
	DNSSEC     bool
	Keys       map[string]KeySigningKey
}

type accountState struct {
	Zones       map[string]*zoneState
	Changes     map[string]ChangeInfo
	Delegations map[string]DelegationSet
	Health      map[string]*healthState
	HealthRefs  map[string]bool
	Tags        map[string]map[string]string
	Logs        map[string]QueryLoggingConfig
	Policies    map[string][]TrafficPolicy
	Instances   map[string]TrafficPolicyInstance
}

type stateReader interface {
	QueryRow(string, ...any) *sql.Row
}

func readState(db stateReader) (*accountState, error) {
	state := &accountState{
		Zones: map[string]*zoneState{}, Changes: map[string]ChangeInfo{},
		Delegations: map[string]DelegationSet{}, Health: map[string]*healthState{}, HealthRefs: map[string]bool{},
		Tags: map[string]map[string]string{}, Logs: map[string]QueryLoggingConfig{},
		Policies: map[string][]TrafficPolicy{}, Instances: map[string]TrafficPolicyInstance{},
	}
	var data []byte
	err := db.QueryRow("SELECT document FROM route53_state WHERE id = 1").Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return nil, err
	}
	return state, json.Unmarshal(data, state)
}

// mutateState serializes a read-modify-write with other SQLite connections.
// The database uses immediate transactions, so the writer lock precedes the read.
func mutateState(ctx context.Context, db *sql.DB, change func(*accountState) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	state, err := readState(tx)
	if err != nil {
		return err
	}
	if err := change(state); err != nil {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT OR REPLACE INTO route53_state (id, document) VALUES (1, ?)", data); err != nil {
		return err
	}
	return tx.Commit()
}

// bind applies each API call to one account snapshot. A failed handler never
// publishes any of its changes, and successful batches commit in one write.
func bind[I, O any](s *Service, name, pattern string, status int, write bool, handle func(*accountState, *I) (*O, error)) {
	protocol.Register(s.table, name, func(ctx context.Context, request *I) (*O, error) {
		account := protocol.CallerFrom(ctx).Account
		s.mu.Lock()
		defer s.mu.Unlock()
		db, err := s.dbs.For(account)
		if err != nil {
			return nil, err
		}
		if write {
			var out *O
			err = mutateState(ctx, db, func(state *accountState) error {
				var err error
				out, err = handle(state, request)
				return err
			})
			return out, err
		}
		state, err := readState(db)
		if err != nil {
			return nil, err
		}
		return handle(state, request)
	})
	op, _ := s.table.Op(name)
	s.mux.Handle(pattern, op.RestXML(namespace, name+"Response", status))
}

func id(prefix string) string {
	return prefix + strings.ToUpper(strings.ReplaceAll(uuid.NewString(), "-", ""))[:13]
}

func shortID(s string) string {
	s = strings.TrimRight(s, "/")
	return s[strings.LastIndex(s, "/")+1:]
}

func fqdn(s string) string {
	if s == "" || strings.HasSuffix(s, ".") {
		return strings.ToLower(s)
	}
	return strings.ToLower(s) + "."
}

func (s *Service) newChange(st *accountState, comment string) ChangeInfo {
	c := ChangeInfo{Id: "/change/" + id("C"), Status: "PENDING", SubmittedAt: s.now().UTC(), Comment: comment}
	st.Changes[shortID(c.Id)] = c
	return c
}

func (s *Service) getChange(st *accountState, in *GetChangeRequest) (*GetChangeResponse, error) {
	c, ok := st.Changes[shortID(in.Id)]
	if !ok {
		return nil, protocol.NotFound("NoSuchChange", "The change with the ID %s does not exist.", in.Id)
	}
	if !s.now().Before(c.SubmittedAt.Add(changeDelay)) {
		c.Status = "INSYNC"
	}
	return &GetChangeResponse{ChangeInfo: c}, nil
}

func limit(n, fallback int) int {
	if n <= 0 || n > fallback {
		return fallback
	}
	return n
}

// page returns items at or after a marker and the first key of the next page.
func page[T any](items []T, marker string, n int, key func(T) string) ([]T, string) {
	if marker != "" {
		start, _ := slices.BinarySearchFunc(items, marker, func(item T, marker string) int {
			return strings.Compare(key(item), marker)
		})
		items = items[start:]
	}
	if len(items) > n {
		return items[:n], key(items[n])
	}
	return items, ""
}
