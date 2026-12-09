package pubsub

// Snapshots and seek.
//
// A subscription's rows in pubsub_deliveries are its backlog; acked rows stay
// (acked_at set) only when the subscription retains acked messages. Seeking
// rebuilds the backlog from three sources: the subscription's own rows, the
// topic's message log (pubsub_log), and a snapshot's saved unacked messages.
// The log is written only while something can seek into the past: topic
// retention, or a snapshot on the topic.

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

// maxSnapshotLife is how long a snapshot can last: 7 days, less the age of the
// oldest unacked message when it's taken.
const maxSnapshotLife = 7 * 24 * time.Hour

// snapshotMeta is a snapshot with what seeking to it needs: when it was taken
// and the last message ID published by then. Messages after that ID are
// unacked after a seek; earlier ones are unacked only if saved with the snapshot.
type snapshotMeta struct {
	snap    *pubsubpb.Snapshot
	created time.Time
	maxID   int64
}

func snapshotNotFound(name string) error {
	return status.Errorf(codes.NotFound, "Resource not found (resource=%s).", lastSegment(name))
}

type storedMsg struct {
	id    int64
	data  []byte
	attrs string
	key   string
	pub   int64
}

func queryMsgs(db *sql.DB, query string, args ...any) ([]storedMsg, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storedMsg
	for rows.Next() {
		var m storedMsg
		if err := rows.Scan(&m.id, &m.data, &m.attrs, &m.key, &m.pub); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

const msgColumns = `message_id, data, attributes, ordering_key, publish_time`

// expireSnapshotsLocked deletes snapshots whose time has come, on the service
// clock. Callers hold s.mu.
func (s *Service) expireSnapshotsLocked() error {
	now := s.now()
	for name, m := range s.snaps {
		if m.snap.ExpireTime.AsTime().After(now) {
			continue
		}
		if err := s.removeSnapshotLocked(name); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) removeSnapshotLocked(name string) error {
	db, err := s.db(strings.Split(name, "/")[1])
	if err != nil {
		return err
	}
	for _, q := range []string{`DELETE FROM pubsub_snapshots WHERE name = ?`, `DELETE FROM pubsub_snapshot_messages WHERE snapshot = ?`} {
		if _, err := db.Exec(q, name); err != nil {
			return err
		}
	}
	delete(s.snaps, name)
	return s.deletePolicy(name)
}

func (s *Service) snapshotLocked(name string) (*snapshotMeta, error) {
	if _, _, err := parseName(name, "snapshots"); err != nil {
		return nil, err
	}
	if err := s.expireSnapshotsLocked(); err != nil {
		return nil, err
	}
	m, ok := s.snaps[name]
	if !ok {
		return nil, snapshotNotFound(name)
	}
	return m, nil
}

func (s *Service) CreateSnapshot(_ context.Context, r *pubsubpb.CreateSnapshotRequest) (*pubsubpb.Snapshot, error) {
	if _, _, err := parseName(r.GetName(), "snapshots"); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.expireSnapshotsLocked(); err != nil {
		return nil, err
	}
	if _, exists := s.snaps[r.GetName()]; exists {
		return nil, status.Errorf(codes.AlreadyExists, "Resource already exists in the project (resource=%s).", lastSegment(r.GetName()))
	}
	sub, db, err := s.subForDelivery(r.GetSubscription())
	if err != nil {
		return nil, err
	}
	if sub.Topic == deletedTopic {
		return nil, status.Errorf(codes.FailedPrecondition, "Subscription %s's topic was deleted, so it can't be snapshotted.", lastSegment(sub.Name))
	}
	now := s.now()
	unacked, err := queryMsgs(db, `SELECT `+msgColumns+` FROM pubsub_deliveries WHERE subscription = ? AND acked_at = 0 ORDER BY message_id`, sub.Name)
	if err != nil {
		return nil, err
	}
	expire := now.Add(maxSnapshotLife)
	for _, m := range unacked {
		if e := fromMicros(m.pub).Add(maxSnapshotLife); e.Before(expire) {
			expire = e
		}
	}
	if !expire.After(now) {
		return nil, status.Errorf(codes.FailedPrecondition, "Subscription %s has an unacknowledged message older than 7 days, which a snapshot can't hold. Acknowledge or seek past it first.", lastSegment(sub.Name))
	}
	meta := &snapshotMeta{
		snap: &pubsubpb.Snapshot{
			Name:       r.GetName(),
			Topic:      sub.Topic,
			ExpireTime: timestamppb.New(expire),
			Labels:     r.GetLabels(),
		},
		created: now,
		maxID:   s.lastMsgID,
	}
	sdb, err := s.db(strings.Split(r.GetName(), "/")[1])
	if err != nil {
		return nil, err
	}
	tx, err := sdb.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for _, m := range unacked {
		if _, err := tx.Exec(`INSERT INTO pubsub_snapshot_messages (snapshot, `+msgColumns+`) VALUES (?, ?, ?, ?, ?, ?)`,
			r.GetName(), m.id, m.data, m.attrs, m.key, m.pub); err != nil {
			return nil, err
		}
	}
	if err := saveSnapshot(tx, meta); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.snaps[r.GetName()] = meta
	return proto.Clone(meta.snap).(*pubsubpb.Snapshot), nil
}

func saveSnapshot(db interface {
	Exec(string, ...any) (sql.Result, error)
}, m *snapshotMeta) error {
	data, err := protojson.Marshal(m.snap)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO pubsub_snapshots (name, spec, created, max_message_id) VALUES (?, ?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET spec = excluded.spec`, m.snap.Name, string(data), micros(m.created), m.maxID)
	return err
}

func (s *Service) GetSnapshot(_ context.Context, r *pubsubpb.GetSnapshotRequest) (*pubsubpb.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.snapshotLocked(r.GetSnapshot())
	if err != nil {
		return nil, err
	}
	return proto.Clone(m.snap).(*pubsubpb.Snapshot), nil
}

func (s *Service) ListSnapshots(_ context.Context, r *pubsubpb.ListSnapshotsRequest) (*pubsubpb.ListSnapshotsResponse, error) {
	project, err := parseProject(r.GetProject())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.expireSnapshotsLocked(); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(s.snaps))
	for n := range s.snaps {
		names = append(names, n)
	}
	page, next, err := paginate(s.namesIn(project, "snapshots", names), r.GetPageSize(), r.GetPageToken())
	if err != nil {
		return nil, err
	}
	res := &pubsubpb.ListSnapshotsResponse{NextPageToken: next}
	for _, n := range page {
		res.Snapshots = append(res.Snapshots, proto.Clone(s.snaps[n].snap).(*pubsubpb.Snapshot))
	}
	return res, nil
}

func (s *Service) ListTopicSnapshots(_ context.Context, r *pubsubpb.ListTopicSnapshotsRequest) (*pubsubpb.ListTopicSnapshotsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.topics[r.GetTopic()]; !ok {
		return nil, topicNotFound(r.GetTopic())
	}
	if err := s.expireSnapshotsLocked(); err != nil {
		return nil, err
	}
	var names []string
	for n, m := range s.snaps {
		if m.snap.Topic == r.GetTopic() {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	page, next, err := paginate(names, r.GetPageSize(), r.GetPageToken())
	if err != nil {
		return nil, err
	}
	return &pubsubpb.ListTopicSnapshotsResponse{Snapshots: page, NextPageToken: next}, nil
}

// UpdateSnapshot changes a snapshot's labels or expire time. The expire time
// can't be in the past or more than 7 days from now.
func (s *Service) UpdateSnapshot(_ context.Context, r *pubsubpb.UpdateSnapshotRequest) (*pubsubpb.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, err := s.snapshotLocked(r.GetSnapshot().GetName())
	if err != nil {
		return nil, err
	}
	next := proto.Clone(cur.snap).(*pubsubpb.Snapshot)
	if err := rest.ApplyMask(next, r.GetSnapshot(), r.GetUpdateMask().GetPaths(), "name", "topic"); err != nil {
		return nil, err
	}
	now := s.now()
	if e := next.ExpireTime.AsTime(); !e.After(now) || e.After(now.Add(maxSnapshotLife)) {
		return nil, status.Error(codes.InvalidArgument, "expire_time must be in the future and at most 7 days from now.")
	}
	meta := *cur
	meta.snap = next
	db, err := s.db(strings.Split(next.Name, "/")[1])
	if err != nil {
		return nil, err
	}
	if err := saveSnapshot(db, &meta); err != nil {
		return nil, err
	}
	s.snaps[next.Name] = &meta
	return proto.Clone(next).(*pubsubpb.Snapshot), nil
}

func (s *Service) DeleteSnapshot(_ context.Context, r *pubsubpb.DeleteSnapshotRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.snapshotLocked(r.GetSnapshot()); err != nil {
		return nil, err
	}
	if err := s.removeSnapshotLocked(r.GetSnapshot()); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

// ---- Message log ----

// logCutoffLocked reports whether published messages of topic must be logged,
// and if so how far back to keep them: the topic's retention, or the oldest
// snapshot on it, whichever reaches further. Callers hold s.mu.
func (s *Service) logCutoffLocked(topic string) (time.Time, bool) {
	now := s.now()
	cutoff, need := now, false
	if d := s.topics[topic].GetMessageRetentionDuration(); d != nil {
		cutoff, need = now.Add(-d.AsDuration()), true
	}
	for _, m := range s.snaps {
		if m.snap.Topic == topic {
			need = true
			if m.created.Before(cutoff) {
				cutoff = m.created
			}
		}
	}
	return cutoff, need
}

// ---- Seek ----

func (s *Service) Seek(_ context.Context, r *pubsubpb.SeekRequest) (*pubsubpb.SeekResponse, error) {
	if r.GetTarget() == nil {
		return nil, status.Error(codes.InvalidArgument, "A seek needs a time or a snapshot.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.expireSnapshotsLocked(); err != nil {
		return nil, err
	}
	sub, db, err := s.subForDelivery(r.GetSubscription())
	if err != nil {
		return nil, err
	}
	now := s.now()

	// all collects every message the seek could bring back; unacked says which
	// of them the target leaves unacknowledged.
	all := map[int64]storedMsg{}
	add := func(ms []storedMsg, err error) error {
		for _, m := range ms {
			if _, ok := all[m.id]; !ok {
				all[m.id] = m
			}
		}
		return err
	}
	var unacked func(m storedMsg) bool
	if snapName := r.GetSnapshot(); snapName != "" {
		snap, err := s.snapshotLocked(snapName)
		if err != nil {
			return nil, err
		}
		if snap.snap.Topic != sub.Topic {
			return nil, status.Errorf(codes.InvalidArgument, "Snapshot %s is of topic %s, but subscription %s is on topic %s.",
				lastSegment(snapName), lastSegment(snap.snap.Topic), lastSegment(sub.Name), lastSegment(sub.Topic))
		}
		sdb, err := s.db(strings.Split(snapName, "/")[1])
		if err != nil {
			return nil, err
		}
		saved := map[int64]bool{}
		if err := add(queryMsgs(sdb, `SELECT `+msgColumns+` FROM pubsub_snapshot_messages WHERE snapshot = ?`, snapName)); err != nil {
			return nil, err
		}
		for id := range all {
			saved[id] = true
		}
		unacked = func(m storedMsg) bool { return m.id > snap.maxID || saved[m.id] }
	} else {
		t := r.GetTime().AsTime()
		unacked = func(m storedMsg) bool { return !fromMicros(m.pub).Before(t) }
	}
	if err := add(queryMsgs(db, `SELECT `+msgColumns+` FROM pubsub_deliveries WHERE subscription = ?`, sub.Name)); err != nil {
		return nil, err
	}
	if tdb, err := s.db(strings.Split(sub.Topic, "/")[1]); err == nil {
		if err := add(queryMsgs(tdb, `SELECT `+msgColumns+` FROM pubsub_log WHERE topic = ?`, sub.Topic)); err != nil {
			return nil, err
		}
	}

	have := map[int64]bool{} // rows the subscription holds now
	rows, err := db.Query(`SELECT message_id FROM pubsub_deliveries WHERE subscription = ?`, sub.Name)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		have[id] = true
	}
	rows.Close()

	cutoff := micros(now.Add(-sub.GetMessageRetentionDuration().AsDuration()))
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for id, m := range all {
		var attrs map[string]string
		if err := json.Unmarshal([]byte(m.attrs), &attrs); err != nil {
			return nil, err
		}
		switch {
		case m.pub < cutoff:
			_, err = tx.Exec(`DELETE FROM pubsub_deliveries WHERE subscription = ? AND message_id = ?`, sub.Name, id)
		case !s.filters[sub.Name](attrs):
			// Filtered messages were never stored, and aren't now.
		case unacked(m) && have[id]:
			_, err = tx.Exec(`UPDATE pubsub_deliveries SET acked_at = 0, lease_id = '', deadline = 0, ready_at = 0, attempts = 0
				WHERE subscription = ? AND message_id = ?`, sub.Name, id)
		case unacked(m):
			_, err = tx.Exec(`INSERT INTO pubsub_deliveries (subscription, `+msgColumns+`) VALUES (?, ?, ?, ?, ?, ?)`,
				sub.Name, m.id, m.data, m.attrs, m.key, m.pub)
		case have[id] && sub.RetainAckedMessages:
			_, err = tx.Exec(`UPDATE pubsub_deliveries SET acked_at = CASE WHEN acked_at = 0 THEN ? ELSE acked_at END, lease_id = '', deadline = 0
				WHERE subscription = ? AND message_id = ?`, micros(now), sub.Name, id)
		case have[id]:
			_, err = tx.Exec(`DELETE FROM pubsub_deliveries WHERE subscription = ? AND message_id = ?`, sub.Name, id)
		}
		if err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if err := s.touchSubscriptionLocked(sub.Name); err != nil {
		return nil, err
	}
	s.notifyLocked()
	return &pubsubpb.SeekResponse{}, nil
}
