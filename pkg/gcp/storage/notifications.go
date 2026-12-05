package storage

// Pub/Sub notifications: a bucket's notification configs name a topic, and
// object changes in the bucket are published to it, in the format Cloud
// Storage uses. Eventarc's storage triggers (Cloud Run functions) are built
// on them, as in Google Cloud.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
)

// Event types, as in the eventType attribute and a config's event_types.
const (
	EventFinalize       = "OBJECT_FINALIZE"
	EventMetadataUpdate = "OBJECT_METADATA_UPDATE"
	EventDelete         = "OBJECT_DELETE"
	EventArchive        = "OBJECT_ARCHIVE"
)

var eventTypes = map[string]bool{EventFinalize: true, EventMetadataUpdate: true, EventDelete: true, EventArchive: true}

// Payload formats.
const (
	PayloadJSON = "JSON_API_V1"
	PayloadNone = "NONE"
)

const topicPrefix = "//pubsub.googleapis.com/"

var topicPattern = regexp.MustCompile(`^projects/[^/]+/topics/[^/]+$`)

// Publisher is what notifications need from Pub/Sub.
type Publisher interface {
	GetTopic(context.Context, *pubsubpb.GetTopicRequest) (*pubsubpb.Topic, error)
	Publish(context.Context, *pubsubpb.PublishRequest) (*pubsubpb.PublishResponse, error)
}

// SetPublishCheck makes notifications need the bucket project's Cloud
// Storage service agent to hold pubsub.topics.publish on their topic, as in
// Google Cloud: allowed reports whether a member ("serviceAccount:…") may
// publish to a topic. Without it (IAM not enforced) nothing is checked. Call
// it before serving.
func (s *Service) SetPublishCheck(allowed func(member, topic string) bool) {
	s.publishAllowed = allowed
}

// SetNotifier connects notifications to Pub/Sub. baseURL is the storage
// port's URL, for the links in notification payloads.
func (s *Service) SetNotifier(p Publisher, baseURL string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.publisher, s.notifyBase = p, strings.TrimSuffix(baseURL, "/")
}

// Notification is a bucket's notification config, in the JSON API's format
// (which, unlike the rest of the API, uses snake_case).
type Notification struct {
	Kind             string            `json:"kind,omitempty"`
	ID               string            `json:"id,omitempty"`
	SelfLink         string            `json:"selfLink,omitempty"`
	Topic            string            `json:"topic"`
	EventTypes       []string          `json:"event_types,omitempty"`
	CustomAttributes map[string]string `json:"custom_attributes,omitempty"`
	PayloadFormat    string            `json:"payload_format"`
	ObjectNamePrefix string            `json:"object_name_prefix,omitempty"`
	Etag             string            `json:"etag,omitempty"`
}

// topicName is the config's topic as Pub/Sub names it (projects/P/topics/T).
func (n Notification) topicName() string { return strings.TrimPrefix(n.Topic, topicPrefix) }

// validate checks a config and puts its topic in the canonical
// //pubsub.googleapis.com/projects/P/topics/T form.
func (n *Notification) validate() error {
	topic := strings.TrimPrefix(n.Topic, topicPrefix)
	if !topicPattern.MatchString(topic) {
		return badRequest("invalid", fmt.Sprintf("Invalid topic %q: use projects/PROJECT_ID/topics/TOPIC_ID.", n.Topic))
	}
	n.Topic = topicPrefix + topic
	switch n.PayloadFormat {
	case PayloadJSON, PayloadNone:
	case "":
		return badRequest("required", "Required field: payload_format (JSON_API_V1 or NONE).")
	default:
		return badRequest("invalid", fmt.Sprintf("Invalid payload_format %q: use JSON_API_V1 or NONE.", n.PayloadFormat))
	}
	for _, t := range n.EventTypes {
		if !eventTypes[t] {
			return badRequest("invalid", fmt.Sprintf("Invalid event type %q: use OBJECT_FINALIZE, OBJECT_METADATA_UPDATE, OBJECT_DELETE or OBJECT_ARCHIVE.", t))
		}
	}
	return nil
}

// matches reports whether a change to an object fires this config.
func (n Notification) matches(eventType, object string) bool {
	if !strings.HasPrefix(object, n.ObjectNamePrefix) {
		return false
	}
	if len(n.EventTypes) == 0 {
		return true
	}
	for _, t := range n.EventTypes {
		if t == eventType {
			return true
		}
	}
	return false
}

func (n Notification) render(base, bucket string) Notification {
	n.Kind = "storage#notification"
	n.Etag = n.ID
	n.SelfLink = base + "/storage/v1/b/" + url.PathEscape(bucket) + "/notificationConfigs/" + n.ID
	return n
}

// InsertNotification adds a notification config to a bucket. Its topic has
// to exist, and with IAM enforced the bucket project's Cloud Storage service
// agent has to be allowed to publish to it.
func (s *Service) InsertNotification(bucket string, n Notification) (Notification, error) {
	if err := n.validate(); err != nil {
		return Notification{}, err
	}
	s.mu.Lock()
	pub := s.publisher
	project, _, err := s.bucketDB(bucket)
	s.mu.Unlock()
	if err != nil {
		return Notification{}, err
	}
	if pub == nil {
		return Notification{}, badRequest("invalid", "Pub/Sub isn't running, so gcp-local can't send notifications.")
	}
	// Checked outside s.mu: Pub/Sub has its own lock.
	if _, err := pub.GetTopic(context.Background(), &pubsubpb.GetTopicRequest{Topic: n.topicName()}); err != nil {
		return Notification{}, badRequest("invalid", fmt.Sprintf("The Pub/Sub topic %s doesn't exist.", n.topicName()))
	}
	// Google's wording for this isn't documented; it answers 403.
	if agent := storageAgent(project); s.publishAllowed != nil && !s.publishAllowed(agent, n.topicName()) {
		return Notification{}, forbidden(fmt.Sprintf("The Cloud Storage service agent %s can't publish to %s. Grant it roles/pubsub.publisher on the topic, then try again.",
			strings.TrimPrefix(agent, "serviceAccount:"), n.topicName()))
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	_, db, err := s.bucketDB(bucket)
	if err != nil {
		return Notification{}, err
	}
	var id int64
	if err := db.QueryRow(`SELECT COALESCE(MAX(id), 0) + 1 FROM notifications WHERE bucket = ?`, bucket).Scan(&id); err != nil {
		return Notification{}, err
	}
	n.ID = strconv.FormatInt(id, 10)
	n.Kind, n.SelfLink, n.Etag = "", "", ""
	spec, err := json.Marshal(n)
	if err != nil {
		return Notification{}, err
	}
	if _, err := db.Exec(`INSERT INTO notifications (bucket, id, spec) VALUES (?, ?, ?)`, bucket, id, string(spec)); err != nil {
		return Notification{}, err
	}
	return n, nil
}

// ListNotifications returns a bucket's notification configs, by ID.
func (s *Service) ListNotifications(bucket string) ([]Notification, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, db, err := s.bucketDB(bucket)
	if err != nil {
		return nil, err
	}
	return listNotifications(db, bucket)
}

func listNotifications(db *sql.DB, bucket string) ([]Notification, error) {
	rows, err := db.Query(`SELECT spec FROM notifications WHERE bucket = ? ORDER BY id`, bucket)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Notification
	for rows.Next() {
		var spec string
		var n Notification
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(spec), &n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// GetNotification returns one notification config.
func (s *Service) GetNotification(bucket, id string) (Notification, error) {
	list, err := s.ListNotifications(bucket)
	if err != nil {
		return Notification{}, err
	}
	for _, n := range list {
		if n.ID == id {
			return n, nil
		}
	}
	return Notification{}, notFound(fmt.Sprintf("Notification config %s doesn't exist in bucket %s.", id, bucket))
}

// DeleteNotification removes a notification config.
func (s *Service) DeleteNotification(bucket, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, db, err := s.bucketDB(bucket)
	if err != nil {
		return err
	}
	res, err := db.Exec(`DELETE FROM notifications WHERE bucket = ? AND id = ?`, bucket, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return notFound(fmt.Sprintf("Notification config %s doesn't exist in bucket %s.", id, bucket))
	}
	return nil
}

// ---- Publishing ----

// outbound is a notification waiting to be published.
type outbound struct {
	topic string
	agent string // the bucket project's Cloud Storage service agent, which publishes it
	msg   *pubsubpb.PubsubMessage
}

// notifyLocked queues the notifications a change to object o fires. Callers
// hold s.mu, and publish the queue with send once they've released it.
func (s *Service) notifyLocked(out *[]outbound, db *sql.DB, eventType string, o *objectRecord, attrs map[string]string) {
	if s.publisher == nil || o == nil {
		return
	}
	configs, err := listNotifications(db, o.Bucket)
	if err != nil {
		log.Printf("storage: read notification configs of %s: %v", o.Bucket, err)
		return
	}
	for _, n := range configs {
		if !n.matches(eventType, o.Name) {
			continue
		}
		msg := &pubsubpb.PubsubMessage{Attributes: map[string]string{}}
		for k, v := range n.CustomAttributes {
			msg.Attributes[k] = v
		}
		for k, v := range attrs {
			msg.Attributes[k] = v
		}
		msg.Attributes["notificationConfig"] = "projects/_/buckets/" + o.Bucket + "/notificationConfigs/" + n.ID
		msg.Attributes["eventType"] = eventType
		msg.Attributes["payloadFormat"] = n.PayloadFormat
		msg.Attributes["bucketId"] = o.Bucket
		msg.Attributes["objectId"] = o.Name
		msg.Attributes["objectGeneration"] = strconv.FormatInt(o.Generation, 10)
		msg.Attributes["eventTime"] = s.now().UTC().Format(time.RFC3339Nano)
		if n.PayloadFormat == PayloadJSON {
			data, err := json.Marshal(renderObject(o, s.notifyBase, false))
			if err != nil {
				continue
			}
			msg.Data = data
		}
		*out = append(*out, outbound{topic: n.topicName(), agent: storageAgent(s.buckets[o.Bucket]), msg: msg})
	}
}

// send publishes queued notifications. As in Cloud Storage, a notification
// that can't be published (its topic was deleted, or the service agent's
// grant on it removed) is dropped.
func (s *Service) send(out *[]outbound) {
	if len(*out) == 0 {
		return
	}
	s.mu.Lock()
	pub := s.publisher
	s.mu.Unlock()
	for _, o := range *out {
		if s.publishAllowed != nil && !s.publishAllowed(o.agent, o.topic) {
			log.Printf("storage: notification to %s dropped: %s can't publish to it", o.topic, o.agent)
			continue
		}
		if _, err := pub.Publish(context.Background(), &pubsubpb.PublishRequest{Topic: o.topic, Messages: []*pubsubpb.PubsubMessage{o.msg}}); err != nil {
			log.Printf("storage: notification to %s dropped: %v", o.topic, err)
		}
	}
}
