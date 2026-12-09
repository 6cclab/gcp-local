// Package pubsub emulates Cloud Pub/Sub. One implementation of the Publisher
// and Subscriber gRPC services answers both the client libraries (gRPC) and
// REST clients like Terraform (transcoded by pkg/gcp/rest), on the same port.
package pubsub

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/6cclab/stackyard/pkg/gcp/delivery"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
)

const serviceName = "pubsub"

// migrations is the Pub/Sub schema. Append new steps; never edit old ones.
// Specs are the API resources as protojson; times are Unix microseconds.
var migrations = []string{`
CREATE TABLE pubsub_topics (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
CREATE TABLE pubsub_subscriptions (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
-- One row per message waiting in a subscription (messages are copied into
-- each subscription when published). lease_id is the current ack ID, or ''
-- when the message isn't out for delivery.
CREATE TABLE pubsub_deliveries (
	subscription TEXT NOT NULL,
	message_id   INTEGER NOT NULL,
	data         BLOB NOT NULL,
	attributes   TEXT NOT NULL,
	ordering_key TEXT NOT NULL,
	publish_time INTEGER NOT NULL,
	attempts     INTEGER NOT NULL DEFAULT 0,
	lease_id     TEXT NOT NULL DEFAULT '',
	deadline     INTEGER NOT NULL DEFAULT 0,
	ready_at     INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (subscription, message_id)
);
CREATE INDEX pubsub_deliveries_lease ON pubsub_deliveries (subscription, lease_id);
`, `
-- acked_at is set (microseconds) on acked messages a subscription retains
-- (retain_acked_messages), so a seek can bring them back.
ALTER TABLE pubsub_deliveries ADD COLUMN acked_at INTEGER NOT NULL DEFAULT 0;
-- Every message of a topic that retains messages or has snapshots, for seeks.
CREATE TABLE pubsub_log (
	topic        TEXT NOT NULL,
	message_id   INTEGER NOT NULL,
	data         BLOB NOT NULL,
	attributes   TEXT NOT NULL,
	ordering_key TEXT NOT NULL,
	publish_time INTEGER NOT NULL,
	PRIMARY KEY (topic, message_id)
);
CREATE TABLE pubsub_snapshots (
	name           TEXT PRIMARY KEY,
	spec           TEXT NOT NULL,
	created        INTEGER NOT NULL,
	max_message_id INTEGER NOT NULL
);
-- The messages a snapshot found unacknowledged.
CREATE TABLE pubsub_snapshot_messages (
	snapshot     TEXT NOT NULL,
	message_id   INTEGER NOT NULL,
	data         BLOB NOT NULL,
	attributes   TEXT NOT NULL,
	ordering_key TEXT NOT NULL,
	publish_time INTEGER NOT NULL,
	PRIMARY KEY (snapshot, message_id)
);
-- One row per schema revision, oldest first.
CREATE TABLE pubsub_schemas (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	name        TEXT NOT NULL,
	revision_id TEXT NOT NULL,
	spec        TEXT NOT NULL,
	UNIQUE (name, revision_id)
);
`, `
ALTER TABLE pubsub_subscriptions ADD COLUMN last_activity INTEGER;
CREATE TABLE pubsub_sequence (last_id INTEGER NOT NULL);
INSERT INTO pubsub_sequence VALUES (0);
`}

// Defaults the real service fills in when a subscription leaves them unset.
const (
	defaultAckDeadline   = 10
	maxAckDeadline       = 600
	defaultRetention     = 7 * 24 * time.Hour
	defaultExpirationTTL = 31 * 24 * time.Hour
	defaultMaxAttempts   = 5
)

// Service is the Pub/Sub emulator. Topic and subscription specs are held in
// memory and written through to each project's SQLite database; waiting
// messages live only in SQLite.
type Service struct {
	metrics gcplocal.MetricRecorder
	pubsubpb.UnimplementedPublisherServer
	pubsubpb.UnimplementedSubscriberServer
	pubsubpb.UnimplementedSchemaServiceServer

	stateDir string
	now      func() time.Time

	// PullWait is how long a Pull with no messages waits for one to arrive.
	PullWait time.Duration
	// PushClient delivers push subscriptions' messages.
	PushClient *http.Client

	mu            sync.Mutex
	dbs           map[string]*sql.DB
	topics        map[string]*pubsubpb.Topic
	subs          map[string]*pubsubpb.Subscription
	schemas       map[string][]*pubsubpb.Schema // revisions, oldest first
	validators    map[string]validator          // compiled revisions, by name@revision
	snaps         map[string]*snapshotMeta
	filters       map[string]filterFunc
	lastMsgID     int64
	activity      map[string]time.Time
	streams       map[string]map[*streamLeases]struct{}
	keys          topicKeys
	idTokens      delivery.IDTokenSource
	exportAllowed func(member, permission, resource string) bool
	// deadLetterCheck is exportAllowed for dead-letter forwarding.
	deadLetterCheck func(member, permission, resource string) bool
	bt              Bigtable
	changed         chan struct{} // closed and replaced whenever delivery state changes

	// afterPush, if set (by tests, under mu), is called under mu once a push
	// result has been recorded as an ack or a nack.
	afterPush func(acked bool)

	shutdown     chan struct{} // closed by EndRequests
	shutdownOnce sync.Once

	stopPush context.CancelFunc
	pushDone chan struct{}

	// Export subscriptions (see export.go).
	bq         BigQuery
	store      ObjectStore
	batches    map[string]*batch // Cloud Storage subscriptions' next objects
	exportDone chan struct{}
}

// Open loads every project's Pub/Sub state under stateDir and starts push
// delivery. now is the clock for publish times, deadlines and retention; nil
// means time.Now.
func Open(stateDir string, now func() time.Time) (*Service, error) {
	if now == nil {
		now = time.Now
	}
	s := &Service{
		stateDir:   stateDir,
		now:        now,
		PullWait:   5 * time.Second,
		PushClient: &http.Client{Timeout: 60 * time.Second},
		dbs:        map[string]*sql.DB{},
		topics:     map[string]*pubsubpb.Topic{},
		subs:       map[string]*pubsubpb.Subscription{},
		schemas:    map[string][]*pubsubpb.Schema{},
		validators: map[string]validator{},
		snaps:      map[string]*snapshotMeta{},
		filters:    map[string]filterFunc{},
		activity:   map[string]time.Time{},
		streams:    map[string]map[*streamLeases]struct{}{},
		changed:    make(chan struct{}),
		shutdown:   make(chan struct{}),
		batches:    map[string]*batch{},
		exportDone: make(chan struct{}),
	}
	projects, err := gcplocal.ListProjects(stateDir)
	if err != nil {
		return nil, err
	}
	for _, p := range projects {
		if err := s.load(p); err != nil {
			s.closeDBs()
			return nil, fmt.Errorf("load pubsub state for %s: %w", p, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.stopPush, s.pushDone = cancel, make(chan struct{})
	go s.pushLoop(ctx)
	go s.exportLoop(ctx)
	return s, nil
}

func (s *Service) load(project string) error {
	db, err := s.db(project)
	if err != nil {
		return err
	}
	for _, t := range []struct {
		table string
		into  func(spec []byte) error
	}{
		{"pubsub_topics", func(spec []byte) error {
			var topic pubsubpb.Topic
			if err := protojson.Unmarshal(spec, &topic); err != nil {
				return err
			}
			s.topics[topic.Name] = &topic
			return nil
		}},
		{"pubsub_subscriptions", func(spec []byte) error {
			var sub pubsubpb.Subscription
			if err := protojson.Unmarshal(spec, &sub); err != nil {
				return err
			}
			f, err := parseFilter(sub.Filter)
			if err != nil {
				return err
			}
			s.subs[sub.Name], s.filters[sub.Name] = &sub, f
			return nil
		}},
	} {
		rows, err := db.Query(`SELECT spec FROM ` + t.table)
		if err != nil {
			return err
		}
		for rows.Next() {
			var spec []byte
			if err := rows.Scan(&spec); err != nil {
				rows.Close()
				return err
			}
			if err := t.into(spec); err != nil {
				rows.Close()
				return err
			}
		}
		rows.Close()
	}
	if _, err := db.Exec(`UPDATE pubsub_subscriptions SET last_activity = ? WHERE last_activity IS NULL`, micros(s.now())); err != nil {
		return err
	}
	activity, err := db.Query(`SELECT name, last_activity FROM pubsub_subscriptions`)
	if err != nil {
		return err
	}
	for activity.Next() {
		var name string
		var at int64
		if err := activity.Scan(&name, &at); err != nil {
			activity.Close()
			return err
		}
		s.activity[name] = fromMicros(at)
	}
	err = activity.Err()
	activity.Close()
	if err != nil {
		return err
	}
	rows, err := db.Query(`SELECT spec FROM pubsub_schemas ORDER BY id`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var spec []byte
		var sc pubsubpb.Schema
		if err := rows.Scan(&spec); err != nil {
			rows.Close()
			return err
		}
		if err := protojson.Unmarshal(spec, &sc); err != nil {
			rows.Close()
			return err
		}
		s.schemas[sc.Name] = append(s.schemas[sc.Name], &sc)
	}
	rows.Close()
	rows, err = db.Query(`SELECT spec, created, max_message_id FROM pubsub_snapshots`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var spec []byte
		var snap pubsubpb.Snapshot
		var created, maxID int64
		if err := rows.Scan(&spec, &created, &maxID); err != nil {
			rows.Close()
			return err
		}
		if err := protojson.Unmarshal(spec, &snap); err != nil {
			rows.Close()
			return err
		}
		s.snaps[snap.Name] = &snapshotMeta{snap: &snap, created: fromMicros(created), maxID: maxID}
	}
	rows.Close()
	var maxID int64
	if err := db.QueryRow(`SELECT COALESCE(MAX(message_id), 0) FROM pubsub_deliveries`).Scan(&maxID); err != nil {
		return err
	}
	var maxLog int64
	if err := db.QueryRow(`SELECT COALESCE(MAX(message_id), 0) FROM pubsub_log`).Scan(&maxLog); err != nil {
		return err
	}
	var sequence int64
	if err := db.QueryRow(`SELECT last_id FROM pubsub_sequence`).Scan(&sequence); err != nil {
		return err
	}
	s.lastMsgID = max(s.lastMsgID, maxID, maxLog, sequence)
	for _, m := range s.snaps {
		s.lastMsgID = max(s.lastMsgID, m.maxID)
	}
	return nil
}

// EndRequests ends waiting pulls and open streaming pulls, so an HTTP server
// shutdown doesn't wait for them: streams end with UNAVAILABLE, which clients
// retry. Register it with the server's shutdown.
func (s *Service) EndRequests() {
	s.shutdownOnce.Do(func() { close(s.shutdown) })
}

func (s *Service) shuttingDown() bool {
	select {
	case <-s.shutdown:
		return true
	default:
		return false
	}
}

// untilShutdown derives a context that also ends when EndRequests is called.
func (s *Service) untilShutdown(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	go func() {
		select {
		case <-s.shutdown:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// Close stops push delivery and closes the databases.
func (s *Service) Close() error {
	s.stopPush()
	<-s.pushDone
	<-s.exportDone
	s.flushBatches()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeDBs()
}

func (s *Service) closeDBs() error {
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	s.dbs = map[string]*sql.DB{}
	return errors.Join(errs...)
}

// db returns a project's database, opening and migrating it on first use.
// Callers hold s.mu, except during Open.
func (s *Service) db(project string) (*sql.DB, error) {
	if db, ok := s.dbs[project]; ok {
		return db, nil
	}
	db, err := gcplocal.OpenProjectDB(s.stateDir, project)
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, serviceName, migrations); err != nil {
		db.Close()
		return nil, err
	}
	if err := iampolicy.Migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	s.dbs[project] = db
	return db, nil
}

// notifyLocked wakes everything waiting for messages. Callers hold s.mu.
func (s *Service) notifyLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// Wake wakes waiting pulls, streams and push delivery so they look again. The
// service calls it itself on every change; tests call it after moving a
// stepped clock, since a deadline passing on such a clock fires no timer.
func (s *Service) Wake() {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.expireSubscriptionsLocked()
	s.notifyLocked()
}

func (s *Service) saveSpec(table, name string, spec proto.Message) error {
	project := strings.Split(name, "/")[1]
	db, err := s.db(project)
	if err != nil {
		return err
	}
	data, err := protojson.Marshal(spec)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO `+table+` (name, spec) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET spec = excluded.spec`, name, string(data))
	return err
}

func (s *Service) deleteSpec(table, name string) error {
	db, err := s.db(strings.Split(name, "/")[1])
	if err != nil {
		return err
	}
	_, err = db.Exec(`DELETE FROM `+table+` WHERE name = ?`, name)
	return err
}

func topicNotFound(name string) error {
	return status.Errorf(codes.NotFound, "Resource not found (resource=%s).", lastSegment(name))
}

func subscriptionNotFound(name string) error {
	return status.Errorf(codes.NotFound, "Resource not found (resource=%s).", lastSegment(name))
}

func lastSegment(name string) string {
	return name[strings.LastIndex(name, "/")+1:]
}

// ---- Topics ----

func (s *Service) CreateTopic(_ context.Context, t *pubsubpb.Topic) (*pubsubpb.Topic, error) {
	if _, _, err := parseName(t.GetName(), "topics"); err != nil {
		return nil, err
	}
	if err := validateTopic(t); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.topics[t.Name]; exists {
		return nil, status.Errorf(codes.AlreadyExists, "Resource already exists in the project (resource=%s).", lastSegment(t.Name))
	}
	if err := s.checkTopicKey(t); err != nil {
		return nil, err
	}
	if err := s.checkSchemaSettingsLocked(t); err != nil {
		return nil, err
	}
	topic := proto.Clone(t).(*pubsubpb.Topic)
	topic.State = pubsubpb.Topic_ACTIVE
	if err := s.saveSpec("pubsub_topics", topic.Name, topic); err != nil {
		return nil, err
	}
	s.topics[topic.Name] = topic
	return proto.Clone(topic).(*pubsubpb.Topic), nil
}

func validateTopic(t *pubsubpb.Topic) error {
	if d := t.GetMessageRetentionDuration(); d != nil {
		if v := d.AsDuration(); v < 10*time.Minute || v > 31*24*time.Hour {
			return status.Error(codes.InvalidArgument, "message_retention_duration must be between 10 minutes and 31 days.")
		}
	}
	return nil
}

func (s *Service) GetTopic(_ context.Context, r *pubsubpb.GetTopicRequest) (*pubsubpb.Topic, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.topics[r.GetTopic()]
	if !ok {
		return nil, topicNotFound(r.GetTopic())
	}
	return proto.Clone(t).(*pubsubpb.Topic), nil
}

func (s *Service) UpdateTopic(_ context.Context, r *pubsubpb.UpdateTopicRequest) (*pubsubpb.Topic, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.topics[r.GetTopic().GetName()]
	if !ok {
		return nil, topicNotFound(r.GetTopic().GetName())
	}
	next := proto.Clone(cur).(*pubsubpb.Topic)
	if err := rest.ApplyMask(next, r.GetTopic(), r.GetUpdateMask().GetPaths(), "name", "state"); err != nil {
		return nil, err
	}
	if err := validateTopic(next); err != nil {
		return nil, err
	}
	if next.KmsKeyName != cur.KmsKeyName {
		if err := s.checkTopicKey(next); err != nil {
			return nil, err
		}
	}
	if err := s.checkSchemaSettingsLocked(next); err != nil {
		return nil, err
	}
	if err := s.saveSpec("pubsub_topics", next.Name, next); err != nil {
		return nil, err
	}
	s.topics[next.Name] = next
	return proto.Clone(next).(*pubsubpb.Topic), nil
}

func (s *Service) ListTopics(_ context.Context, r *pubsubpb.ListTopicsRequest) (*pubsubpb.ListTopicsResponse, error) {
	project, err := parseProject(r.GetProject())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	names := s.namesIn(project, "topics", s.topicNames())
	page, next, err := paginate(names, r.GetPageSize(), r.GetPageToken())
	if err != nil {
		return nil, err
	}
	res := &pubsubpb.ListTopicsResponse{NextPageToken: next}
	for _, n := range page {
		res.Topics = append(res.Topics, proto.Clone(s.topics[n]).(*pubsubpb.Topic))
	}
	return res, nil
}

func (s *Service) topicNames() []string {
	names := make([]string, 0, len(s.topics))
	for n := range s.topics {
		names = append(names, n)
	}
	return names
}

func (s *Service) subNames() []string {
	names := make([]string, 0, len(s.subs))
	for n := range s.subs {
		names = append(names, n)
	}
	return names
}

// namesIn filters full resource names to one project's, sorted.
func (s *Service) namesIn(project, kind string, names []string) []string {
	prefix := "projects/" + project + "/" + kind + "/"
	var out []string
	for _, n := range names {
		if strings.HasPrefix(n, prefix) {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// paginate pages through sorted names. The token is the last name returned.
func paginate(names []string, size int32, token string) ([]string, string, error) {
	if size <= 0 || size > 1000 {
		size = 1000
	}
	start := 0
	if token != "" {
		start = sort.SearchStrings(names, token)
		if start < len(names) && names[start] == token {
			start++
		}
	}
	end := min(start+int(size), len(names))
	next := ""
	if end < len(names) {
		next = names[end-1]
	}
	return names[start:end], next, nil
}

func (s *Service) ListTopicSubscriptions(_ context.Context, r *pubsubpb.ListTopicSubscriptionsRequest) (*pubsubpb.ListTopicSubscriptionsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.expireSubscriptionsLocked(); err != nil {
		return nil, err
	}
	if _, ok := s.topics[r.GetTopic()]; !ok {
		return nil, topicNotFound(r.GetTopic())
	}
	var names []string
	for n, sub := range s.subs {
		if sub.Topic == r.GetTopic() {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	page, next, err := paginate(names, r.GetPageSize(), r.GetPageToken())
	if err != nil {
		return nil, err
	}
	return &pubsubpb.ListTopicSubscriptionsResponse{Subscriptions: page, NextPageToken: next}, nil
}

// DeleteTopic deletes a topic. Its subscriptions stay, with their topic set to
// "_deleted-topic_", as in Pub/Sub.
func (s *Service) DeleteTopic(_ context.Context, r *pubsubpb.DeleteTopicRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.topics[r.GetTopic()]; !ok {
		return nil, topicNotFound(r.GetTopic())
	}
	for _, sub := range s.subs {
		if sub.Topic == r.GetTopic() {
			sub.Topic = deletedTopic
			if err := s.saveSpec("pubsub_subscriptions", sub.Name, sub); err != nil {
				return nil, err
			}
		}
	}
	for _, m := range s.snaps {
		if m.snap.Topic == r.GetTopic() {
			m.snap.Topic = deletedTopic
			db, err := s.db(strings.Split(m.snap.Name, "/")[1])
			if err == nil {
				err = saveSnapshot(db, m)
			}
			if err != nil {
				return nil, err
			}
		}
	}
	if tdb, err := s.db(strings.Split(r.GetTopic(), "/")[1]); err != nil {
		return nil, err
	} else if _, err := tdb.Exec(`DELETE FROM pubsub_log WHERE topic = ?`, r.GetTopic()); err != nil {
		return nil, err
	}
	if err := s.deleteSpec("pubsub_topics", r.GetTopic()); err != nil {
		return nil, err
	}
	if err := s.deletePolicy(r.GetTopic()); err != nil {
		return nil, err
	}
	delete(s.topics, r.GetTopic())
	return &emptypb.Empty{}, nil
}

// DetachSubscription drops a subscription's messages and stops it receiving
// more; pulls from it then fail.
func (s *Service) DetachSubscription(_ context.Context, r *pubsubpb.DetachSubscriptionRequest) (*pubsubpb.DetachSubscriptionResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.expireSubscriptionsLocked(); err != nil {
		return nil, err
	}
	sub, ok := s.subs[r.GetSubscription()]
	if !ok {
		return nil, subscriptionNotFound(r.GetSubscription())
	}
	sub.Detached = true
	if err := s.saveSpec("pubsub_subscriptions", sub.Name, sub); err != nil {
		return nil, err
	}
	if err := s.dropDeliveries(sub.Name); err != nil {
		return nil, err
	}
	return &pubsubpb.DetachSubscriptionResponse{}, nil
}

func (s *Service) dropDeliveries(sub string) error {
	db, err := s.db(strings.Split(sub, "/")[1])
	if err != nil {
		return err
	}
	_, err = db.Exec(`DELETE FROM pubsub_deliveries WHERE subscription = ?`, sub)
	return err
}

// ---- Subscriptions ----

func (s *Service) CreateSubscription(_ context.Context, in *pubsubpb.Subscription) (*pubsubpb.Subscription, error) {
	if _, _, err := parseName(in.GetName(), "subscriptions"); err != nil {
		return nil, err
	}
	sub := proto.Clone(in).(*pubsubpb.Subscription)
	fillSubscriptionDefaults(sub)
	if err := validateSubscription(sub); err != nil {
		return nil, err
	}
	filter, err := parseFilter(sub.Filter)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.expireSubscriptionsLocked(); err != nil {
		return nil, err
	}
	if _, exists := s.subs[sub.Name]; exists {
		return nil, status.Errorf(codes.AlreadyExists, "Resource already exists in the project (resource=%s).", lastSegment(sub.Name))
	}
	if _, ok := s.topics[sub.Topic]; !ok {
		return nil, topicNotFound(sub.Topic)
	}
	if dl := sub.GetDeadLetterPolicy().GetDeadLetterTopic(); dl != "" {
		if _, ok := s.topics[dl]; !ok {
			return nil, topicNotFound(dl)
		}
	}
	if err := s.checkExportTopicLocked(sub); err != nil {
		return nil, err
	}
	sub.State = pubsubpb.Subscription_ACTIVE
	if err := s.saveActiveSubscriptionLocked(sub, true); err != nil {
		return nil, err
	}
	s.subs[sub.Name], s.filters[sub.Name] = sub, filter
	s.notifyLocked()
	return proto.Clone(sub).(*pubsubpb.Subscription), nil
}

// fillSubscriptionDefaults sets what Pub/Sub returns for fields left unset.
func fillSubscriptionDefaults(sub *pubsubpb.Subscription) {
	if sub.AckDeadlineSeconds == 0 {
		sub.AckDeadlineSeconds = defaultAckDeadline
	}
	if sub.MessageRetentionDuration == nil {
		sub.MessageRetentionDuration = durationpb.New(defaultRetention)
	}
	if sub.ExpirationPolicy == nil {
		sub.ExpirationPolicy = &pubsubpb.ExpirationPolicy{Ttl: durationpb.New(defaultExpirationTTL)}
	}
	if dl := sub.DeadLetterPolicy; dl != nil && dl.MaxDeliveryAttempts == 0 {
		dl.MaxDeliveryAttempts = defaultMaxAttempts
	}
	if c := sub.BigtableConfig; c != nil && c.State == pubsubpb.BigtableConfig_STATE_UNSPECIFIED {
		c.State = pubsubpb.BigtableConfig_ACTIVE
	}
	if c := sub.BigqueryConfig; c != nil && c.State == pubsubpb.BigQueryConfig_STATE_UNSPECIFIED {
		c.State = pubsubpb.BigQueryConfig_ACTIVE
	}
	if c := sub.CloudStorageConfig; c != nil && c.State == pubsubpb.CloudStorageConfig_STATE_UNSPECIFIED {
		c.State = pubsubpb.CloudStorageConfig_ACTIVE
	}
}

func validateSubscription(sub *pubsubpb.Subscription) error {
	if ttl := sub.GetExpirationPolicy().GetTtl(); ttl != nil {
		if ttl.CheckValid() != nil || ttl.AsDuration() < 24*time.Hour {
			return status.Error(codes.InvalidArgument, "expiration_policy.ttl must be at least 1 day.")
		}
		if ttl.AsDuration() < sub.GetMessageRetentionDuration().AsDuration() {
			return status.Error(codes.InvalidArgument, "expiration_policy.ttl must be at least as long as message_retention_duration.")
		}
	}
	if sub.AckDeadlineSeconds < defaultAckDeadline || sub.AckDeadlineSeconds > maxAckDeadline {
		return status.Errorf(codes.InvalidArgument, "Invalid ack_deadline_seconds (%d): must be between 10 and 600.", sub.AckDeadlineSeconds)
	}
	if v := sub.MessageRetentionDuration.AsDuration(); v < 10*time.Minute || v > 31*24*time.Hour {
		return status.Error(codes.InvalidArgument, "message_retention_duration must be between 10 minutes and 31 days.")
	}
	if dl := sub.DeadLetterPolicy; dl != nil {
		if _, _, err := parseName(dl.DeadLetterTopic, "topics"); err != nil {
			return err
		}
		if dl.MaxDeliveryAttempts < 5 || dl.MaxDeliveryAttempts > 100 {
			return status.Error(codes.InvalidArgument, "dead_letter_policy.max_delivery_attempts must be between 5 and 100.")
		}
	}
	if rp := sub.RetryPolicy; rp != nil {
		minB, maxB := rp.MinimumBackoff.AsDuration(), rp.MaximumBackoff.AsDuration()
		if (rp.MinimumBackoff != nil && (minB < 0 || minB > 600*time.Second)) || (rp.MaximumBackoff != nil && (maxB < 0 || maxB > 600*time.Second)) {
			return status.Error(codes.InvalidArgument, "retry_policy backoffs must be between 0 and 600 seconds.")
		}
	}
	if sub.EnableExactlyOnceDelivery && sub.GetPushConfig().GetPushEndpoint() != "" {
		return status.Error(codes.InvalidArgument, "Exactly-once delivery works with pull subscriptions only. Remove the push endpoint or turn exactly-once delivery off.")
	}
	if sub.GetPushConfig().GetNoWrapper().GetWriteMetadata() {
		return status.Error(codes.Unimplemented, "gcp-local doesn't emulate push_config.no_wrapper.write_metadata.")
	}
	return validateExport(sub)
}

func (s *Service) GetSubscription(_ context.Context, r *pubsubpb.GetSubscriptionRequest) (*pubsubpb.Subscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.expireSubscriptionsLocked(); err != nil {
		return nil, err
	}
	sub, ok := s.subs[r.GetSubscription()]
	if !ok {
		return nil, subscriptionNotFound(r.GetSubscription())
	}
	return proto.Clone(sub).(*pubsubpb.Subscription), nil
}

func (s *Service) UpdateSubscription(_ context.Context, r *pubsubpb.UpdateSubscriptionRequest) (*pubsubpb.Subscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.expireSubscriptionsLocked(); err != nil {
		return nil, err
	}
	cur, ok := s.subs[r.GetSubscription().GetName()]
	if !ok {
		return nil, subscriptionNotFound(r.GetSubscription().GetName())
	}
	next := proto.Clone(cur).(*pubsubpb.Subscription)
	if err := rest.ApplyMask(next, r.GetSubscription(), r.GetUpdateMask().GetPaths(), "name", "topic", "state"); err != nil {
		return nil, err
	}
	fillSubscriptionDefaults(next)
	if err := validateSubscription(next); err != nil {
		return nil, err
	}
	filter, err := parseFilter(next.Filter)
	if err != nil {
		return nil, err
	}
	if err := s.checkExportTopicLocked(next); err != nil {
		return nil, err
	}
	if err := s.saveActiveSubscriptionLocked(next, false); err != nil {
		return nil, err
	}
	if cur.RetainAckedMessages && !next.RetainAckedMessages {
		db, err := s.db(strings.Split(next.Name, "/")[1])
		if err != nil {
			return nil, err
		}
		if _, err := db.Exec(`DELETE FROM pubsub_deliveries WHERE subscription = ? AND acked_at > 0`, next.Name); err != nil {
			return nil, err
		}
	}
	s.subs[next.Name], s.filters[next.Name] = next, filter
	s.notifyLocked() // push config or deadlines may have changed
	return proto.Clone(next).(*pubsubpb.Subscription), nil
}

func (s *Service) ListSubscriptions(_ context.Context, r *pubsubpb.ListSubscriptionsRequest) (*pubsubpb.ListSubscriptionsResponse, error) {
	project, err := parseProject(r.GetProject())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.expireSubscriptionsLocked(); err != nil {
		return nil, err
	}
	page, next, err := paginate(s.namesIn(project, "subscriptions", s.subNames()), r.GetPageSize(), r.GetPageToken())
	if err != nil {
		return nil, err
	}
	res := &pubsubpb.ListSubscriptionsResponse{NextPageToken: next}
	for _, n := range page {
		res.Subscriptions = append(res.Subscriptions, proto.Clone(s.subs[n]).(*pubsubpb.Subscription))
	}
	return res, nil
}

func (s *Service) DeleteSubscription(_ context.Context, r *pubsubpb.DeleteSubscriptionRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.expireSubscriptionsLocked(); err != nil {
		return nil, err
	}
	if _, ok := s.subs[r.GetSubscription()]; !ok {
		return nil, subscriptionNotFound(r.GetSubscription())
	}
	if err := s.deleteSubscriptionLocked(r.GetSubscription()); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

func (s *Service) deleteSubscriptionLocked(name string) error {
	db, err := s.db(strings.Split(name, "/")[1])
	if err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, query := range []string{
		`DELETE FROM pubsub_deliveries WHERE subscription = ?`,
		`DELETE FROM pubsub_subscriptions WHERE name = ?`,
		`DELETE FROM iam_policies WHERE resource = ?`,
	} {
		if _, err := tx.Exec(query, name); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	delete(s.subs, name)
	delete(s.filters, name)
	delete(s.activity, name)
	delete(s.streams, name)
	delete(s.batches, name)
	s.notifyLocked()
	return nil
}

func (s *Service) ModifyPushConfig(_ context.Context, r *pubsubpb.ModifyPushConfigRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.expireSubscriptionsLocked(); err != nil {
		return nil, err
	}
	sub, ok := s.subs[r.GetSubscription()]
	if !ok {
		return nil, subscriptionNotFound(r.GetSubscription())
	}
	if sub.EnableExactlyOnceDelivery && r.GetPushConfig().GetPushEndpoint() != "" {
		return nil, status.Error(codes.InvalidArgument, "Exactly-once delivery works with pull subscriptions only. Turn exactly-once delivery off to use a push endpoint.")
	}
	if isExport(sub) && r.GetPushConfig().GetPushEndpoint() != "" {
		return nil, status.Errorf(codes.FailedPrecondition, "Subscription %s writes its messages to %s. It can't also push them.", lastSegment(sub.Name), exportKind(sub))
	}
	next := proto.Clone(sub).(*pubsubpb.Subscription)
	next.PushConfig = r.GetPushConfig()
	if err := validateSubscription(next); err != nil {
		return nil, err
	}
	if err := s.saveActiveSubscriptionLocked(next, false); err != nil {
		return nil, err
	}
	s.subs[sub.Name] = next
	s.notifyLocked()
	return &emptypb.Empty{}, nil
}
