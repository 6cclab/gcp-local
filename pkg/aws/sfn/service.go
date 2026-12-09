// Package sfn serves the Step Functions API and drives ASL executions.
package sfn

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"math/rand/v2"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/aws/sfn/asl"
	"github.com/google/uuid"
)

const TargetPrefix = "AWSStepFunctions"

type document = asl.Object

type Service struct {
	metricSink        awslocal.MetricSink
	taskAuthorization func(context.Context, string, string, string) (context.Context, protocol.Authorizer, error)
	stateDir          string
	table             *protocol.Table
	dbs               *awslocal.DBs
	now               func() time.Time
	tables            map[string]*protocol.Table
	random            func() float64
	uuid              func() string

	mu      sync.Mutex
	wake    chan struct{}
	closed  bool
	active  map[string]*execution
	mapRuns map[string]*mapRun
	tokens  map[string]*task
	workers sync.WaitGroup
}

func Open(stateDir string, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{
		stateDir: stateDir,
		table:    protocol.NewTable("states"),
		dbs: awslocal.NewDBs(stateDir, "states", []string{`CREATE TABLE sfn_resources (
   region TEXT NOT NULL, kind TEXT NOT NULL, arn TEXT NOT NULL, data TEXT NOT NULL,
   PRIMARY KEY(region,kind,arn)
  )`}),
		now: now, random: rand.Float64, uuid: uuid.NewString, wake: make(chan struct{}),
		active: map[string]*execution{}, mapRuns: map[string]*mapRun{}, tokens: map[string]*task{},
	}
	s.register()
	if err := s.recoverInterrupted(); err != nil {
		log.Printf("step functions: recover executions: %v", err)
	}
	return s
}

func (s *Service) SetTaskAuthorization(authorize func(context.Context, string, string, string) (context.Context, protocol.Authorizer, error)) {
	s.taskAuthorization = authorize
}

func (s *Service) SetTables(tables map[string]*protocol.Table)       { s.tables = tables }
func (s *Service) SetRandom(random func() float64, id func() string) { s.random = random; s.uuid = id }
func (s *Service) Table() *protocol.Table                            { return s.table }
func (s *Service) Handler() http.Handler                             { return protocol.JSONHandler(s.table, TargetPrefix, "1.0") }

func (s *Service) Close() error {
	s.mu.Lock()
	s.closed = true
	now := s.now()
	var errs []error
	for _, execution := range s.active {
		if execution.data["status"] != "RUNNING" {
			continue
		}
		s.finish(execution, now, "ABORTED", "ExecutionAborted", &asl.Failure{Cause: "aws-local stopped while the execution was running."}, nil)
		if err := s.save(execution); err != nil {
			errs = append(errs, err)
		}
	}
	s.notify()
	s.mu.Unlock()
	s.workers.Wait()
	return errors.Join(append(errs, s.dbs.Close())...)
}

// An unfinished integration may have made a side effect before a process
// crash. Leave a redrivable execution instead of replaying it automatically.
func (s *Service) recoverInterrupted() error {
	accounts, err := awslocal.ListAccounts(s.stateDir)
	if err != nil {
		return err
	}
	for _, account := range accounts {
		db, err := s.dbs.For(account)
		if err != nil {
			return err
		}
		rows, err := db.Query(`SELECT region,data FROM sfn_resources WHERE kind='execution' AND json_extract(data,'$.status')='RUNNING'`)
		if err != nil {
			return err
		}
		type persisted struct {
			region string
			data   document
		}
		var interrupted []persisted
		for rows.Next() {
			var pending persisted
			var raw []byte
			if err = rows.Scan(&pending.region, &raw); err != nil {
				break
			}
			if err = json.Unmarshal(raw, &pending.data); err != nil {
				break
			}
			interrupted = append(interrupted, pending)
		}
		err = errors.Join(err, rows.Err(), rows.Close())
		if err != nil {
			return err
		}
		for _, pending := range interrupted {
			d := store{db: db, caller: protocol.Caller{Account: account, Region: pending.region}}
			data := pending.data
			now := s.now()
			data["status"] = "ABORTED"
			data["stopDate"] = numberTime(now)
			data["cause"] = "aws-local stopped while the execution was running."
			e := execution{history: asl.Objects(data["_history"])}
			e.event(now, "ExecutionAborted", document{"cause": data["cause"]})
			data["_history"] = e.history
			if err := d.put("execution", asl.String(data, "executionArn"), data); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) notify() { close(s.wake); s.wake = make(chan struct{}) }

type resourceDB interface {
	Exec(string, ...any) (sql.Result, error)
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
}

type store struct {
	db     resourceDB
	caller protocol.Caller
}

func (s *Service) store(ctx context.Context) (store, error) {
	caller := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(caller.Account)
	return store{db, caller}, err
}
func (d store) arn(resource string) string {
	return awslocal.MakeARN("states", d.caller.Region, d.caller.Account, resource)
}

func (d store) get(kind, arn string) (document, error) {
	var raw []byte
	err := d.db.QueryRow(`SELECT data FROM sfn_resources WHERE region=? AND kind=? AND arn=?`, d.caller.Region, kind, arn).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		code := map[string]string{"machine": "StateMachineDoesNotExist", "alias": "StateMachineDoesNotExist", "version": "StateMachineDoesNotExist", "activity": "ActivityDoesNotExist", "execution": "ExecutionDoesNotExist", "maprun": "ResourceNotFound"}[kind]
		return nil, problem(code, "%s does not exist.", arn)
	}
	if err != nil {
		return nil, err
	}
	var data document
	err = json.Unmarshal(raw, &data)
	return data, err
}
func (d store) put(kind, arn string, value document) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = d.db.Exec(`INSERT INTO sfn_resources(region,kind,arn,data) VALUES(?,?,?,?) ON CONFLICT(region,kind,arn) DO UPDATE SET data=excluded.data`, d.caller.Region, kind, arn, raw)
	return err
}
func (d store) delete(kind, arn string) error {
	_, err := d.db.Exec(`DELETE FROM sfn_resources WHERE region=? AND kind=? AND arn=?`, d.caller.Region, kind, arn)
	return err
}
func (d store) list(kind string) ([]document, error) {
	rows, err := d.db.Query(`SELECT data FROM sfn_resources WHERE region=? AND kind=? ORDER BY arn`, d.caller.Region, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := []document{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var value document
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

type handler func(context.Context, document) (document, error)
type storedHandler func(store, document) (document, error)

func (s *Service) registerOperation(name string, fn handler) {
	protocol.Register(s.table, name, func(ctx context.Context, input *document) (*document, error) {
		out, err := fn(ctx, *input)
		if out == nil {
			out = document{}
		}
		return &out, err
	})
}
func (s *Service) registerStored(name string, fn storedHandler) {
	s.registerOperation(name, func(ctx context.Context, in document) (document, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed {
			return nil, problem("ServiceUnavailable", "Step Functions is closing.")
		}
		db, err := s.store(ctx)
		if err != nil {
			return nil, err
		}
		return fn(db, in)
	})
}

func (s *Service) registerAtomic(name string, fn storedHandler) {
	s.registerStored(name, func(d store, in document) (document, error) {
		tx, err := d.db.(*sql.DB).Begin()
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		d.db = tx
		result, err := fn(d, in)
		if err != nil {
			return nil, err
		}
		return result, tx.Commit()
	})
}

func (s *Service) register() {
	s.registerMachines()
	s.registerVersions()
	s.registerExecutions()
	s.registerActivities()
	s.registerMapRuns()
	s.registerStored("ListTagsForResource", s.listTags)
	s.registerStored("TagResource", s.tag)
	s.registerStored("UntagResource", s.untag)
}

func problem(code, format string, args ...any) error {
	return protocol.Errorf(400, code, format, args...)
}
func missing(err error) bool {
	return err != nil && strings.HasSuffix(protocol.AsError(err).Code, "DoesNotExist")
}
func numberTime(now time.Time) float64 { return float64(now.UnixMilli()) / 1000 }
func jsonString(value any) string      { raw, _ := json.Marshal(value); return string(raw) }

var validName = regexp.MustCompile(`^[^\s\x00-\x1f\x7f<>{}\[\]?*"#%\\^|~$` + "\x60" + `:,;/]{1,80}$`)

func checkName(name string) error {
	if !validName.MatchString(name) {
		return problem("InvalidName", "Invalid Name: '%s'", name)
	}
	return nil
}
func page(in document, field string, values []document) (document, error) {
	start := 0
	if token := asl.String(in, "nextToken"); token != "" {
		var err error
		start, err = strconv.Atoi(token)
		if err != nil || start < 0 || start > len(values) {
			return nil, problem("InvalidToken", "Invalid Token: '%s'", token)
		}
	}
	limit := int(asl.Number(in["maxResults"]))
	if limit == 0 {
		limit = 100
	}
	if limit < 0 || limit > 1000 {
		return nil, problem("ValidationException", "maxResults must be between 0 and 1000.")
	}
	end := min(start+limit, len(values))
	out := document{field: values[start:end]}
	if end < len(values) {
		out["nextToken"] = strconv.Itoa(end)
	}
	return out, nil
}
func selectFields(in document, keys ...string) document {
	out := document{}
	for _, key := range keys {
		if value, ok := in[key]; ok {
			out[key] = value
		}
	}
	return out
}
func updateFields(out, in document, keys ...string) {
	for _, key := range keys {
		if value, ok := in[key]; ok {
			out[key] = value
		}
	}
}

func tagKind(arn string) string {
	parsed, err := awslocal.ParseARN(arn)
	if err == nil && parsed.Service == "states" {
		switch strings.SplitN(parsed.Resource, ":", 2)[0] {
		case "stateMachine":
			return "machine"
		case "activity":
			return "activity"
		}
	}
	return ""
}
func (s *Service) tagged(d store, in document) (string, string, document, error) {
	arn := asl.String(in, "resourceArn")
	kind := tagKind(arn)
	if kind == "" {
		return "", "", nil, problem("InvalidArn", "Invalid ARN: '%s'", arn)
	}
	out, err := d.get(kind, arn)
	return kind, arn, out, err
}
func (s *Service) listTags(d store, in document) (document, error) {
	_, _, out, err := s.tagged(d, in)
	if err != nil {
		return nil, err
	}
	tags := out["tags"]
	if tags == nil {
		tags = []any{}
	}
	return document{"tags": tags}, nil
}
func (s *Service) tag(d store, in document) (document, error)   { return s.changeTags(d, in, false) }
func (s *Service) untag(d store, in document) (document, error) { return s.changeTags(d, in, true) }
func (s *Service) changeTags(d store, in document, remove bool) (document, error) {
	kind, arn, out, err := s.tagged(d, in)
	if err != nil {
		return nil, err
	}
	tags := map[string]document{}
	for _, tag := range asl.Objects(out["tags"]) {
		tags[asl.String(tag, "key")] = tag
	}
	if remove {
		keys, _ := in["tagKeys"].([]any)
		for _, key := range keys {
			if key, ok := key.(string); ok {
				delete(tags, key)
			}
		}
	} else {
		for _, tag := range asl.Objects(in["tags"]) {
			tags[asl.String(tag, "key")] = tag
		}
	}
	if len(tags) > 50 {
		return nil, problem("TooManyTags", "A resource can have at most 50 tags.")
	}
	values := make([]document, 0, len(tags))
	for _, key := range slices.Sorted(maps.Keys(tags)) {
		values = append(values, tags[key])
	}
	out["tags"] = values
	return nil, d.put(kind, arn, out)
}

func parseDefinition(raw string) (*asl.Definition, error) {
	definition, diagnostics := asl.Parse(raw)
	if len(diagnostics) == 0 {
		return definition, nil
	}
	messages := make([]string, 0, len(diagnostics))
	for _, diagnostic := range diagnostics {
		location := diagnostic.Location
		if location == "" {
			location = "/"
			if diagnostic.Code == "MISSING_END_STATE" {
				location = "null"
			}
		}
		messages = append(messages, fmt.Sprintf("%s: %s at %s", diagnostic.Code, diagnostic.Message, location))
	}
	return nil, problem("InvalidDefinition", "Invalid State Machine Definition: '%s'", strings.Join(messages, ", "))
}

func (s *Service) SetMetricSink(sink awslocal.MetricSink) { s.metricSink = sink }
