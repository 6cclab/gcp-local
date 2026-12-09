// Package ses emulates the SES query and REST APIs over a shared regional store.
package ses

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// ObjectWriter stores a received message in S3.
type ObjectWriter interface {
	PutObject(ctx context.Context, account, region, bucket, key string, body []byte) error
}

// FunctionInvoker calls a Lambda function and returns its response, for
// receipt rules that run a function with the RequestResponse invocation type.
type FunctionInvoker interface {
	InvokeTarget(ctx context.Context, arn string, payload []byte) ([]byte, error)
}

// SetObjectWriter says where receipt rules' S3 actions write.
func (s *Service) SetObjectWriter(w ObjectWriter) { s.objects = w }

// SetInvoker says how receipt rules' Lambda actions that wait for a
// response call the function.
func (s *Service) SetInvoker(i FunctionInvoker) { s.invoker = i }

// SetSandbox starts every account in SES's sending sandbox: mail goes only
// to verified identities, and the daily quota and send rate apply, until
// PutAccountDetails sets ProductionAccessEnabled. A new service is out of the
// sandbox, because existing users send to any address.
func (s *Service) SetSandbox(on bool) { s.sandbox = on }

const xmlns = "http://ses.amazonaws.com/doc/2010-12-01/"

type Service struct {
	awslocal.OutboxStore
	dbs         *awslocal.DBs
	stateDir    string
	eventMu     sync.Mutex
	now         func() time.Time
	targets     *awslocal.Targets
	query, rest *protocol.Table
	// sandbox starts accounts in the sending sandbox. See SetSandbox.
	sandbox bool
	objects ObjectWriter
	invoker FunctionInvoker
	smtp    smtpListener
}

func Open(stateDir string, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	dbs := awslocal.NewDBs(stateDir, "ses", []string{
		`CREATE TABLE ses_resources (
			region TEXT NOT NULL, kind TEXT NOT NULL, name TEXT NOT NULL, data BLOB NOT NULL,
			PRIMARY KEY(region, kind, name)
		)`,
		awslocal.OutboxSchema("ses"), eventSchema,
	})
	s := &Service{stateDir: stateDir, dbs: dbs, now: now, query: queryTable(), rest: protocol.NewTable("ses"),
		OutboxStore: awslocal.OutboxStore{DBs: dbs, Service: "ses"}}
	s.registerQuery()
	s.registerREST()
	return s
}

func (s *Service) SetTargets(targets *awslocal.Targets) { s.targets = targets }
func (s *Service) Close() error {
	s.stopSMTP()
	return s.dbs.Close()
}
func (s *Service) Table() *protocol.Table { return s.rest }

func (s *Service) Handler() http.Handler {
	query := protocol.QueryHandler(s.query, xmlns)
	rest := s.restHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v2/email/") {
			rest.ServeHTTP(w, r)
			return
		}
		query.ServeHTTP(w, r)
	})
}

type dataStore struct {
	ctx    context.Context
	caller protocol.Caller
	tx     *sql.Tx
}

func (s *Service) inStore(ctx context.Context, f func(dataStore) error) error {
	return s.inStoreAs(ctx, protocol.CallerFrom(ctx), f)
}

func (s *Service) inStoreAs(ctx context.Context, c protocol.Caller, f func(dataStore) error) error {
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(dataStore{ctx, c, tx}); err != nil {
		return err
	}
	return tx.Commit()
}

func (d dataStore) get(kind, name string, out any) error {
	var raw []byte
	err := d.tx.QueryRowContext(d.ctx, `SELECT data FROM ses_resources WHERE region = ? AND kind = ? AND name = ?`, d.caller.Region, kind, name).Scan(&raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func (d dataStore) put(kind, name string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = d.tx.ExecContext(d.ctx, `INSERT OR REPLACE INTO ses_resources VALUES (?, ?, ?, ?)`, d.caller.Region, kind, name, raw)
	return err
}

func (d dataStore) delete(kind, name string) error {
	_, err := d.tx.ExecContext(d.ctx, `DELETE FROM ses_resources WHERE region = ? AND kind = ? AND name = ?`, d.caller.Region, kind, name)
	return err
}

func list[T any](d dataStore, kind string) ([]T, error) {
	rows, err := d.tx.QueryContext(d.ctx, `SELECT data FROM ses_resources WHERE region = ? AND kind = ? ORDER BY name`, d.caller.Region, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []T{}
	for rows.Next() {
		var raw []byte
		var item T
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func require(d dataStore, kind, name string, out any, code string) error {
	err := d.get(kind, name, out)
	if errors.Is(err, sql.ErrNoRows) {
		return resourceMissing(code, kind, name)
	}
	return err
}

func create(d dataStore, kind, name string, value any, code string) error {
	if name == "" {
		return protocol.Invalid("%s name is required.", kind)
	}
	var old json.RawMessage
	err := d.get(kind, name, &old)
	switch {
	case err == nil:
		return resourceExists(code, kind, name)
	case errors.Is(err, sql.ErrNoRows):
		return d.put(kind, name, value)
	default:
		return err
	}
}

type resourceTag struct{ Key, Value string }

type document map[string]any

func resourceExists(code, kind, name string) error {
	status := http.StatusBadRequest
	if strings.HasSuffix(code, "Exception") {
		status = http.StatusConflict
	}
	return protocol.Errorf(status, code, "%s %s already exists.", kind, name)
}

func resourceMissing(code, kind, name string) error {
	status := http.StatusBadRequest
	if strings.HasSuffix(code, "Exception") {
		status = http.StatusNotFound
	}
	return protocol.Errorf(status, code, "%s %s does not exist.", kind, name)
}

func invalidName(kind string) error {
	return protocol.Invalid("%s name is required.", kind)
}

// queryTable is SES v1's table. Its operations with empty output shapes still
// answer <OpResult/>, which the SDK requires.
func queryTable() *protocol.Table {
	t := protocol.NewTable("ses")
	t.NamedEmptyResults = true
	return t
}
