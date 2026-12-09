package pubsub

import (
	"context"
	"net"
	"regexp"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/6cclab/stackyard/pkg/gcp/delivery"
)

type topicKeys interface {
	CheckKey(name, member string) (string, error)
}

// SetKeys connects Pub/Sub to the Cloud KMS key state.
func (s *Service) SetKeys(keys topicKeys) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys = keys
}

// SetIDTokens connects authenticated push to the stack signer.
func (s *Service) SetIDTokens(tokens delivery.IDTokenSource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.idTokens = tokens
	s.notifyLocked()
}

func (s *Service) checkTopicKey(t *pubsubpb.Topic) error {
	key := t.GetKmsKeyName()
	if key == "" {
		return nil
	}
	if s.keys != nil && !strings.Contains(key, "/cryptoKeyVersions/") {
		if _, err := s.keys.CheckKey(key, ""); err == nil {
			return nil
		}
	}
	return status.Errorf(codes.FailedPrecondition, "Cloud KMS key %s is unavailable or has no enabled primary version.", key)
}

type endpointHostKey struct{}

var regionalEndpoint = regexp.MustCompile(`^(?:pubsub\.([a-z]+-[a-z]+[0-9]+)\.rep|([a-z]+-[a-z]+[0-9]+)-pubsub)\.googleapis\.com$`)

func checkPublishRegion(ctx context.Context, policy *pubsubpb.MessageStoragePolicy) error {
	if !policy.GetEnforceInTransit() {
		return nil
	}
	host, _ := ctx.Value(endpointHostKey{}).(string)
	if authority := metadata.ValueFromIncomingContext(ctx, ":authority"); len(authority) > 0 {
		host = authority[0]
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	match := regionalEndpoint.FindStringSubmatch(strings.ToLower(host))
	if match == nil || slices.Contains(policy.AllowedPersistenceRegions, match[1]+match[2]) {
		return nil
	}
	return status.Error(codes.FailedPrecondition, "The topic's message storage policy requires enforcement in transit, but the Publish request was received by a Pub/Sub server in a non-allowed region.")
}

// Activity is persisted independently of the subscription spec so unrelated
// updates and export state transitions cannot overwrite its timestamp.
func (s *Service) touchSubscriptionLocked(name string) error {
	db, err := s.db(strings.Split(name, "/")[1])
	if err != nil {
		return err
	}
	now := s.now()
	if _, err := db.Exec(`UPDATE pubsub_subscriptions SET last_activity = ? WHERE name = ?`, micros(now), name); err != nil {
		return err
	}
	s.activity[name] = now
	return nil
}

func (s *Service) expireSubscriptionsLocked() (time.Time, error) {
	var next time.Time
	now := s.now()
	for name, sub := range s.subs {
		ttl := sub.GetExpirationPolicy().GetTtl()
		if ttl == nil || len(s.streams[name]) > 0 {
			continue
		}
		at := s.activity[name].Add(ttl.AsDuration())
		if !at.After(now) {
			if err := s.deleteSubscriptionLocked(name); err != nil {
				return next, err
			}
		} else if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	return next, nil
}

// saveActiveSubscriptionLocked persists the configuration and its new
// activity timestamp together.
func (s *Service) saveActiveSubscriptionLocked(sub *pubsubpb.Subscription, create bool) error {
	db, err := s.db(strings.Split(sub.Name, "/")[1])
	if err != nil {
		return err
	}
	data, err := protojson.Marshal(sub)
	if err != nil {
		return err
	}
	now := s.now()
	query := `UPDATE pubsub_subscriptions SET spec = ?, last_activity = ? WHERE name = ?`
	if create {
		query = `INSERT INTO pubsub_subscriptions (spec, last_activity, name) VALUES (?, ?, ?)`
	}
	if _, err := db.Exec(query, string(data), micros(now), sub.Name); err != nil {
		return err
	}
	s.activity[sub.Name] = now
	return nil
}

func (s *Service) endStream(name string, stream *streamLeases) {
	s.mu.Lock()
	defer s.mu.Unlock()
	streams := s.streams[name]
	if _, ok := streams[stream]; !ok {
		return
	}
	delete(streams, stream)
	if len(streams) == 0 {
		delete(s.streams, name)
	}
	_ = s.touchSubscriptionLocked(name)
	s.notifyLocked()
}
