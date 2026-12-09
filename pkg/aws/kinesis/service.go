// Package kinesis emulates Kinesis Data Streams over awsJson 1.1.
package kinesis

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const TargetPrefix = "Kinesis_20131202"

var steps = []string{
	`CREATE TABLE kinesis_streams (
  region TEXT NOT NULL,
  name TEXT NOT NULL,
  metadata BLOB NOT NULL,
  PRIMARY KEY (region, name)
 )`,
	`CREATE TABLE kinesis_records (
  stream_id TEXT NOT NULL,
  shard_id TEXT NOT NULL,
  seq INTEGER NOT NULL,
  arrived INTEGER NOT NULL,
  partition_key TEXT NOT NULL,
  data BLOB NOT NULL,
  encryption TEXT NOT NULL,
  PRIMARY KEY (stream_id, shard_id, seq)
 )`,
	`CREATE INDEX kinesis_records_by_arrival ON kinesis_records (stream_id, arrived)`,
}

type object = map[string]any
type empty struct{}

type streamRef struct {
	StreamName string
	StreamARN  string
}

type location struct {
	Account, Region, Name string
}

func (l location) arn() string {
	return awslocal.MakeARN("kinesis", l.Region, l.Account, "stream/"+l.Name)
}

type stream struct {
	ID        string
	Created   int64
	Mode      string
	Retention int
	Key       string
	Metrics   []string
	Shards    []shard
	Tags      map[string]string
	Policy    string
	Consumers map[string]*consumer
}

type consumer struct {
	Name    string
	Created int64
	Tags    map[string]string
	Policy  string
}

type Service struct {
	metricSink awslocal.MetricSink
	dbs        *awslocal.DBs
	stateDir   string
	now        func() time.Time
	table      *protocol.Table
	key        string
	keys       KeyService

	// Serialize read-modify-write operations, including delivery and trimming.
	mu sync.Mutex

	subMu         sync.Mutex
	subscriptions map[subscriptionKey]*subscription
	changed       chan struct{}
	stopping      chan struct{}
	stopOnce      sync.Once
}

func Open(stateDir string, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{dbs: awslocal.NewDBs(stateDir, "kinesis", steps), stateDir: stateDir,
		now: now, table: protocol.NewTable("kinesis"), key: uuid.NewString()}
	s.subscriptions = make(map[subscriptionKey]*subscription)
	s.changed = make(chan struct{})
	s.stopping = make(chan struct{})
	s.registerStreams()
	s.registerRecords()
	s.registerResources()
	return s
}

func (s *Service) Close() error {
	s.EndRequests()
	return s.dbs.Close()
}

// Call invokes a Kinesis operation for another local service.
func (s *Service) Call(ctx context.Context, op string, body []byte) ([]byte, error) {
	return s.table.CallJSON(ctx, op, body)
}

// LatestSequence is the sequence number of a shard's newest record, or "0"
// when it has none. Firehose and Lambda record it as where a LATEST start
// begins: reading after it later misses nothing that arrived since, which a
// fresh LATEST iterator (or a timestamp, within one millisecond) can't do.
func (s *Service) LatestSequence(ctx context.Context, streamARN, shardID string) (string, error) {
	l, suffix, err := arnLocation(streamARN)
	if err != nil {
		return "", err
	}
	if suffix != "" {
		return "", invalid("Invalid stream ARN: %s", streamARN)
	}
	var seq string
	err = s.transaction(ctx, l.Account, func(tx *sql.Tx) error {
		st, err := load(ctx, tx, l)
		if err != nil {
			return err
		}
		i := shardIndex(st.Shards, shardID)
		if i < 0 {
			return apiError("ResourceNotFoundException", "Shard %s in stream %s under account %s does not exist.", shardID, l.Name, l.Account)
		}
		seq = sequence(st.Shards[i].Last)
		return nil
	})
	return seq, err
}

func (s *Service) Table() *protocol.Table { return s.table }
func (s *Service) Handler() http.Handler {
	fallback := protocol.JSONHandler(s.table, TargetPrefix, "1.1")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/" && r.Header.Get("X-Amz-Target") == TargetPrefix+".SubscribeToShard" {
			s.subscribe(w, r)
			return
		}
		fallback.ServeHTTP(w, r)
	})
}

func apiError(code, format string, args ...any) error {
	return protocol.Errorf(http.StatusBadRequest, code, format, args...)
}

func invalid(format string, args ...any) error {
	return apiError("InvalidArgumentException", format, args...)
}

func missing(l location) error {
	return apiError("ResourceNotFoundException", "Stream %s under account %s not found.", l.Name, l.Account)
}

var resourceName = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,128}$`)

func arnLocation(raw string) (location, string, error) {
	a, err := awslocal.ParseARN(raw)
	if err != nil || a.Service != "kinesis" || a.Account == "" || a.Region == "" {
		return location{}, "", invalid("Invalid ARN: %s", raw)
	}
	resource, ok := strings.CutPrefix(a.Resource, "stream/")
	name, suffix, hasSuffix := strings.Cut(resource, "/")
	if !ok || !resourceName.MatchString(name) || (hasSuffix && suffix == "") {
		return location{}, "", invalid("Invalid ARN: %s", raw)
	}
	return location{a.Account, a.Region, name}, suffix, nil
}

func (r streamRef) resolve(ctx context.Context) (location, error) {
	c := protocol.CallerFrom(ctx)
	l := location{c.Account, c.Region, r.StreamName}
	if r.StreamARN == "" {
		if !resourceName.MatchString(l.Name) {
			return l, invalid("Invalid stream name: %s", l.Name)
		}
		return l, nil
	}
	a, suffix, err := arnLocation(r.StreamARN)
	if err != nil {
		return a, err
	}
	if suffix != "" || (r.StreamName != "" && r.StreamName != a.Name) {
		return a, invalid("Invalid stream ARN: %s", r.StreamARN)
	}
	// A stream of another account is reachable when its resource policy says
	// so; the edge has checked it, and without IAM enforcement nothing checks.
	if a.Region != c.Region {
		return a, missing(a)
	}
	return a, nil
}

func load(ctx context.Context, tx *sql.Tx, l location) (*stream, error) {
	var data []byte
	err := tx.QueryRowContext(ctx, `SELECT metadata FROM kinesis_streams WHERE region=? AND name=?`, l.Region, l.Name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, missing(l)
	}
	if err != nil {
		return nil, err
	}
	var st stream
	return &st, json.Unmarshal(data, &st)
}

func save(ctx context.Context, tx *sql.Tx, l location, st *stream) error {
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO kinesis_streams VALUES (?,?,?)
 ON CONFLICT(region,name) DO UPDATE SET metadata=excluded.metadata`, l.Region, l.Name, data)
	return err
}

func (s *Service) transaction(ctx context.Context, account string, fn func(*sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.dbs.For(account)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type streamAction[I any] func(context.Context, *sql.Tx, location, *stream, *I) (*object, error)

func streamOp[I any](s *Service, name string, ref func(*I) streamRef, write bool, fn streamAction[I], published ...func(context.Context, location, *I, object)) {
	protocol.Register(s.table, name, func(ctx context.Context, in *I) (*object, error) {
		l, err := ref(in).resolve(ctx)
		if err != nil {
			return nil, err
		}
		var out *object
		err = s.transaction(ctx, l.Account, func(tx *sql.Tx) error {
			st, err := load(ctx, tx, l)
			if err != nil {
				return err
			}
			out, err = fn(ctx, tx, l, st, in)
			if err == nil && write {
				err = save(ctx, tx, l, st)
			}
			return err
		})
		if err == nil && (write || name == "DeleteStream") {
			s.wakeSubscriptions()
		}
		if err == nil && out != nil && len(published) > 0 {
			published[0](ctx, l, in, *out)
		}
		if out == nil {
			out = result(object{})
		}
		return out, err
	})
}

func (r streamRef) ref() streamRef { return r }

func refOf[I interface{ ref() streamRef }](in I) streamRef { return in.ref() }

func result(o object) *object { return &o }

func (s *Service) Tick(ctx context.Context) {
	s.expireSubscriptions()
	if err := s.trim(ctx); err != nil {
		slog.Error("Kinesis retention trim failed", "error", err)
	}
}

func (s *Service) trim(ctx context.Context) error {
	accounts, err := awslocal.ListAccounts(s.stateDir)
	if err != nil {
		return err
	}
	now := s.now()
	var errs []error
	for _, account := range accounts {
		err := s.transaction(ctx, account, func(tx *sql.Tx) error {
			streams, err := scanStreams(ctx, tx, "", "")
			if err != nil {
				return err
			}
			for _, row := range streams {
				cutoff := now.Add(-time.Duration(row.stream.Retention) * time.Hour).UnixMilli()
				if _, err := tx.ExecContext(ctx, `DELETE FROM kinesis_records WHERE stream_id=? AND arrived < ?`, row.stream.ID, cutoff); err != nil {
					return err
				}
			}
			return nil
		})
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (s *Service) Receive(ctx context.Context, arn string, message awslocal.Message) error {
	l, suffix, err := arnLocation(arn)
	if err != nil {
		return err
	}
	if suffix != "" {
		return invalid("Invalid stream ARN: %s", arn)
	}
	body := message.Body
	if body == nil {
		body = []byte{}
	}
	key := message.GroupID
	if key == "" {
		key = uuid.NewString()
	}
	err = s.transaction(ctx, l.Account, func(tx *sql.Tx) error {
		st, err := load(ctx, tx, l)
		if err != nil {
			return err
		}
		if _, err := put(ctx, tx, l, st, recordInput{Data: body, PartitionKey: key}, s.now().UnixMilli()); err != nil {
			return err
		}
		return save(ctx, tx, l, st)
	})
	if err == nil {
		s.wakeSubscriptions()
		s.recordMetrics(ctx, l, 1, len(body))
	}
	return err
}

func (s *Service) SetMetricSink(sink awslocal.MetricSink) { s.metricSink = sink }
