package s3

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// notificationConfiguration is the part of a bucket's notification settings
// aws-local acts on. The SDKs send Lambda destinations as
// CloudFunctionConfiguration elements.
type notificationConfiguration struct {
	Queues      []destination `xml:"QueueConfiguration"`
	Topics      []destination `xml:"TopicConfiguration"`
	Lambdas     []destination `xml:"CloudFunctionConfiguration"`
	EventBridge *struct{}     `xml:"EventBridgeConfiguration"`
}

type destination struct {
	ID            string   `xml:"Id"`
	Queue         string   `xml:"Queue"`
	Topic         string   `xml:"Topic"`
	CloudFunction string   `xml:"CloudFunction"`
	Events        []string `xml:"Event"`
	Rules         []struct {
		Name  string `xml:"Name"`
		Value string `xml:"Value"`
	} `xml:"Filter>S3Key>FilterRule"`
}

func (d destination) arn() string { return d.Queue + d.Topic + d.CloudFunction }

// matches reports whether an event ("ObjectCreated:Put") on key is one the
// destination asked for: its event names, with "s3:ObjectCreated:*"
// wildcards, and its prefix and suffix filters.
func (d destination) matches(event, key string) bool {
	hit := false
	for _, e := range d.Events {
		e = strings.TrimPrefix(e, "s3:")
		if e == event || (strings.HasSuffix(e, ":*") && strings.HasPrefix(event, strings.TrimSuffix(e, "*"))) {
			hit = true
			break
		}
	}
	if !hit {
		return false
	}
	for _, r := range d.Rules {
		switch strings.ToLower(r.Name) {
		case "prefix":
			if !strings.HasPrefix(key, r.Value) {
				return false
			}
		case "suffix":
			if !strings.HasSuffix(key, r.Value) {
				return false
			}
		}
	}
	return true
}

// checkNotification validates new notification settings. As S3 does, it
// sends each queue a test event, which fails when the queue doesn't exist.
func (s *Service) checkNotification(rq *req, b *bucket, data []byte) error {
	var cfg notificationConfiguration
	if err := xml.Unmarshal(data, &cfg); err != nil {
		return malformedXML()
	}
	if s.targets == nil {
		return nil
	}
	if protocol.HasAuthorizer(rq.ctx) {
		if strings.EqualFold(rq.r.Header.Get("X-Amz-Skip-Destination-Validation"), "true") {
			return nil
		}
		for _, destination := range append(cfg.Topics, cfg.Lambdas...) {
			if err := s.targets.Authorize(rq.ctx, destination.arn(), awslocal.Message{Source: "arn:aws:s3:::" + b.Name, SourceAccount: b.Account}); err != nil {
				return invalidArgument("Unable to validate the following destination configurations: %s (%v)", destination.arn(), err)
			}
		}
	}
	for _, q := range cfg.Queues {
		test, _ := json.Marshal(map[string]any{
			"Service": "Amazon S3", "Event": "s3:TestEvent", "Time": iso(s.now()),
			"Bucket": b.Name, "RequestId": strings.ToUpper(strings.ReplaceAll(uuid.NewString(), "-", ""))[:16], "HostId": "aws-local",
		})
		if err := s.targets.Send(context.WithoutCancel(rq.ctx), q.Queue, awslocal.Message{Body: test, Source: "arn:aws:s3:::" + b.Name, SourceAccount: b.Account}); err != nil {
			return invalidArgument("Unable to validate the following destination configurations: %s (%v)", q.Queue, err)
		}
	}
	return nil
}

// notify sends an event to the bucket's matching destinations. Delivery
// failures are logged, not returned: the request that caused the event has
// already succeeded, as in S3.
func (s *Service) notify(rq *req, b *bucket, event string, o *object) {
	if s.targets == nil {
		return
	}
	data, ok, err := s.st.config(rq.ctx, s.st.db, b.Name, "notification")
	if err != nil || !ok {
		return
	}
	var cfg notificationConfiguration
	if xml.Unmarshal(data, &cfg) != nil {
		return
	}
	ctx := context.WithoutCancel(rq.ctx)
	now := s.now()
	var dests []destination
	dests = append(dests, cfg.Queues...)
	dests = append(dests, cfg.Topics...)
	dests = append(dests, cfg.Lambdas...)
	for _, d := range dests {
		if !d.matches(event, o.Key) {
			continue
		}
		body := s3Event(b, event, o, d.ID, rq.caller.Arn, now)
		if err := s.targets.Send(ctx, d.arn(), awslocal.Message{Body: body, Source: "arn:aws:s3:::" + b.Name, SourceAccount: b.Account}); err != nil {
			log.Printf("s3: couldn't deliver %s on s3://%s/%s to %s: %v", event, b.Name, o.Key, d.arn(), err)
		}
	}
	if cfg.EventBridge != nil {
		bus := awslocal.MakeARN("events", b.Region, b.Account, "event-bus/default")
		if err := s.targets.Send(ctx, bus, awslocal.Message{Body: eventBridgeEvent(b, event, o, rq.caller.Arn, now), Source: "arn:aws:s3:::" + b.Name, SourceAccount: b.Account}); err != nil {
			log.Printf("s3: couldn't send %s on s3://%s/%s to EventBridge: %v", event, b.Name, o.Key, err)
		}
	}
}

func sequencer(t time.Time) string { return fmt.Sprintf("%016X", t.UnixNano()) }

// s3Event is the notification S3 sends to queues, topics and functions.
func s3Event(b *bucket, event string, o *object, configID, principal string, now time.Time) []byte {
	obj := map[string]any{"key": strings.ReplaceAll(url.QueryEscape(o.Key), "%2F", "/"), "sequencer": sequencer(now)}
	if strings.HasPrefix(event, "ObjectCreated") || event == "LifecycleTransition" {
		obj["size"] = o.Size
		obj["eTag"] = strings.Trim(o.ETag, `"`)
	}
	if o.VersionID != "" && o.VersionID != "null" {
		obj["versionId"] = o.VersionID
	}
	rec := map[string]any{
		"eventVersion": "2.1", "eventSource": "aws:s3", "awsRegion": b.Region, "eventTime": iso(now), "eventName": event,
		"userIdentity":      map[string]string{"principalId": principal},
		"requestParameters": map[string]string{"sourceIPAddress": "127.0.0.1"},
		"responseElements":  map[string]string{"x-amz-request-id": strings.ToUpper(uuid.NewString()[:16]), "x-amz-id-2": "aws-local"},
		"s3": map[string]any{
			"s3SchemaVersion": "1.0", "configurationId": configID,
			"bucket": map[string]any{"name": b.Name, "ownerIdentity": map[string]string{"principalId": ownerOf(b.Account).ID}, "arn": "arn:aws:s3:::" + b.Name},
			"object": obj,
		},
	}
	data, _ := json.Marshal(map[string]any{"Records": []any{rec}})
	return data
}

var eventBridgeTypes = map[string]string{
	"LifecycleExpiration":  "Object Deleted",
	"LifecycleTransition":  "Object Storage Class Changed",
	"ObjectCreated":        "Object Created",
	"ObjectRemoved":        "Object Deleted",
	"ObjectTagging:Put":    "Object Tags Added",
	"ObjectTagging:Delete": "Object Tags Deleted",
}

var eventBridgeReasons = map[string]string{
	"LifecycleExpiration:Delete":              "Lifecycle Expiration",
	"LifecycleExpiration:DeleteMarkerCreated": "Lifecycle Expiration",
	"ObjectCreated:Put":                       "PutObject", "ObjectCreated:Copy": "CopyObject",
	"ObjectCreated:CompleteMultipartUpload": "CompleteMultipartUpload",
	"ObjectRemoved:Delete":                  "DeleteObject", "ObjectRemoved:DeleteMarkerCreated": "DeleteObject",
}

// eventBridgeEvent is the event S3 sends to the default bus when a bucket
// has EventBridge notifications on.
func eventBridgeEvent(b *bucket, event string, o *object, principal string, now time.Time) []byte {
	kind, _, _ := strings.Cut(event, ":")
	detailType := eventBridgeTypes[event]
	if detailType == "" {
		detailType = eventBridgeTypes[kind]
	}
	obj := map[string]any{"key": o.Key, "sequencer": sequencer(now)}
	if kind == "ObjectCreated" || kind == "LifecycleTransition" {
		obj["size"] = o.Size
		obj["etag"] = strings.Trim(o.ETag, `"`)
	}
	if o.VersionID != "" && o.VersionID != "null" {
		obj["version-id"] = o.VersionID
	}
	detail := map[string]any{"version": "0", "bucket": map[string]string{"name": b.Name}, "object": obj,
		"request-id": strings.ToUpper(uuid.NewString()[:16]), "requester": principal, "source-ip-address": "127.0.0.1"}
	if r := eventBridgeReasons[event]; r != "" {
		detail["reason"] = r
	}
	if kind == "LifecycleTransition" {
		detail["destination-storage-class"] = o.StorageClass
	}
	if strings.HasSuffix(event, ":DeleteMarkerCreated") {
		detail["deletion-type"] = "Delete Marker Created"
	} else if kind == "ObjectRemoved" || kind == "LifecycleExpiration" {
		detail["deletion-type"] = "Permanently Deleted"
	}
	data, _ := json.Marshal(map[string]any{
		"version": "0", "id": uuid.NewString(), "detail-type": detailType, "source": "aws.s3",
		"account": b.Account, "time": now.UTC().Format(time.RFC3339), "region": b.Region,
		"resources": []string{"arn:aws:s3:::" + b.Name}, "detail": detail,
	})
	return data
}
