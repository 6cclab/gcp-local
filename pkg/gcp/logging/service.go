// Package logging emulates Cloud Logging: entries written by clients and by
// gcp-local's own services, read back with the Logging query language,
// and routed by sinks to log buckets, Pub/Sub topics and Cloud Storage. Log
// buckets, views, exclusions and log-based metrics are kept as Cloud
// Logging keeps them.
package logging

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	// Payload types entries commonly carry, so they decode.
	_ "google.golang.org/genproto/googleapis/cloud/audit"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/lro"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
)

const migrationKey = "logging"

var migrations = []string{`
CREATE TABLE logging_entries (
	seq      INTEGER PRIMARY KEY AUTOINCREMENT,
	bucket   TEXT NOT NULL,
	log_name TEXT NOT NULL,
	ts       INTEGER NOT NULL,
	entry    BLOB NOT NULL
);
CREATE INDEX logging_entries_bucket_ts ON logging_entries (bucket, ts);
CREATE INDEX logging_entries_log ON logging_entries (log_name);
CREATE TABLE logging_config (
	kind TEXT NOT NULL,
	name TEXT NOT NULL,
	spec BLOB NOT NULL,
	PRIMARY KEY (kind, name)
);
` + lro.Schema("logging_operations"), `CREATE TABLE logging_bucket_deletions (name TEXT PRIMARY KEY, purge_at INTEGER NOT NULL);`}

// PubSub is what sinks to Pub/Sub need.
type PubSub interface {
	Publish(context.Context, *pubsubpb.PublishRequest) (*pubsubpb.PublishResponse, error)
}

// Storage is what sinks to Cloud Storage need.
type Storage interface {
	ReadObject(bucket, name string, generation int64) (io.ReadCloser, int64, error)
	WriteObject(bucket, name, contentType string, r io.Reader) error
}

// Options wires the service to the rest of gcp-local.
type Options struct {
	PubSub        PubSub  // nil: sinks to Pub/Sub deliver nothing
	Storage       Storage // nil: sinks to Cloud Storage deliver nothing
	Ancestors     func(string) []string
	Keys          KeyChecker
	AuthorizeSink func(member, permission, resource string) error
	BigQuery      BigQuery // nil: sinks to BigQuery deliver nothing
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Service is the Cloud Logging API.
type Service struct {
	loggingpb.UnimplementedLoggingServiceV2Server
	loggingpb.UnimplementedConfigServiceV2Server
	loggingpb.UnimplementedMetricsServiceV2Server
	*lro.Store

	stateDir string
	opts     Options

	mu      sync.Mutex
	closed  bool
	dbs     map[string]*sql.DB
	purged  map[string]time.Time // when each project's old entries were last removed
	tails   map[*tail]struct{}
	filters map[string]filter // parsed filters, by text

	sinkMu sync.Mutex // serializes appends to Cloud Storage sink files

	bqMu      sync.Mutex
	bqQueue   chan []bigqueryRows // to the BigQuery delivery goroutine; nil until the first
	bqClosed  bool
	bqPending sync.WaitGroup // batches queued and not yet delivered
}

// Open opens the service.
func Open(stateDir string, opts Options) (*Service, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s := &Service{stateDir: stateDir, opts: opts, dbs: map[string]*sql.DB{}, purged: map[string]time.Time{},
		tails: map[*tail]struct{}{}, filters: map[string]filter{}}
	s.Store = &lro.Store{Table: "logging_operations", Lock: &s.mu, DB: s.db, ScopedProject: parseScope}
	return s, nil
}

// Close closes the databases.
func (s *Service) Close() error {
	s.closeBigQuery()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	s.dbs = map[string]*sql.DB{}
	return errors.Join(errs...)
}

// Handler serves the API: gRPC, and REST under /v2/.
func (s *Service) Handler() (http.Handler, error) {
	g := grpc.NewServer()
	loggingpb.RegisterLoggingServiceV2Server(g, s)
	loggingpb.RegisterConfigServiceV2Server(g, s)
	loggingpb.RegisterMetricsServiceV2Server(g, s)
	longrunningpb.RegisterOperationsServer(g, s.Store)
	r := &rest.Handler{DecodeBody: decodeLoggingJSON, EncodeBody: encodeLoggingJSON}
	if err := r.Register(loggingpb.File_google_logging_v2_logging_proto.Services().Get(0), s); err != nil {
		return nil, err
	}
	if err := r.Register(loggingpb.File_google_logging_v2_logging_config_proto.Services().Get(0), s); err != nil {
		return nil, err
	}
	if err := r.Register(loggingpb.File_google_logging_v2_logging_metrics_proto.Services().Get(0), s); err != nil {
		return nil, err
	}
	ops := longrunningpb.File_google_longrunning_operations_proto.Services().ByName("Operations").Methods()
	for _, parent := range []string{"projects", "folders", "organizations", "billingAccounts"} {
		if err := r.AddRule(ops.ByName("GetOperation"), &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v2/{name=" + parent + "/*/locations/*/operations/*}"}}, s.Store); err != nil {
			return nil, err
		}
	}
	return rest.Mux(g, s.analyticsHandler(r)), nil
}

func (s *Service) db(project string) (*sql.DB, error) {
	if s.closed {
		return nil, status.Error(codes.Unavailable, "Cloud Logging is stopping.")
	}
	if db, ok := s.dbs[project]; ok {
		return db, nil
	}
	var db *sql.DB
	var err error
	if strings.Contains(project, "/") {
		db, err = local.OpenDB(filepath.Join(s.stateDir, "logging", project))
	} else {
		db, err = gcplocal.OpenProjectDB(s.stateDir, project)
	}
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, migrationKey, migrations); err != nil {
		db.Close()
		return nil, err
	}
	s.dbs[project] = db
	return db, nil
}

// ---- Config storage ----

// Kinds of config, as stored.
const (
	kindSink      = "sink"
	kindBucket    = "bucket"
	kindView      = "view"
	kindExclusion = "exclusion"
	kindMetric    = "metric"
)

func (s *Service) getLocked(project, kind, name string, m proto.Message) (bool, error) {
	db, err := s.db(project)
	if err != nil {
		return false, err
	}
	if kind == kindBucket || kind == kindView {
		if err := s.purgeBucketsLocked(db); err != nil {
			return false, err
		}
	}
	if isBuiltinKind(kind) {
		if err := s.initDefaultsLocked(project); err != nil {
			return false, err
		}
	}
	var spec []byte
	err = db.QueryRow(`SELECT spec FROM logging_config WHERE kind = ? AND name = ?`, kind, name).Scan(&spec)
	if err == sql.ErrNoRows {
		if kind == kindView && strings.HasSuffix(name, "/views/"+allLogs) {
			// Every bucket has an _AllLogs view.
			b := &loggingpb.LogBucket{}
			ok, err := s.getLocked(project, kindBucket, strings.TrimSuffix(name, "/views/"+allLogs), b)
			if ok && err == nil {
				proto.Merge(m, &loggingpb.LogView{Name: name, CreateTime: b.CreateTime, UpdateTime: b.CreateTime})
			}
			return ok, err
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, proto.Unmarshal(spec, m)
}

func (s *Service) putLocked(project, kind, name string, m proto.Message) error {
	db, err := s.db(project)
	if err != nil {
		return err
	}
	return putConfig(db, kind, name, m)
}

func putConfig(db interface {
	Exec(string, ...any) (sql.Result, error)
}, kind, name string, m proto.Message) error {
	spec, err := proto.Marshal(m)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO logging_config (kind, name, spec) VALUES (?, ?, ?)
		ON CONFLICT (kind, name) DO UPDATE SET spec = excluded.spec`, kind, name, spec)
	return err
}

func (s *Service) deleteLocked(project, kind, name string) error {
	db, err := s.db(project)
	if err != nil {
		return err
	}
	_, err = db.Exec(`DELETE FROM logging_config WHERE kind = ? AND name = ?`, kind, name)
	return err
}

// listLocked returns a kind's specs whose names start with prefix, in name
// order, including each bucket’s implicit _AllLogs view.
func listLocked[T proto.Message](s *Service, project, kind, prefix string, mk func() T) ([]T, error) {
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	if kind == kindBucket || kind == kindView {
		if err := s.purgeBucketsLocked(db); err != nil {
			return nil, err
		}
	}
	if isBuiltinKind(kind) {
		if err := s.initDefaultsLocked(project); err != nil {
			return nil, err
		}
	}
	rows, err := db.Query(`SELECT name, spec FROM logging_config WHERE kind = ? AND name >= ? AND name < ? ORDER BY name`, kind, prefix, prefix+"\xff")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	stored := map[string]bool{}
	var out []T
	for rows.Next() {
		var name string
		var spec []byte
		if err := rows.Scan(&name, &spec); err != nil {
			return nil, err
		}
		m := mk()
		if err := proto.Unmarshal(spec, m); err != nil {
			return nil, err
		}
		stored[name] = true
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if kind == kindView {
		bucket := strings.TrimSuffix(prefix, "/views/")
		name := bucket + "/views/" + allLogs
		if !stored[name] {
			m := mk()
			if ok, err := s.getLocked(project, kindView, name, m); err != nil {
				return nil, err
			} else if ok {
				out = append(out, m)
			}
		}
	}
	return out, nil
}

// builtin fills m with a built-in config, reporting whether name is one.
func builtin(project, kind, name string, m proto.Message) bool {
	created := timestamppb.New(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	def, req := bucketName(project, "global", defaultID), bucketName(project, "global", requiredID)
	switch kind {
	case kindSink:
		x := m.(*loggingpb.LogSink)
		switch name {
		case scopeName(project) + "/sinks/" + defaultID:
			proto.Merge(x, &loggingpb.LogSink{Name: defaultID, Destination: "logging.googleapis.com/" + def, Filter: defaultFilter, CreateTime: created, UpdateTime: created})
			return true
		case scopeName(project) + "/sinks/" + requiredID:
			proto.Merge(x, &loggingpb.LogSink{Name: requiredID, Destination: "logging.googleapis.com/" + req, Filter: requiredFilter, CreateTime: created, UpdateTime: created})
			return true
		}
	case kindBucket:
		x := m.(*loggingpb.LogBucket)
		switch name {
		case def:
			proto.Merge(x, &loggingpb.LogBucket{Name: def, RetentionDays: 30, LifecycleState: loggingpb.LifecycleState_ACTIVE, CreateTime: created, UpdateTime: created})
			return true
		case req:
			proto.Merge(x, &loggingpb.LogBucket{Name: req, RetentionDays: 400, Locked: true, LifecycleState: loggingpb.LifecycleState_ACTIVE, CreateTime: created, UpdateTime: created})
			return true
		}
	case kindView:
		x := m.(*loggingpb.LogView)
		switch name {
		case def + "/views/" + defaultID:
			proto.Merge(x, &loggingpb.LogView{Name: name, Filter: `SOURCE("` + scopeName(project) + `")`, CreateTime: created, UpdateTime: created})
			return true
		}
	}
	return false
}

// parsed returns a filter parsed, from the cache when it's been seen.
func (s *Service) parsedLocked(q string) (filter, error) {
	if f, ok := s.filters[q]; ok {
		return f, nil
	}
	f, err := parseFilter(q)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if len(s.filters) > 1000 {
		s.filters = map[string]filter{}
	}
	s.filters[q] = f
	return f, nil
}

func randomID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}
