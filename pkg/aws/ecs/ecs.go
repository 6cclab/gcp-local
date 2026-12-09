// Package ecs emulates the Amazon Elastic Container Service control plane.
package ecs

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/local"

	"github.com/google/uuid"
)

const TargetPrefix = "AmazonEC2ContainerServiceV20141113"
const CredentialsPath = "/_aws-local/ecs/credentials/"

type document map[string]any

func (d document) str(key string) string { value, _ := d[key].(string); return value }
func (d document) num(key string) int {
	switch value := d[key].(type) {
	case float64:
		return int(value)
	case int:
		return value
	}
	return 0
}
func (d document) flag(key string) bool { value, _ := d[key].(bool); return value }
func (d document) obj(key string) document {
	switch value := d[key].(type) {
	case map[string]any:
		return value
	case document:
		return value
	default:
		return nil
	}
}
func (d document) list(key string) []any {
	values, _ := d[key].([]any)
	return values
}
func (d document) objects(key string) []document {
	if values, ok := d[key].([]document); ok {
		return values
	}
	result := []document{}
	for _, item := range d.list(key) {
		if value, ok := item.(map[string]any); ok {
			result = append(result, value)
		}
	}
	return result
}
func (d document) strings(key string) []string {
	if values, ok := d[key].([]string); ok {
		return values
	}
	result := []string{}
	for _, item := range d.list(key) {
		if value, ok := item.(string); ok {
			result = append(result, value)
		}
	}
	return result
}

type input struct{ document }

func (in *input) UnmarshalJSON(data []byte) error {
	if err := json.Unmarshal(data, &in.document); err != nil {
		return err
	}
	if in.document == nil {
		return errors.New("expected a JSON object")
	}
	return nil
}
func (in input) MarshalJSON() ([]byte, error) { return json.Marshal(in.document) }

type output struct{ document }

func (out output) MarshalJSON() ([]byte, error) { return json.Marshal(out.document) }

type RoleCredentials struct {
	AccessKeyID     string `json:"AccessKeyId"`
	SecretAccessKey string
	Token           string
	Expiration      time.Time
}

type Options struct {
	RegisterTargets awslocal.TargetRegistrar
	TargetHealth    func(context.Context, protocol.Caller, string) (bool, bool)
	Random          io.Reader
	Runtime         containers.Runtime
	Endpoint        func() string
	IssueRole       func(context.Context, protocol.Caller, string, string) (RoleCredentials, error)
	// Call runs an operation on another local AWS service with the supplied identity.
	Call func(context.Context, protocol.Caller, string, string, []byte) ([]byte, error)
	// Authorize checks access to a resource when IAM enforcement is enabled.
	Authorize func(context.Context, protocol.Caller, string, string) error
}

type Service struct {
	mu            sync.Mutex
	dbs           *awslocal.DBs
	dir, stateKey string
	now           func() time.Time
	opts          Options
	table         *protocol.Table
	closed        bool
}

type regionState struct {
	Clusters    map[string]document
	Definitions map[string]document
	Revisions   map[string]int
	Providers   map[string]document
	Settings    map[string]string
	Services    map[string]*serviceRecord
	Tasks       map[string]*taskRecord
	RunRequests map[string]runRequest
}

func newState() *regionState {
	return &regionState{
		Clusters: map[string]document{}, Definitions: map[string]document{}, Revisions: map[string]int{},
		Providers: map[string]document{}, Settings: map[string]string{}, Services: map[string]*serviceRecord{},
		Tasks: map[string]*taskRecord{}, RunRequests: map[string]runRequest{},
	}
}

func Open(stateDir string, now func() time.Time, options ...Options) *Service {
	var opts Options
	if len(options) > 0 {
		opts = options[0]
	}
	if opts.Random == nil {
		opts.Random = rand.Reader
	}
	if now == nil {
		now = time.Now
	}
	s := &Service{
		dbs: awslocal.NewDBs(stateDir, "ecs", []string{
			`CREATE TABLE ecs_regions (region TEXT PRIMARY KEY, state BLOB NOT NULL)`,
		}), dir: stateDir, stateKey: local.StateKey(stateDir), now: now, opts: opts,
		table: protocol.NewTable("ecs"),
	}
	s.registerClusters()
	s.registerDefinitions()
	s.registerTasks()
	s.registerServices()
	return s
}

func (s *Service) Table() *protocol.Table { return s.table }
func (s *Service) Handler() http.Handler  { return protocol.JSONHandler(s.table, TargetPrefix, "1.1") }

func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return s.dbs.Close()
}

type operation func(protocol.Caller, *regionState, document) (document, error)

func (s *Service) register(name string, write bool, op operation) {
	protocol.Register(s.table, name, func(ctx context.Context, request *input) (*output, error) {
		caller := protocol.CallerFrom(ctx)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed {
			return nil, errors.New("ECS is closed")
		}
		db, err := s.dbs.For(caller.Account)
		if err != nil {
			return nil, err
		}
		state, _, err := load(db, caller.Region)
		if err != nil {
			return nil, err
		}
		result, err := op(caller, state, request.document)
		if err == nil && write {
			err = save(db, caller.Region, state, nil)
		}
		return &output{result}, err
	})
}

func load(db *sql.DB, region string) (*regionState, []byte, error) {
	state := newState()
	var data []byte
	err := db.QueryRow(`SELECT state FROM ecs_regions WHERE region = ?`, region).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return state, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return state, data, json.Unmarshal(data, state)
}

func save(db *sql.DB, region string, state *regionState, previous []byte) error {
	data, err := json.Marshal(state)
	if err != nil || slices.Equal(data, previous) {
		return err
	}
	_, err = db.Exec(`INSERT INTO ecs_regions VALUES (?, ?) ON CONFLICT(region) DO UPDATE SET state = excluded.state`, region, data)
	return err
}

func (s *Service) Tick(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	accounts, err := awslocal.ListAccounts(s.dir)
	if err != nil {
		log.Printf("ecs: list accounts: %v", err)
		return
	}
	for _, account := range accounts {
		if ctx.Err() != nil {
			break
		}
		if err := s.tickAccount(ctx, account); err != nil {
			log.Printf("ecs: tick account %s: %v", account, err)
		}
	}
}

func (s *Service) tickAccount(ctx context.Context, account string) error {
	db, err := s.dbs.For(account)
	if err != nil {
		return err
	}
	rows, err := db.Query(`SELECT region FROM ecs_regions ORDER BY region`)
	if err != nil {
		return err
	}
	var regions []string
	for rows.Next() {
		var region string
		if err := rows.Scan(&region); err != nil {
			rows.Close()
			return err
		}
		regions = append(regions, region)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, region := range regions {
		state, previous, err := load(db, region)
		if err != nil {
			return err
		}
		caller := protocol.Caller{Account: account, Region: region, Arn: "arn:aws:iam::" + account + ":root"}
		now := s.now()
		for _, id := range sortedKeys(state.Tasks) {
			task := state.Tasks[id]
			if task.Data.str("desiredStatus") == "STOPPED" {
				s.syncTaskTargets(ctx, caller, state, task, now)
				s.syncTaskRegistries(ctx, caller, state, task)
			}
			s.advanceTask(ctx, caller, task, now)
			if task.Data.str("lastStatus") == "RUNNING" {
				s.syncTaskTargets(ctx, caller, state, task, now)
				s.syncTaskRegistries(ctx, caller, state, task)
			}
		}
		for _, name := range sortedKeys(state.Services) {
			s.reconcile(caller, state, state.Services[name], now)
		}
		s.removeDefinitions(state)
		for key, request := range state.RunRequests {
			if !now.Before(request.Expires) {
				delete(state.RunRequests, key)
			}
		}
		if err := save(db, region, state, previous); err != nil {
			return err
		}
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
func timestamp(t time.Time) float64             { return float64(t.UnixMilli()) / 1000 }
func (s *Service) newID() string {
	return strings.ReplaceAll(uuid.Must(uuid.NewRandomFromReader(s.opts.Random)).String(), "-", "")
}
func arn(c protocol.Caller, resource string) string {
	return "arn:aws:ecs:" + c.Region + ":" + c.Account + ":" + resource
}
func resourceName(ref string) string { return ref[strings.LastIndex(ref, "/")+1:] }
func matches(d document, field, ref string) bool {
	return d != nil && (!strings.HasPrefix(ref, "arn:") || ref == d.str(field))
}
func bad(code, format string, args ...any) error {
	return protocol.Errorf(http.StatusBadRequest, code, format, args...)
}
func invalid(format string, args ...any) error {
	return bad("InvalidParameterException", format, args...)
}
func missing(ref string) document                  { return document{"arn": ref, "reason": "MISSING"} }
func clientError(format string, args ...any) error { return bad("ClientException", format, args...) }

var namePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,255}$`)

func paged(in document, field string, values []string) (document, error) {
	limit := 100
	if _, ok := in["maxResults"]; ok {
		limit = in.num("maxResults")
		if limit < 1 || limit > 100 {
			return nil, invalid("maxResults must be between 1 and 100.")
		}
	}
	offset := 0
	if token := in.str("nextToken"); token != "" {
		var err error
		offset, err = strconv.Atoi(token)
		if err != nil || offset < 0 || offset > len(values) {
			return nil, invalid("Invalid nextToken.")
		}
	}
	if values == nil {
		values = []string{}
	}
	end := min(offset+limit, len(values))
	out := document{field: values[offset:end]}
	if end < len(values) {
		out["nextToken"] = fmt.Sprint(end)
	}
	return out, nil
}

func copyFields(dst, src document, fields ...string) {
	for _, field := range fields {
		if value, ok := src[field]; ok {
			dst[field] = value
		}
	}
}
