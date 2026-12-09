package pubsub

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/gcp/delivery"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const maxMessageBytes = 10 << 20

func micros(t time.Time) int64 { return t.UnixMicro() }

func fromMicros(us int64) time.Time { return time.UnixMicro(us).UTC() }

func newLeaseID(messageID int64) string {
	b := make([]byte, 8)
	rand.Read(b)
	return strconv.FormatInt(messageID, 10) + "-" + hex.EncodeToString(b)
}

// ---- Publish ----

func (s *Service) Publish(ctx context.Context, r *pubsubpb.PublishRequest) (response *pubsubpb.PublishResponse, result error) {
	defer func() {
		project, topic, ok := strings.Cut(strings.TrimPrefix(r.GetTopic(), "projects/"), "/topics/")
		if !ok || len(r.GetMessages()) == 0 {
			return
		}
		s.mu.Lock()
		record := s.metrics
		s.mu.Unlock()
		if record == nil {
			return
		}
		code := "success"
		if result != nil {
			code = map[codes.Code]string{codes.InvalidArgument: "invalid_argument", codes.NotFound: "not_found", codes.Unavailable: "unavailable"}[status.Code(result)]
			if code == "" {
				code = "internal"
			}
		}
		record(gcplocal.ServiceMetric{Project: project, Type: "pubsub.googleapis.com/topic/send_message_operation_count",
			ResourceType: "pubsub_topic", ResourceLabels: map[string]string{"topic_id": topic},
			Labels: map[string]string{"response_code": code}, Value: float64(len(r.GetMessages()))})
	}()
	if len(r.GetMessages()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "The request contains no messages.")
	}
	size := 0
	for _, m := range r.GetMessages() {
		if len(m.GetData()) == 0 && len(m.GetAttributes()) == 0 {
			return nil, status.Error(codes.InvalidArgument, "Some messages are empty: each message needs data or at least one attribute.")
		}
		for k := range m.GetAttributes() {
			if strings.HasPrefix(k, "goog") || len(k) > 256 {
				return nil, status.Errorf(codes.InvalidArgument, "Invalid attribute key %q: keys can't start with \"goog\" and must be at most 256 bytes.", k)
			}
		}
		size += messageSize(m)
	}
	if size > maxMessageBytes {
		return nil, status.Error(codes.InvalidArgument, "The request is larger than 10 MB.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	topic, ok := s.topics[r.GetTopic()]
	if !ok {
		return nil, topicNotFound(r.GetTopic())
	}
	if err := checkPublishRegion(ctx, topic.GetMessageStoragePolicy()); err != nil {
		return nil, err
	}
	msgs, err := s.validatePublishLocked(topic, r.GetMessages())
	if err != nil {
		return nil, err
	}
	ids, err := s.publishLocked(r.GetTopic(), msgs)
	if err != nil {
		return nil, err
	}
	s.notifyLocked()
	return &pubsubpb.PublishResponse{MessageIds: ids}, nil
}

func messageSize(m *pubsubpb.PubsubMessage) int {
	n := len(m.GetData()) + len(m.GetOrderingKey())
	for k, v := range m.GetAttributes() {
		n += len(k) + len(v)
	}
	return n
}

// publishLocked assigns message IDs and copies each message into every
// attached subscription whose filter it passes (Pub/Sub acknowledges filtered
// messages for you, so they're never stored). Callers hold s.mu.
func (s *Service) publishLocked(topic string, msgs []*pubsubpb.PubsubMessage) ([]string, error) {
	if err := s.checkTopicKey(s.topics[topic]); err != nil {
		return nil, err
	}
	if _, err := s.expireSubscriptionsLocked(); err != nil {
		return nil, err
	}
	now := s.now()
	db, err := s.db(strings.Split(topic, "/")[1])
	if err != nil {
		return nil, err
	}
	firstID := s.lastMsgID + 1
	lastID := s.lastMsgID + int64(len(msgs))
	if _, err := db.Exec(`UPDATE pubsub_sequence SET last_id = ?`, lastID); err != nil {
		return nil, err
	}
	s.lastMsgID = lastID
	ids := make([]string, len(msgs))
	type row struct {
		id    int64
		attrs []byte
		msg   *pubsubpb.PubsubMessage
	}
	rows := make([]row, len(msgs))
	for i, m := range msgs {
		id := firstID + int64(i)
		attrs, err := json.Marshal(nonNilMap(m.GetAttributes()))
		if err != nil {
			return nil, err
		}
		rows[i] = row{id, attrs, m}
		ids[i] = strconv.FormatInt(id, 10)
	}
	if err := s.expireSnapshotsLocked(); err != nil {
		return nil, err
	}
	if err := s.logLocked(topic, func(tx *sql.Tx) error {
		for _, r := range rows {
			if _, err := tx.Exec(`INSERT INTO pubsub_log (topic, message_id, data, attributes, ordering_key, publish_time)
				VALUES (?, ?, ?, ?, ?, ?)`, topic, r.id, append([]byte{}, r.msg.GetData()...), string(r.attrs), r.msg.GetOrderingKey(), micros(now)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for name, sub := range s.subs {
		if sub.Topic != topic || sub.Detached {
			continue
		}
		db, err := s.db(strings.Split(name, "/")[1])
		if err != nil {
			return nil, err
		}
		tx, err := db.Begin()
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if !s.filters[name](r.msg.GetAttributes()) {
				continue
			}
			if _, err := tx.Exec(`INSERT INTO pubsub_deliveries (subscription, message_id, data, attributes, ordering_key, publish_time)
				VALUES (?, ?, ?, ?, ?, ?)`, name, r.id, append([]byte{}, r.msg.GetData()...), string(r.attrs), r.msg.GetOrderingKey(), micros(now)); err != nil {
				tx.Rollback()
				return nil, err
			}
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

func nonNilMap(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

// ---- Leasing ----

// leaseLocked leases up to max deliverable messages of sub for deadline, and
// forwards messages that ran out of delivery attempts to the dead-letter
// topic. It also returns when the next message becomes deliverable (zero if
// none is waiting on time). Callers hold s.mu.
func (s *Service) leaseLocked(sub *pubsubpb.Subscription, max int, deadline time.Duration) ([]*pubsubpb.ReceivedMessage, time.Time, error) {
	db, err := s.db(strings.Split(sub.Name, "/")[1])
	if err != nil {
		return nil, time.Time{}, err
	}
	now := s.now()
	cutoff := now.Add(-sub.GetMessageRetentionDuration().AsDuration())
	if _, err := db.Exec(`DELETE FROM pubsub_deliveries WHERE subscription = ? AND publish_time < ?`, sub.Name, micros(cutoff)); err != nil {
		return nil, time.Time{}, err
	}

	rows, err := db.Query(`SELECT message_id, ordering_key, attempts, lease_id, deadline, ready_at
		FROM pubsub_deliveries WHERE subscription = ? AND acked_at = 0 ORDER BY message_id`, sub.Name)
	if err != nil {
		return nil, time.Time{}, err
	}
	rp := sub.GetRetryPolicy()
	dl := sub.GetDeadLetterPolicy()
	forward := dl != nil && s.deadLetterAllowed(sub)
	var pend []pending
	var attempts []int64
	var deadLetter []int64
	var next time.Time
	for rows.Next() {
		var p pending
		var n, dline, ready int64
		var lease string
		if err := rows.Scan(&p.MessageID, &p.OrderingKey, &n, &lease, &dline, &ready); err != nil {
			rows.Close()
			return nil, time.Time{}, err
		}
		p.ReadyAt = fromMicros(ready)
		if lease != "" {
			// Out for delivery: leased until the deadline, then (after any
			// retry backoff) ready again.
			d := fromMicros(dline)
			p.Leased = d.After(now)
			p.ReadyAt = d.Add(backoff(rp.GetMinimumBackoff().AsDuration(), rp.GetMaximumBackoff().AsDuration(), rp != nil, n))
		}
		isReady := !p.Leased && !p.ReadyAt.After(now)
		if isReady && forward && n >= int64(dl.MaxDeliveryAttempts) {
			deadLetter = append(deadLetter, p.MessageID)
			continue
		}
		if !isReady && (next.IsZero() || p.ReadyAt.Before(next)) {
			next = p.ReadyAt
		}
		pend = append(pend, p)
		attempts = append(attempts, n)
	}
	rows.Close()

	if len(deadLetter) > 0 {
		if err := s.forwardDeadLettersLocked(db, sub, deadLetter); status.Code(err) == codes.FailedPrecondition {
			retry := now.Add(10 * time.Second)
			if next.IsZero() || retry.Before(next) {
				next = retry
			}
		} else if err != nil {
			return nil, time.Time{}, err
		}
	}

	var out []*pubsubpb.ReceivedMessage
	for _, i := range deliverable(pend, now, sub.EnableMessageOrdering, max) {
		p := pend[i]
		lease := newLeaseID(p.MessageID)
		var data []byte
		var attrs string
		var published int64
		if err := db.QueryRow(`SELECT data, attributes, publish_time FROM pubsub_deliveries WHERE subscription = ? AND message_id = ?`,
			sub.Name, p.MessageID).Scan(&data, &attrs, &published); err != nil {
			return nil, time.Time{}, err
		}
		if _, err := db.Exec(`UPDATE pubsub_deliveries SET attempts = attempts + 1, lease_id = ?, deadline = ?, ready_at = 0
			WHERE subscription = ? AND message_id = ?`, lease, micros(now.Add(deadline)), sub.Name, p.MessageID); err != nil {
			return nil, time.Time{}, err
		}
		msg := &pubsubpb.PubsubMessage{
			Data:        data,
			MessageId:   strconv.FormatInt(p.MessageID, 10),
			PublishTime: timestamppb.New(fromMicros(published)),
			OrderingKey: p.OrderingKey,
		}
		if err := json.Unmarshal([]byte(attrs), &msg.Attributes); err != nil {
			return nil, time.Time{}, err
		}
		if len(msg.Attributes) == 0 {
			msg.Attributes = nil
		}
		rm := &pubsubpb.ReceivedMessage{AckId: lease, Message: msg}
		if dl != nil {
			rm.DeliveryAttempt = int32(attempts[i] + 1)
		}
		out = append(out, rm)
	}
	return out, next, nil
}

// deadLetterAllowed reports whether a subscription's dead letters may be
// forwarded. When IAM is enforced, Pub/Sub does it as its service agent of
// the subscription's project, which needs to publish to the dead-letter topic
// and to consume from the subscription; without both, nothing is forwarded
// and the messages keep being redelivered, as in Google Cloud.
func (s *Service) deadLetterAllowed(sub *pubsubpb.Subscription) bool {
	if s.deadLetterCheck == nil {
		return true
	}
	agent := "serviceAccount:service-" + gcplocal.ProjectNumber(strings.Split(sub.Name, "/")[1]) + "@gcp-sa-pubsub.iam.gserviceaccount.com"
	return s.deadLetterCheck(agent, "pubsub.topics.publish", sub.GetDeadLetterPolicy().GetDeadLetterTopic()) &&
		s.deadLetterCheck(agent, "pubsub.subscriptions.consume", sub.Name)
}

// SetDeadLetterCheck makes dead-letter forwarding need the Pub/Sub service
// agent's permissions (see deadLetterAllowed): allowed reports whether a
// member ("serviceAccount:…") holds a permission on a resource. Without it
// (IAM not enforced) nothing is checked.
func (s *Service) SetDeadLetterCheck(allowed func(member, permission, resource string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deadLetterCheck = allowed
	s.notifyLocked()
}

// forwardDeadLettersLocked republishes messages to the subscription's
// dead-letter topic and removes them from the subscription.
func (s *Service) forwardDeadLettersLocked(db *sql.DB, sub *pubsubpb.Subscription, ids []int64) error {
	topic := sub.GetDeadLetterPolicy().GetDeadLetterTopic()
	var msgs []*pubsubpb.PubsubMessage
	for _, id := range ids {
		var data []byte
		var attrs, key string
		if err := db.QueryRow(`SELECT data, attributes, ordering_key FROM pubsub_deliveries WHERE subscription = ? AND message_id = ?`,
			sub.Name, id).Scan(&data, &attrs, &key); err != nil {
			return err
		}
		m := &pubsubpb.PubsubMessage{Data: data, OrderingKey: key}
		if err := json.Unmarshal([]byte(attrs), &m.Attributes); err != nil {
			return err
		}
		msgs = append(msgs, m)
	}
	if _, ok := s.topics[topic]; ok {
		if _, err := s.publishLocked(topic, msgs); err != nil {
			return err
		}
	}
	// A deleted dead-letter topic drops the messages, as Pub/Sub does.
	for _, id := range ids {
		if _, err := db.Exec(`DELETE FROM pubsub_deliveries WHERE subscription = ? AND message_id = ?`, sub.Name, id); err != nil {
			return err
		}
	}
	s.notifyLocked()
	return nil
}

// ---- Ack, nack, deadlines ----

func (s *Service) subForDelivery(name string) (*pubsubpb.Subscription, *sql.DB, error) {
	if _, err := s.expireSubscriptionsLocked(); err != nil {
		return nil, nil, err
	}
	sub, ok := s.subs[name]
	if !ok {
		return nil, nil, subscriptionNotFound(name)
	}
	if sub.Detached {
		return nil, nil, status.Errorf(codes.FailedPrecondition, "Subscription %s is detached.", lastSegment(name))
	}
	db, err := s.db(strings.Split(name, "/")[1])
	return sub, db, err
}

func (s *Service) Acknowledge(_ context.Context, r *pubsubpb.AcknowledgeRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	failed, err := s.ackLocked(r.GetSubscription(), r.GetAckIds())
	if err != nil {
		return nil, err
	}
	if err := failed.err(); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

// The metadata values Pub/Sub's client libraries read from an exactly-once
// subscription's failed ack IDs. Anything starting with "TRANSIENT_" is
// retried by the client; the invalid-ack-ID value fails the ack for good.
const (
	invalidAckID     = "PERMANENT_FAILURE_INVALID_ACK_ID"
	ackFailureReason = "EXACTLY_ONCE_ACKID_FAILURE"
)

// ackFailures maps the ack IDs an exactly-once subscription refused to why.
type ackFailures map[string]string

// err is nil when nothing failed. Otherwise it's the FAILED_PRECONDITION
// error with an ErrorInfo detail listing each failed ack ID, which is how the
// client libraries tell which acks of a batch went through.
func (f ackFailures) err() error {
	if len(f) == 0 {
		return nil
	}
	st := status.New(codes.FailedPrecondition, "Some of the ack IDs in the request failed. The error details say which, and why.")
	if withDetails, err := st.WithDetails(&errdetails.ErrorInfo{
		Reason:   ackFailureReason,
		Domain:   "pubsub.googleapis.com",
		Metadata: f,
	}); err == nil {
		st = withDetails
	}
	return st.Err()
}

func (f *ackFailures) add(id string) {
	if *f == nil {
		*f = ackFailures{}
	}
	(*f)[id] = invalidAckID
}

// leaseValidLocked reports whether ackID is a live lease on sub: it names a
// message the subscription still holds out for delivery, and its deadline
// hasn't passed. Callers hold s.mu.
func (s *Service) leaseValidLocked(db interface {
	QueryRow(string, ...any) *sql.Row
}, subName, ackID string, now time.Time) (bool, error) {
	var deadline int64
	err := db.QueryRow(`SELECT deadline FROM pubsub_deliveries WHERE subscription = ? AND lease_id = ? AND acked_at = 0`, subName, ackID).Scan(&deadline)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil && fromMicros(deadline).After(now), err
}

// ackLocked removes acknowledged messages (or, when the subscription retains
// them, marks them acked). Ack IDs from an expired lease no longer match and
// are ignored, as in Pub/Sub, except on an exactly-once subscription: there an
// ack ID is good once, until its deadline, and the others come back as
// failures. Callers hold s.mu.
func (s *Service) ackLocked(subName string, ackIDs []string) (ackFailures, error) {
	sub, db, err := s.subForDelivery(subName)
	if err != nil {
		return nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := s.now()
	var activity bool
	var failed ackFailures
	for _, id := range ackIDs {
		if sub.EnableExactlyOnceDelivery {
			ok, err := s.leaseValidLocked(tx, subName, id, now)
			if err != nil {
				return nil, err
			}
			if !ok {
				failed.add(id)
				continue
			}
		}
		if id == "" {
			continue // unleased messages have an empty lease_id
		}
		var result sql.Result
		if sub.RetainAckedMessages {
			result, err = tx.Exec(`UPDATE pubsub_deliveries SET acked_at = ?, lease_id = '', deadline = 0 WHERE subscription = ? AND lease_id = ? AND acked_at = 0`,
				micros(now), subName, id)
		} else {
			result, err = tx.Exec(`DELETE FROM pubsub_deliveries WHERE subscription = ? AND lease_id = ?`, subName, id)
		}
		if err != nil {
			return nil, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		activity = activity || count > 0
	}
	if activity {
		if _, err := tx.Exec(`UPDATE pubsub_subscriptions SET last_activity = ? WHERE name = ?`, micros(now), subName); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if activity {
		s.activity[subName] = now
	}
	s.notifyLocked() // an ack can unblock the next message with the same ordering key
	return failed, nil
}

func (s *Service) ModifyAckDeadline(_ context.Context, r *pubsubpb.ModifyAckDeadlineRequest) (*emptypb.Empty, error) {
	if r.GetAckDeadlineSeconds() < 0 || r.GetAckDeadlineSeconds() > maxAckDeadline {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid ack_deadline_seconds (%d): must be between 0 and 600.", r.GetAckDeadlineSeconds())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	failed, err := s.modifyLocked(r.GetSubscription(), r.GetAckIds(), r.GetAckDeadlineSeconds(), false)
	if err != nil {
		return nil, err
	}
	if err := failed.err(); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

// modifyLocked extends leases, or with seconds == 0 nacks them: the messages
// become ready again after the retry policy's backoff (push delivery always
// backs off). Like acks, exactly-once subscriptions report ack IDs whose lease
// is gone as failures. Callers hold s.mu.
func (s *Service) modifyLocked(subName string, ackIDs []string, seconds int32, push bool) (ackFailures, error) {
	sub, db, err := s.subForDelivery(subName)
	if err != nil {
		return nil, err
	}
	now := s.now()
	rp := sub.GetRetryPolicy()
	var failed ackFailures
	for _, id := range ackIDs {
		if sub.EnableExactlyOnceDelivery {
			ok, err := s.leaseValidLocked(db, subName, id, now)
			if err != nil {
				return nil, err
			}
			if !ok {
				failed.add(id)
				continue
			}
		}
		if id == "" {
			continue
		}
		if seconds > 0 {
			if _, err := db.Exec(`UPDATE pubsub_deliveries SET deadline = ? WHERE subscription = ? AND lease_id = ?`,
				micros(now.Add(time.Duration(seconds)*time.Second)), subName, id); err != nil {
				return nil, err
			}
			continue
		}
		var attempts int64
		err := db.QueryRow(`SELECT attempts FROM pubsub_deliveries WHERE subscription = ? AND lease_id = ?`, subName, id).Scan(&attempts)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return nil, err
		}
		ready := now.Add(backoff(rp.GetMinimumBackoff().AsDuration(), rp.GetMaximumBackoff().AsDuration(), rp != nil || push, attempts))
		if _, err := db.Exec(`UPDATE pubsub_deliveries SET lease_id = '', deadline = 0, ready_at = ? WHERE subscription = ? AND lease_id = ?`,
			micros(ready), subName, id); err != nil {
			return nil, err
		}
	}
	s.notifyLocked()
	return failed, nil
}

// ---- Pull ----

func (s *Service) Pull(ctx context.Context, r *pubsubpb.PullRequest) (*pubsubpb.PullResponse, error) {
	if r.GetMaxMessages() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "max_messages must be greater than 0.")
	}
	ctx, cancel := s.untilShutdown(ctx)
	defer cancel()
	giveUp := time.NewTimer(s.PullWait)
	defer giveUp.Stop()
	first := true
	for {
		s.mu.Lock()
		sub, _, err := s.subForDelivery(r.GetSubscription())
		var msgs []*pubsubpb.ReceivedMessage
		var next time.Time
		if err == nil && isExport(sub) {
			err = exportPullError(sub)
		}
		if err == nil && first {
			err = s.touchSubscriptionLocked(sub.Name)
			first = false
		}
		if err == nil {
			msgs, next, err = s.leaseLocked(sub, int(r.GetMaxMessages()), time.Duration(sub.AckDeadlineSeconds)*time.Second)
		}
		changed := s.changed
		now := s.now()
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if len(msgs) > 0 || r.GetReturnImmediately() {
			return &pubsubpb.PullResponse{ReceivedMessages: msgs}, nil
		}
		if !waitForChange(ctx, changed, giveUp.C, next, now) {
			return &pubsubpb.PullResponse{}, nil
		}
	}
}

// waitForChange waits until delivery state changes, the next message becomes
// ready (next, if set, on the service clock), or the request ends. It returns
// false when the caller should stop: ctx is done or giveUp fired.
func waitForChange(ctx context.Context, changed <-chan struct{}, giveUp <-chan time.Time, next, now time.Time) bool {
	var ready <-chan time.Time
	if !next.IsZero() {
		t := time.NewTimer(max(next.Sub(now), time.Millisecond))
		defer t.Stop()
		ready = t.C
	}
	select {
	case <-changed:
	case <-ready:
	case <-giveUp:
		return false
	case <-ctx.Done():
		return false
	}
	return true
}

// ---- Streaming pull ----

// streamLeases tracks the messages a stream has out, for its flow control.
type streamLeases struct {
	deadline map[string]time.Time
}

func (l *streamLeases) live(now time.Time) int {
	n := 0
	for id, d := range l.deadline {
		if d.After(now) {
			n++
		} else {
			delete(l.deadline, id)
		}
	}
	return n
}

func (l *streamLeases) set(id string, d time.Time) {
	l.deadline[id] = d
}

func (l *streamLeases) remove(id string) {
	delete(l.deadline, id)
}

func (s *Service) StreamingPull(stream pubsubpb.Subscriber_StreamingPullServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	subName := first.GetSubscription()
	ackDeadline := first.GetStreamAckDeadlineSeconds()
	if ackDeadline < defaultAckDeadline || ackDeadline > maxAckDeadline {
		return status.Errorf(codes.InvalidArgument, "Invalid stream_ack_deadline_seconds (%d): must be between 10 and 600.", ackDeadline)
	}
	maxOutstanding := int(first.GetMaxOutstandingMessages())
	if maxOutstanding <= 0 {
		maxOutstanding = 1000
	}
	leases := &streamLeases{deadline: map[string]time.Time{}}
	defer s.endStream(subName, leases)

	ctx, cancel := s.untilShutdown(stream.Context())
	defer cancel()
	type incoming struct {
		request *pubsubpb.StreamingPullRequest
		err     error
	}
	requests := make(chan incoming)
	go func() {
		for {
			req, err := stream.Recv()
			select {
			case requests <- incoming{req, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

	req := first
	for {
		if req != nil {
			response, err := s.handleStreamRequest(subName, req, leases, &ackDeadline, req == first)
			if err != nil {
				return err
			}
			if response != nil {
				if err := stream.Send(response); err != nil {
					return err
				}
			}
			req = nil
		}
		s.mu.Lock()
		sub, _, err := s.subForDelivery(subName)
		if _, ok := s.streams[subName][leases]; err == nil && !ok {
			err = subscriptionNotFound(subName)
		}
		if err == nil && isExport(sub) {
			err = exportPullError(sub)
		}
		var msgs []*pubsubpb.ReceivedMessage
		var next time.Time
		now := s.now()
		deadline := time.Duration(ackDeadline) * time.Second
		if err == nil {
			room := maxOutstanding - leases.live(now)
			msgs, next, err = s.leaseLocked(sub, min(max(room, 0), 100), deadline)
		}
		changed := s.changed
		ordered := err == nil && sub.EnableMessageOrdering
		exactlyOnce := err == nil && sub.EnableExactlyOnceDelivery
		s.mu.Unlock()
		if err != nil {
			return err
		}
		if len(msgs) > 0 {
			for _, m := range msgs {
				leases.set(m.AckId, now.Add(deadline))
			}
			if err := stream.Send(&pubsubpb.StreamingPullResponse{
				ReceivedMessages:       msgs,
				SubscriptionProperties: &pubsubpb.StreamingPullResponse_SubscriptionProperties{MessageOrderingEnabled: ordered, ExactlyOnceDeliveryEnabled: exactlyOnce},
			}); err != nil {
				return err
			}
			continue
		}
		var timer *time.Timer
		var ready <-chan time.Time
		if !next.IsZero() {
			timer = time.NewTimer(max(next.Sub(now), time.Millisecond))
			ready = timer.C
		}
		var readErr error
		select {
		case item := <-requests:
			req, readErr = item.request, item.err
		case <-changed:
		case <-ready:
		case <-ctx.Done():
			readErr = ctx.Err()
			if s.shuttingDown() {
				readErr = status.Error(codes.Unavailable, "gcp-local is shutting down.")
			}
		}
		if timer != nil {
			timer.Stop()
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

func (s *Service) handleStreamRequest(name string, req *pubsubpb.StreamingPullRequest, leases *streamLeases, deadline *int32, first bool) (*pubsubpb.StreamingPullResponse, error) {
	ids, secs := req.GetModifyDeadlineAckIds(), req.GetModifyDeadlineSeconds()
	if len(ids) != len(secs) {
		return nil, status.Error(codes.InvalidArgument, "modify_deadline_ack_ids and modify_deadline_seconds must have the same length.")
	}
	for _, seconds := range secs {
		if seconds < 0 || seconds > maxAckDeadline {
			return nil, status.Errorf(codes.InvalidArgument, "Invalid modify_deadline_seconds (%d): must be between 0 and 600.", seconds)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sub, db, err := s.subForDelivery(name)
	if err != nil {
		return nil, err
	}
	if isExport(sub) {
		return nil, exportPullError(sub)
	}
	if first {
		if err := s.touchSubscriptionLocked(name); err != nil {
			return nil, err
		}
		if s.streams[name] == nil {
			s.streams[name] = map[*streamLeases]struct{}{}
		}
		s.streams[name][leases] = struct{}{}
	} else if _, ok := s.streams[name][leases]; !ok {
		return nil, subscriptionNotFound(name)
	}
	response := &pubsubpb.StreamingPullResponse{}
	if acks := req.GetAckIds(); len(acks) > 0 {
		confirm := &pubsubpb.StreamingPullResponse_AcknowledgeConfirmation{}
		for _, id := range acks {
			var unordered bool
			var err error
			if sub.EnableExactlyOnceDelivery && sub.EnableMessageOrdering {
				unordered, err = ackOutOfOrder(db, name, id, s.now())
			}
			if unordered {
				confirm.UnorderedAckIds = append(confirm.UnorderedAckIds, id)
				continue
			}
			var failed ackFailures
			if err == nil {
				failed, err = s.ackLocked(name, []string{id})
			}
			switch {
			case err != nil && sub.EnableExactlyOnceDelivery && status.Code(err) == codes.Unknown:
				confirm.TemporaryFailedAckIds = append(confirm.TemporaryFailedAckIds, id)
			case err != nil:
				return nil, err
			case failed[id] == invalidAckID:
				confirm.InvalidAckIds = append(confirm.InvalidAckIds, id)
				leases.remove(id)
			default:
				confirm.AckIds = append(confirm.AckIds, id)
				leases.remove(id)
			}
		}
		response.AcknowledgeConfirmation = confirm
	}
	if len(ids) > 0 {
		confirm := &pubsubpb.StreamingPullResponse_ModifyAckDeadlineConfirmation{}
		for i, id := range ids {
			failed, err := s.modifyLocked(name, []string{id}, secs[i], false)
			switch {
			case err != nil && sub.EnableExactlyOnceDelivery && status.Code(err) == codes.Unknown:
				confirm.TemporaryFailedAckIds = append(confirm.TemporaryFailedAckIds, id)
			case err != nil:
				return nil, err
			case failed[id] == invalidAckID:
				confirm.InvalidAckIds = append(confirm.InvalidAckIds, id)
				leases.remove(id)
			default:
				confirm.AckIds = append(confirm.AckIds, id)
				if secs[i] == 0 {
					leases.remove(id)
				} else if _, ok := leases.deadline[id]; ok {
					leases.set(id, s.now().Add(time.Duration(secs[i])*time.Second))
				}
			}
		}
		response.ModifyAckDeadlineConfirmation = confirm
	}
	if d := req.GetStreamAckDeadlineSeconds(); d >= defaultAckDeadline && d <= maxAckDeadline {
		*deadline = d
	}
	if sub.EnableExactlyOnceDelivery && (response.AcknowledgeConfirmation != nil || response.ModifyAckDeadlineConfirmation != nil) {
		return response, nil
	}
	return nil, nil
}

// ackOutOfOrder detects a live lease with an earlier unacknowledged message
// for the same key, including leases handed out before ordering was enabled.
func ackOutOfOrder(db *sql.DB, name, id string, now time.Time) (bool, error) {
	var unordered bool
	err := db.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM pubsub_deliveries AS current JOIN pubsub_deliveries AS earlier
		ON earlier.subscription = current.subscription AND earlier.ordering_key = current.ordering_key
		WHERE current.subscription = ? AND current.lease_id = ? AND current.deadline > ?
		AND current.acked_at = 0 AND current.ordering_key != ''
		AND earlier.message_id < current.message_id AND earlier.acked_at = 0
	)`, name, id, micros(now)).Scan(&unordered)
	return unordered, err
}

// ---- Push ----

// pushLoop delivers messages of push subscriptions to their endpoints. A
// 102, 200, 201, 202 or 204 response acknowledges the message; anything else
// nacks it, and it's retried with exponential backoff.
func (s *Service) pushLoop(ctx context.Context) {
	defer close(s.pushDone)
	for {
		type job struct {
			sub  *pubsubpb.Subscription
			msgs []*pubsubpb.ReceivedMessage
		}
		var jobs []job
		var next time.Time
		s.mu.Lock()
		now := s.now()
		next, err := s.expireSubscriptionsLocked()
		if err != nil {
			log.Printf("pubsub: expire subscriptions: %v", err)
			next = now.Add(time.Second)
		}
		for _, sub := range s.subs {
			push := sub.GetPushConfig()
			if push.GetPushEndpoint() == "" || sub.Detached || (push.GetOidcToken() != nil && s.idTokens == nil) {
				continue
			}
			msgs, nr, err := s.leaseLocked(sub, 10, time.Duration(sub.AckDeadlineSeconds)*time.Second)
			if err != nil {
				continue
			}
			if !nr.IsZero() && (next.IsZero() || nr.Before(next)) {
				next = nr
			}
			if len(msgs) > 0 {
				jobs = append(jobs, job{proto.Clone(sub).(*pubsubpb.Subscription), msgs})
			}
		}
		changed := s.changed
		s.mu.Unlock()

		for _, j := range jobs {
			for _, m := range j.msgs {
				ok := s.push(ctx, j.sub, m)
				s.mu.Lock()
				if ok {
					s.ackLocked(j.sub.Name, []string{m.AckId})
				} else {
					s.modifyLocked(j.sub.Name, []string{m.AckId}, 0, true)
				}
				if s.afterPush != nil {
					s.afterPush(ok)
				}
				s.mu.Unlock()
			}
		}
		if len(jobs) > 0 {
			continue
		}
		if !waitForChange(ctx, changed, nil, next, now) {
			return
		}
	}
}

// pushBody is the JSON Pub/Sub POSTs to a push endpoint (the default wrapped
// format). messageId and publishTime appear in both spellings, as Pub/Sub sends them.
type pushBody struct {
	Message struct {
		Data         string            `json:"data,omitempty"`
		Attributes   map[string]string `json:"attributes,omitempty"`
		MessageID    string            `json:"messageId"`
		MessageID2   string            `json:"message_id"`
		PublishTime  string            `json:"publishTime"`
		PublishTime2 string            `json:"publish_time"`
		OrderingKey  string            `json:"orderingKey,omitempty"`
	} `json:"message"`
	Subscription    string `json:"subscription"`
	DeliveryAttempt int32  `json:"deliveryAttempt,omitempty"`
}

func (s *Service) push(ctx context.Context, sub *pubsubpb.Subscription, m *pubsubpb.ReceivedMessage) bool {
	cfg := sub.GetPushConfig()
	var body []byte
	contentType := "application/json"
	if cfg.GetNoWrapper() != nil {
		body, contentType = m.Message.Data, "application/octet-stream"
	} else {
		var b pushBody
		b.Message.Data = base64.StdEncoding.EncodeToString(m.Message.Data)
		b.Message.Attributes = m.Message.Attributes
		b.Message.MessageID, b.Message.MessageID2 = m.Message.MessageId, m.Message.MessageId
		t := m.Message.PublishTime.AsTime().Format(time.RFC3339Nano)
		b.Message.PublishTime, b.Message.PublishTime2 = t, t
		b.Message.OrderingKey = m.Message.OrderingKey
		b.Subscription = sub.Name
		b.DeliveryAttempt = m.DeliveryAttempt
		var err error
		if body, err = json.Marshal(b); err != nil {
			return false
		}
	}
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(sub.AckDeadlineSeconds)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, cfg.PushEndpoint, bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", contentType)
	if oidc := cfg.GetOidcToken(); oidc != nil {
		audience := oidc.GetAudience()
		if audience == "" {
			audience = cfg.GetPushEndpoint()
		}
		s.mu.Lock()
		tokens := s.idTokens
		s.mu.Unlock()
		// Without a signer (tests), the token is unsigned, as for Tasks.
		req.Header.Set("Authorization", "Bearer "+delivery.MakeIDToken(tokens, oidc.GetServiceAccountEmail(), audience, s.now()))
	}
	res, err := s.PushClient.Do(req)
	if err != nil {
		return false
	}
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	switch res.StatusCode {
	case 102, 200, 201, 202, 204:
		return true
	}
	return false
}

// logLocked keeps the topic's message log for seeks: it runs insert (which
// writes this publish's messages) if the topic needs a log, and drops entries
// older than the log must reach. Callers hold s.mu.
func (s *Service) logLocked(topic string, insert func(*sql.Tx) error) error {
	db, err := s.db(strings.Split(topic, "/")[1])
	if err != nil {
		return err
	}
	cutoff, need := s.logCutoffLocked(topic)
	if !need {
		_, err := db.Exec(`DELETE FROM pubsub_log WHERE topic = ?`, topic)
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := insert(tx); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM pubsub_log WHERE topic = ? AND publish_time < ?`, topic, micros(cutoff)); err != nil {
		return err
	}
	return tx.Commit()
}
