package kinesis

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"net/http"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// eventFrame encodes the string headers in wire order. Each header has a
// length-prefixed name, type 7 (string), and a length-prefixed value.
func eventFrame(headers [][2]string, payload []byte) []byte {
	frame := make([]byte, 12)
	for _, header := range headers {
		name, value := header[0], header[1]
		frame = append(frame, byte(len(name)))
		frame = append(frame, name...)
		frame = append(frame, 7)
		frame = binary.BigEndian.AppendUint16(frame, uint16(len(value)))
		frame = append(frame, value...)
	}
	binary.BigEndian.PutUint32(frame[4:], uint32(len(frame)-12))
	frame = append(frame, payload...)
	binary.BigEndian.PutUint32(frame, uint32(len(frame)+4))
	binary.BigEndian.PutUint32(frame[8:], crc32.ChecksumIEEE(frame[:8]))
	return binary.BigEndian.AppendUint32(frame, crc32.ChecksumIEEE(frame))
}

const subscriptionLifetime = 5 * time.Minute

type subscriptionKey struct{ consumer, shard string }

type subscription struct {
	deadline time.Time
	expired  chan struct{}
}

type subscribeInput struct {
	ConsumerARN, ShardId string
	StartingPosition     struct {
		Type, SequenceNumber string
		Timestamp            *protocol.Time
	}
}

func (s *Service) wakeSubscriptions() {
	s.subMu.Lock()
	defer s.subMu.Unlock()
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *Service) expireSubscriptions() {
	now := s.now()
	s.subMu.Lock()
	defer s.subMu.Unlock()
	for _, sub := range s.subscriptions {
		if now.Before(sub.deadline) {
			continue
		}
		select {
		case <-sub.expired:
		default:
			close(sub.expired)
		}
	}
}

// EndRequests releases streaming requests when the edge shuts down.
func (s *Service) EndRequests() {
	s.stopOnce.Do(func() { close(s.stopping) })
}

func (s *Service) subscribe(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var in subscribeInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		protocol.WriteJSONError(w, "application/x-amz-json-1.1",
			protocol.AsError(apiError("SerializationException", "Could not parse SubscribeToShard request.")))
		return
	}
	if err := protocol.Authorize(ctx, "SubscribeToShard", &in); err != nil {
		protocol.WriteJSONError(w, "application/x-amz-json-1.1", protocol.AsError(err))
		return
	}
	c, err := s.subscriptionCursor(ctx, &in)
	if err != nil {
		protocol.WriteJSONError(w, "application/x-amz-json-1.1", protocol.AsError(err))
		return
	}
	key := subscriptionKey{in.ConsumerARN, in.ShardId}
	sub := &subscription{s.now().Add(subscriptionLifetime), make(chan struct{})}
	s.subMu.Lock()
	if s.subscriptions[key] != nil {
		s.subMu.Unlock()
		protocol.WriteJSONError(w, "application/x-amz-json-1.1",
			protocol.AsError(apiError("ResourceInUseException", "There is already an active subscription for this consumer and shard.")))
		return
	}
	s.subscriptions[key] = sub
	s.subMu.Unlock()
	defer func() {
		s.subMu.Lock()
		delete(s.subscriptions, key)
		s.subMu.Unlock()
	}()

	w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
	w.Header().Set("X-Amzn-Requestid", protocol.RequestID())
	if err := writeSubscriptionFrame(w, ":event-type", "initial-response", "event", object{}); err != nil {
		return
	}
	for {
		s.subMu.Lock()
		changed := s.changed
		s.subMu.Unlock()
		select {
		case <-sub.expired:
			return
		case <-s.stopping:
			return
		case <-ctx.Done():
			return
		default:
		}
		if !s.now().Before(sub.deadline) {
			return
		}
		event, more, closed, err := s.subscriptionEvent(ctx, key, &c)
		if ctx.Err() != nil || !s.now().Before(sub.deadline) {
			return
		}
		if err != nil {
			api := protocol.AsError(err)
			_ = writeSubscriptionFrame(w, ":exception-type", api.Code, "exception", object{"message": api.Message})
			return
		}
		if event != nil {
			if err := writeSubscriptionFrame(w, ":event-type", "SubscribeToShardEvent", "event", event); err != nil || closed {
				return
			}
		}
		if more {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-sub.expired:
			return
		case <-s.stopping:
			return
		case <-changed:
		}
	}
}

func writeSubscriptionFrame(w http.ResponseWriter, typeHeader, name, messageType string, event object) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}
	headers := [][2]string{
		{":message-type", messageType}, {typeHeader, name}, {":content-type", "application/json"},
	}
	if _, err := w.Write(eventFrame(headers, payload)); err != nil {
		return err
	}
	return http.NewResponseController(w).Flush()
}

func (s *Service) subscriptionCursor(ctx context.Context, in *subscribeInput) (cursor, error) {
	l, suffix, err := resolveResource(ctx, in.ConsumerARN)
	if err != nil {
		return cursor{}, err
	}
	if !strings.HasPrefix(suffix, "consumer/") {
		return cursor{}, invalid("Invalid consumer ARN: %s", in.ConsumerARN)
	}
	c := cursor{Location: l, After: in.ShardId}
	err = s.transaction(ctx, l.Account, func(tx *sql.Tx) error {
		st, err := load(ctx, tx, l)
		if err != nil {
			return err
		}
		// Registered consumers are immediately ACTIVE in this service.
		if _, err = findConsumer(l, st, "", in.ConsumerARN); err != nil {
			return err
		}
		i := shardIndex(st.Shards, in.ShardId)
		if i < 0 {
			return apiError("ResourceNotFoundException", "Shard %s in stream %s under account %s does not exist.", in.ShardId, l.Name, l.Account)
		}
		p := in.StartingPosition
		c.StreamID = st.ID
		c.Seq, c.Timestamp, err = iteratorPosition(st.Shards[i], &iteratorInput{
			ShardIteratorType: p.Type, StartingSequenceNumber: p.SequenceNumber, Timestamp: p.Timestamp,
		})
		return err
	})
	return c, err
}

func (s *Service) subscriptionEvent(ctx context.Context, key subscriptionKey, c *cursor) (event object, more, closed bool, err error) {
	err = s.transaction(ctx, c.Location.Account, func(tx *sql.Tx) error {
		st, err := load(ctx, tx, c.Location)
		if err != nil {
			return err
		}
		if st.ID != c.StreamID {
			return missing(c.Location)
		}
		if _, err := findConsumer(c.Location, st, "", key.consumer); err != nil {
			return err
		}
		// Keep encoded frames below the event stream decoder's 16 MiB limit.
		records, pending, arrival, err := readRecords(ctx, tx, c, 10)
		if err != nil {
			return err
		}
		more = pending
		closed = st.Shards[shardIndex(st.Shards, key.shard)].Closed != nil && !more
		if len(records) == 0 && !closed {
			return nil
		}
		var lag int64
		if more {
			lag = max(0, s.now().UnixMilli()-arrival)
		}
		event = object{"Records": records, "MillisBehindLatest": lag}
		if closed {
			event["ChildShards"] = children(st.Shards, key.shard)
			event["ContinuationSequenceNumber"] = nil
		} else {
			event["ContinuationSequenceNumber"] = sequence(c.Seq)
		}
		return nil
	})
	return
}
