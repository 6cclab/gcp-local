// Package cloudformation serves the CloudFormation control plane over awsQuery.
package cloudformation

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/cloudformation/providers"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const XMLNS = "http://cloudformation.amazonaws.com/doc/2010-05-15/"

type Options struct {
	Tables   map[string]*protocol.Table
	Random   io.Reader
	Endpoint func() string
	// ContainerCallbacks gives Lambda response URLs the Docker host name.
	ContainerCallbacks bool
	Authorization      *Authorization
}

type Service struct {
	stateDir           string
	table              *protocol.Table
	dbs                *awslocal.DBs
	now                func() time.Time
	random             io.Reader
	randomMu           sync.Mutex
	endpoint           func() string
	containerCallbacks bool
	client             providers.Client
	authorization      *Authorization
	ctx                context.Context
	cancel             context.CancelFunc

	mu      sync.Mutex
	work    *sync.Cond
	queue   []job
	active  bool
	closed  bool
	done    chan struct{}
	running map[string]*runningOperation
	tick    chan struct{}
}

type runningOperation struct{ cancel context.CancelFunc }

func Open(stateDir string, now func() time.Time, opts Options) *Service {
	if now == nil {
		now = time.Now
	}
	if opts.Random == nil {
		opts.Random = rand.Reader
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		stateDir: stateDir,
		table:    protocol.NewTable("cloudformation"),
		dbs: awslocal.NewDBs(stateDir, "cloudformation", []string{
			`CREATE TABLE cfn_stacks (region TEXT NOT NULL, id TEXT PRIMARY KEY, data BLOB NOT NULL)`,
			`CREATE TABLE cfn_stacksets (region TEXT NOT NULL, id TEXT PRIMARY KEY, data BLOB NOT NULL)`,
			`CREATE TABLE cfn_registry (region TEXT PRIMARY KEY, data BLOB NOT NULL)`,
		}),
		now: now, random: opts.Random, endpoint: opts.Endpoint, containerCallbacks: opts.ContainerCallbacks, client: opts.Tables, ctx: ctx, cancel: cancel,
		authorization: opts.Authorization, done: make(chan struct{}), running: map[string]*runningOperation{}, tick: make(chan struct{}),
	}
	s.work = sync.NewCond(&s.mu)
	s.table.NamedEmptyResults = true
	s.table.KeepAuthorizer = opts.Authorization != nil
	s.register()
	go s.worker()
	return s
}

func (s *Service) Table() *protocol.Table { return s.table }
func (s *Service) Handler() http.Handler  { return protocol.QueryHandler(s.table, XMLNS) }

func (s *Service) Close() error {
	s.mu.Lock()
	s.closed = true
	s.cancel()
	s.work.Broadcast()
	s.mu.Unlock()
	<-s.done
	return s.dbs.Close()
}

// Drain waits until queued operations finish. Tests can use it after stepping the clock.
func (s *Service) Drain() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.active || len(s.queue) > 0 {
		s.work.Wait()
	}
}

func (s *Service) Tick(context.Context) {
	s.mu.Lock()
	close(s.tick)
	s.tick = make(chan struct{})
	s.mu.Unlock()
	s.autoDeploy()
}

func (s *Service) token() string {
	s.randomMu.Lock()
	defer s.randomMu.Unlock()
	buf := make([]byte, 10)
	if _, err := io.ReadFull(s.random, buf); err != nil {
		return strings.ReplaceAll(protocol.RequestID(), "-", "")[:16]
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(buf)
}

func (s *Service) uuid() string {
	s.randomMu.Lock()
	defer s.randomMu.Unlock()
	id, err := uuid.NewRandomFromReader(s.random)
	if err != nil {
		return protocol.RequestID()
	}
	return id.String()
}

type tag struct{ Key, Value string }

type parameter struct {
	ParameterKey     string
	ParameterValue   string `json:"ParameterValue,omitempty"`
	UsePreviousValue bool   `json:"UsePreviousValue,omitempty"`
}

type output struct {
	OutputKey, OutputValue string
	Description            string `json:"Description,omitempty"`
	ExportName             string `json:"ExportName,omitempty"`
}

type resourceView struct {
	LogicalResourceId    string
	PhysicalResourceId   string `json:"PhysicalResourceId,omitempty"`
	ResourceType         string
	ResourceStatus       string
	ResourceStatusReason string `json:"ResourceStatusReason,omitempty"`
	LastUpdatedTimestamp protocol.Time
	Timestamp            protocol.Time
	StackId              string
	StackName            string
}

type event struct {
	Resource                                                                                resourceView `json:"-"`
	EventId                                                                                 string
	StackId, StackName, LogicalResourceId, PhysicalResourceId, ResourceType, ResourceStatus string
	ResourceStatusReason                                                                    string `json:"ResourceStatusReason,omitempty"`
	Timestamp                                                                               protocol.Time
	ClientRequestToken                                                                      string `json:"ClientRequestToken,omitempty"`
}

type stackView struct {
	StackId, StackName, StackStatus string
	CreationTime                    protocol.Time
	LastUpdatedTime                 *protocol.Time `json:"LastUpdatedTime,omitempty"`
	DeletionTime                    *protocol.Time `json:"DeletionTime,omitempty"`
	RoleARN                         string         `json:",omitempty"`
	StackStatusReason               string         `json:"StackStatusReason,omitempty"`
	Description                     string         `json:"Description,omitempty"`
	EnableTerminationProtection     bool
	DisableRollback                 bool
	TimeoutInMinutes                int                    `json:"TimeoutInMinutes,omitempty"`
	Parameters                      []parameter            `json:"Parameters,omitempty"`
	Tags                            []tag                  `json:"Tags,omitempty"`
	Outputs                         []output               `json:"Outputs,omitempty"`
	Capabilities                    []string               `json:"Capabilities,omitempty"`
	NotificationARNs                []string               `json:"NotificationARNs,omitempty"`
	ParentId                        string                 `json:"ParentId,omitempty"`
	RootId                          string                 `json:"RootId,omitempty"`
	TemplateDescription             string                 `json:"TemplateDescription,omitempty"`
	DriftInformation                *stackDriftInformation `json:"DriftInformation,omitempty"`
}

type stackDriftInformation struct {
	StackDriftStatus   string
	LastCheckTimestamp protocol.Time
}

type resource struct {
	Kind       string
	State      providers.State
	Properties providers.Object
	Updated    time.Time
	Status     string
}

type revision struct {
	Body string
	// Processed is the template after its transforms ran. It is empty for a
	// template with none; source returns whichever one the engine plans from.
	Processed     string `json:",omitempty"`
	Values        map[string]string
	Tags          []tag
	Capabilities  []string
	Notifications []string
	Imports       map[string]string
}

func (r revision) source() string {
	if r.Processed != "" {
		return r.Processed
	}
	return r.Body
}

type record struct {
	View              stackView
	Revision          revision
	Resources         map[string]resource
	Events            []event
	Changes           map[string]changeSet
	Policy            string
	Drifts            []resourceDrift
	Detection         detectionStatus
	TemplateAncestors []string
	Pending           *pendingOperation `json:",omitempty"`
}

func (s *Service) save(c protocol.Caller, r *record) error {
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return err
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO cfn_stacks(region,id,data) VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data`, c.Region, r.View.StackId, data)
	return err
}

func (s *Service) records(c protocol.Caller) ([]*record, error) {
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT data FROM cfn_stacks WHERE region=? ORDER BY rowid DESC`, c.Region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*record
	for rows.Next() {
		var blob []byte
		var r record
		if err := rows.Scan(&blob); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(blob, &r); err != nil {
			return nil, err
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}

func lookup(records []*record, name string) *record {
	for _, r := range records {
		if r.View.StackId == name || r.View.StackName == name && r.View.StackStatus != "DELETE_COMPLETE" {
			return r
		}
	}
	return nil
}

func (s *Service) find(c protocol.Caller, name string) (*record, error) {
	records, err := s.records(c)
	if err != nil {
		return nil, err
	}
	if r := lookup(records, name); r != nil {
		return r, nil
	}
	return nil, invalid("Stack with id %s does not exist", name)
}

func invalid(format string, args ...any) error {
	return protocol.Errorf(http.StatusBadRequest, "ValidationError", format, args...)
}

var stackName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]{0,127}$`)

func (s *Service) newRecord(c protocol.Caller, name string) *record {
	id := fmt.Sprintf("arn:aws:cloudformation:%s:%s:stack/%s/%s", c.Region, c.Account, name, s.uuid())
	return &record{View: stackView{StackId: id, StackName: name, CreationTime: protocol.At(s.now())}, Resources: map[string]resource{}, Changes: map[string]changeSet{}}
}

func (s *Service) addEvent(r *record, id, physical, kind, status, reason, token string) {
	r.Events = append(r.Events, event{
		EventId: s.token(), StackId: r.View.StackId, StackName: r.View.StackName,
		LogicalResourceId: id, PhysicalResourceId: physical, ResourceType: kind, ResourceStatus: status,
		ResourceStatusReason: reason, Timestamp: protocol.At(s.now()), ClientRequestToken: token,
	})
}

func (s *Service) status(r *record, status, reason, token string) {
	r.View.StackStatus, r.View.StackStatusReason = status, reason
	s.addEvent(r, r.View.StackName, r.View.StackId, "AWS::CloudFormation::Stack", status, reason, token)
}

func (s *Service) enqueue(ctx context.Context, r *record, j job, status, role string) error {
	j, err := s.begin(ctx, r, j, status, role, nil)
	if err != nil {
		return err
	}
	s.queueJob(protocol.CallerFrom(ctx), r, j)
	return nil
}

// begin records that an operation started: it captures who runs it, sets the
// status and saves the stack. as overrides the captured identity.
func (s *Service) begin(ctx context.Context, r *record, j job, status, role string, as *OperationIdentity) (job, error) {
	c := protocol.CallerFrom(ctx)
	if s.closed {
		return j, errors.New("CloudFormation is closing")
	}
	if j.action == "UPDATE" && j.policy == nil {
		current := r.Policy
		j.policy = &current
	}
	identity := as
	if identity == nil {
		var err error
		if identity, err = s.operationIdentity(ctx, r, role); err != nil {
			return j, err
		}
	}
	if identity != nil {
		if identity.RoleARN != "" {
			r.View.RoleARN = identity.RoleARN
		}
		r.Pending = &pendingOperation{Identity: *identity, Action: j.action, Next: j.next, Retain: j.retain,
			Imports: j.imports, Token: j.token, OnFailure: j.onFailure, ChangeSetID: j.changeSetID, Previous: maps.Clone(r.Resources), Policy: j.policy}
	}
	s.status(r, status, "User Initiated", j.token)
	return j, s.save(c, r)
}

func (s *Service) queueJob(c protocol.Caller, r *record, j job) {
	if r.Pending != nil {
		c.AccessKey = ""
	}
	j.id, j.caller = r.View.StackId, c
	ctx, cancel := context.WithCancel(s.ctx)
	j.ctx = protocol.WithCaller(ctx, c)
	j.running = &runningOperation{cancel: cancel}
	s.running[j.id] = j.running
	s.queue = append(s.queue, j)
	s.work.Signal()
}

func (s *Service) worker() {
	defer close(s.done)
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		for len(s.queue) == 0 && !s.closed {
			s.work.Wait()
		}
		if len(s.queue) == 0 {
			return
		}
		j := s.queue[0]
		s.queue[0] = job{}
		s.queue = s.queue[1:]
		s.active = true
		s.mu.Unlock()
		s.run(j)
		s.mu.Lock()
		j.running.cancel()
		if s.running[j.id] == j.running {
			delete(s.running, j.id)
		}
		s.active = false
		s.work.Broadcast()
	}
}

func missing(err error) bool {
	if errors.Is(err, sql.ErrNoRows) {
		return true
	}
	if err == nil {
		return false
	}
	e := protocol.AsError(err)
	return e.Status == http.StatusNotFound || strings.Contains(e.Code, "NotFound") || e.Code == "NoSuchEntity" || e.Code == "AWS.SimpleQueueService.NonExistentQueue"
}
