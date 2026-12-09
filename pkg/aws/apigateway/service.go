// Package apigateway implements API Gateway REST APIs (the apigateway v1
// API): the control plane, and serving deployed stages over HTTP with Lambda
// proxy, Lambda custom, HTTP, AWS service and mock integrations, Velocity
// mapping templates, authorizers, request validation, API keys and usage
// plans. HTTP APIs and WebSocket APIs (the apigatewayv2 API) share the
// execute-api routing, which also serves custom domain names, private APIs
// and the @connections API.
//
// A REST API is one JSON document with its resources, methods, authorizers,
// models and so on inside it. Deploying copies that document, and a stage
// serves the copy, so edits after a deployment don't reach callers until the
// next one, as in the real service.
package apigateway

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/apigateway/internal/gateway"
	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/logs"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// Lambda is the Lambda service as API Gateway uses it.
type Lambda interface {
	// Invoke runs a function synchronously and returns its response. A
	// function that fails still has a payload (its error), and functionError
	// names the kind ("Handled", "Unhandled"). err is for a call that
	// couldn't be made at all (no such function).
	Invoke(ctx context.Context, functionARN string, payload []byte) (out []byte, functionError string, err error)
}

// LogWriter is CloudWatch Logs as API Gateway writes to it.
type LogWriter interface {
	Write(ctx context.Context, account, region, group, stream string, events []logs.Event) error
}

// Options are what a Service needs from the rest of the stack.
type Options struct {
	// Now is the clock for timestamps, throttles, quotas and authorizer caches.
	Now func() time.Time
	// Random makes ids and API key values; nil is crypto/rand.
	Random io.Reader
	// Endpoint is the edge's URL, for invoke URLs; empty until it listens.
	Endpoint func() string
	// Lambda, Verifier and Edge are looked up when a request arrives, since
	// the services they come from may open after this one. A nil result is
	// a service that isn't running.
	Lambda   func() Lambda
	Verifier func() awslocal.TokenVerifier
	// Edge handles AWS service integrations in-process.
	Edge func() http.Handler
	// Logs receives access and execution logs.
	Logs LogWriter
	// Dial replaces the HTTP integrations' network, for tests; nil makes
	// the client that only reaches local and private addresses.
	Client *http.Client
	// Rand returns a random number in [0, 1), to split traffic between a
	// stage's deployment and its canary; nil is math/rand.
	Rand func() float64
	// VPCEndpoint says whether a VPC endpoint exists in EC2, and which VPC it
	// is in. A nil func accepts any endpoint ID and knows no VPC.
	VPCEndpoint func(account, region, id string) (vpcID string, ok bool)
	// Targets resolves what a VPC link integration points at, when it is
	// called: load balancers and Cloud Map. A nil func, or a nil result, sends
	// the integration to its URI.
	Targets func() PrivateTargets
	// TrustedRoots lists CA certificates, besides the system's, that an
	// account's integrations trust when they call HTTPS targets.
	TrustedRoots func(account string) []*x509.Certificate
}

// Service is API Gateway.
type Service struct {
	metricSink    awslocal.MetricSink
	opts          Options
	stateDir      string
	dbs           *awslocal.DBs
	table         *protocol.Table
	httpTable     *protocol.Table
	httpAuth      authCache
	httpLocations sync.Map
	deadlinesMu   sync.Mutex
	deadlines     map[*httpDeadline]struct{}
	jwksMu        sync.Mutex
	jwks          map[string]httpKeySet

	mu      sync.Mutex // serializes control-plane calls
	usage   *usageTracker
	auth    authCache
	client  *http.Client
	locs    sync.Map // API id -> location
	compile sync.Map // account/region/api/deployment -> *snapshot

	cache   responseCache
	domains domainIndex
	ws      wsHub

	closeMu sync.Mutex
	closing bool
	active  sync.WaitGroup
}

var steps = []string{
	`CREATE TABLE apigw (
  region TEXT NOT NULL,
  kind TEXT NOT NULL,
  owner TEXT NOT NULL,
  id TEXT NOT NULL,
  data TEXT NOT NULL,
  PRIMARY KEY(region, kind, owner, id)
 )`,
	`CREATE INDEX apigw_kind_id ON apigw(kind, id)`,
}

// Open returns the service, with its state in stateDir.
func Open(stateDir string, opts Options) *Service {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Random == nil {
		opts.Random = rand.Reader
	}
	s := &Service{opts: opts, stateDir: stateDir, dbs: awslocal.NewDBs(stateDir, "apigateway", steps),
		table: protocol.NewTable("apigateway"), usage: newUsageTracker()}
	s.client = opts.Client
	if s.client == nil {
		s.client = gateway.NewLocalClient()
	}
	for _, r := range append(append([]route{}, routes...), importRoute) {
		protocol.Register(s.table, r.op, func(ctx context.Context, in *input) (*doc, error) {
			out, err := s.call(ctx, r.op, in.fields)
			if out == nil {
				out = doc{}
			}
			return &out, err
		})
	}
	s.initHTTPTable()
	return s
}

// Table is the service's operations, for the console.
func (s *Service) Table() *protocol.Table { return s.table }

// Close waits for requests in flight and closes the databases.
func (s *Service) Close() error {
	s.closeMu.Lock()
	s.closing = true
	s.deadlinesMu.Lock()
	for deadline := range s.deadlines {
		deadline.cancel(context.Canceled)
	}
	clear(s.deadlines)
	s.deadlinesMu.Unlock()
	s.closeMu.Unlock()
	s.ws.closeAll(1001, "Going away")
	s.active.Wait()
	return s.dbs.Close()
}

func (s *Service) begin() bool {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.closing {
		return false
	}
	s.active.Add(1)
	return true
}

// input is an operation's input: the members of its path, query and body,
// merged. The console sends the same shape.
type input struct{ fields doc }

func (in *input) UnmarshalJSON(data []byte) error {
	if err := json.Unmarshal(data, &in.fields); err != nil {
		return err
	}
	if in.fields == nil {
		return fmt.Errorf("expected a JSON object")
	}
	return nil
}

// ---- storage ----

var errMissing = errors.New("no such row")

type store struct {
	db     *sql.DB
	region string
}

func (s *Service) store(c protocol.Caller) (store, error) {
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return store{}, err
	}
	return store{db, c.Region}, nil
}

func (st store) get(kind, owner, id string) (doc, error) {
	var data string
	err := st.db.QueryRow(`SELECT data FROM apigw WHERE region=? AND kind=? AND owner=? AND id=?`, st.region, kind, owner, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errMissing
	}
	if err != nil {
		return nil, err
	}
	var d doc
	if err := json.Unmarshal([]byte(data), &d); err != nil {
		return nil, err
	}
	return d, nil
}

func (st store) put(kind, owner, id string, d doc) error {
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	_, err = st.db.Exec(`INSERT INTO apigw (region, kind, owner, id, data) VALUES (?,?,?,?,?)
		ON CONFLICT(region, kind, owner, id) DO UPDATE SET data=excluded.data`, st.region, kind, owner, id, string(data))
	return err
}

func (st store) del(kind, owner, id string) error {
	_, err := st.db.Exec(`DELETE FROM apigw WHERE region=? AND kind=? AND owner=? AND id=?`, st.region, kind, owner, id)
	return err
}

// list returns the rows of a kind under owner ("" for all owners), oldest first.
func (st store) list(kind, owner string) ([]doc, error) {
	q := `SELECT data FROM apigw WHERE region=? AND kind=?`
	args := []any{st.region, kind}
	if owner != "" {
		q += ` AND owner=?`
		args = append(args, owner)
	}
	rows, err := st.db.Query(q+` ORDER BY rowid`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []doc
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var d doc
		if err := json.Unmarshal([]byte(data), &d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (st store) deleteOwner(owner string) error {
	_, err := st.db.Exec(`DELETE FROM apigw WHERE region=? AND owner=?`, st.region, owner)
	return err
}

// location is where an API lives.
type location struct{ account, region string }

// find locates an API by id across accounts, for serving, where the request
// carries no caller.
func (s *Service) find(apiID string) (location, bool, error) {
	return s.findKind(apiID, "restapi", &s.locs)
}

func (s *Service) findKind(apiID, kind string, locations *sync.Map) (location, bool, error) {
	if v, ok := locations.Load(apiID); ok {
		return v.(location), true, nil
	}
	accounts, err := awslocal.ListAccounts(s.stateDir)
	if err != nil {
		return location{}, false, err
	}
	for _, account := range accounts {
		db, err := s.dbs.For(account)
		if err != nil {
			return location{}, false, err
		}
		var region string
		err = db.QueryRow(`SELECT region FROM apigw WHERE kind=? AND id=?`, kind, apiID).Scan(&region)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return location{}, false, err
		}
		loc := location{account, region}
		locations.Store(apiID, loc)
		return loc, true, nil
	}
	return location{}, false, nil
}

func (s *Service) newID() (string, error) {
	return randomString(s.opts.Random, idAlphabet, 10)
}

func (s *Service) now() time.Time { return s.opts.Now().UTC() }

func (s *Service) SetMetricSink(sink awslocal.MetricSink) { s.metricSink = sink }
