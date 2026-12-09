package sns

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type (
	publishIn struct {
		TopicArn               string                 `json:"TopicArn"`
		TargetArn              string                 `json:"TargetArn"`
		PhoneNumber            string                 `json:"PhoneNumber"`
		Message                string                 `json:"Message"`
		Subject                string                 `json:"Subject"`
		MessageStructure       string                 `json:"MessageStructure"`
		MessageAttributes      map[string]MessageAttr `json:"MessageAttributes" query:"MessageAttributes,key=Name,value=Value"`
		MessageDeduplicationId string                 `json:"MessageDeduplicationId"`
		MessageGroupId         string                 `json:"MessageGroupId"`
	}
	publishOut struct {
		MessageId      string `json:"MessageId"`
		SequenceNumber string `json:"SequenceNumber,omitempty"`
	}
	publishEntry struct {
		Id                     string                 `json:"Id"`
		Message                string                 `json:"Message"`
		Subject                string                 `json:"Subject"`
		MessageStructure       string                 `json:"MessageStructure"`
		MessageAttributes      map[string]MessageAttr `json:"MessageAttributes" query:"MessageAttributes,key=Name,value=Value"`
		MessageDeduplicationId string                 `json:"MessageDeduplicationId"`
		MessageGroupId         string                 `json:"MessageGroupId"`
	}
	publishBatchIn struct {
		TopicArn                   string         `json:"TopicArn"`
		PublishBatchRequestEntries []publishEntry `json:"PublishBatchRequestEntries"`
	}
	publishResultEntry struct {
		Id             string `json:"Id"`
		MessageId      string `json:"MessageId"`
		SequenceNumber string `json:"SequenceNumber,omitempty"`
	}
	batchError struct {
		Id          string `json:"Id"`
		Code        string `json:"Code"`
		Message     string `json:"Message,omitempty"`
		SenderFault bool   `json:"SenderFault"`
	}
	publishBatchOut struct {
		Successful []publishResultEntry `json:"Successful"`
		Failed     []batchError         `json:"Failed"`
	}
)

func (s *Service) registerPublish() {
	protocol.Register(s.table, "Publish", s.publishOp)
	protocol.Register(s.table, "PublishBatch", s.publishBatch)
}

type publishReq struct {
	topic                                     topicRef
	message, subject, structure, group, dedup string
	attrs                                     map[string]MessageAttr
}

// retryPayload is one subscription's delivery, kept for retries.
type retryPayload struct {
	Kind      string // Notification or SubscriptionConfirmation
	TopicARN  string
	MessageID string
	Body      string
	Subject   string
	Raw       bool
	Attrs     map[string]string
	Group     string
	Dedup     string
}

func (s *Service) publishOp(ctx context.Context, in *publishIn) (*publishOut, error) {
	arn := in.TopicArn
	if arn == "" {
		arn = in.TargetArn
	}
	if arn == "" {
		if in.PhoneNumber == "" {
			return nil, errInvalid("TopicArn or TargetArn Reason: no value for required parameter")
		}
		if err := validatePublish(in.Message, in.Subject, in.MessageStructure, in.MessageAttributes); err != nil {
			return nil, err
		}
		if !phonePattern.MatchString(in.PhoneNumber) {
			return nil, errInvalid("PhoneNumber")
		}
		c := protocol.CallerFrom(ctx)
		if err := s.inTx(ctx, c.Account, func(tx *sql.Tx) error {
			allowed, err := s.sandboxAllows(ctx, tx, c.Region, in.PhoneNumber)
			if err == nil && !allowed {
				err = protocol.Errorf(http.StatusBadRequest, "InvalidParameter", "Invalid parameter: PhoneNumber Reason: The account is in the SMS sandbox and %s is not a verified destination phone number.", in.PhoneNumber)
			}
			return err
		}); err != nil {
			return nil, err
		}
		id := newID()
		body, err := messageForProtocol(in.Message, in.MessageStructure, "sms")
		if err != nil {
			return nil, err
		}
		err = s.recordDelivery(ctx, c.Account, c.Region, awslocal.OutboxMessage{
			Kind: "sms", ID: id, Source: c.Arn, Destination: in.PhoneNumber, Body: body, Attributes: rawAttrs(in.MessageAttributes),
		})
		return &publishOut{MessageId: id}, err
	}
	if in.TopicArn == "" {
		if a, err := mobileARN(arn, "endpoint"); err == nil {
			c := protocol.CallerFrom(ctx)
			if a.Account != c.Account || a.Region != c.Region {
				return nil, errNotFound("Endpoint")
			}
			if err := validatePublish(in.Message, in.Subject, in.MessageStructure, in.MessageAttributes); err != nil {
				return nil, err
			}
			id := newID()
			body, err := messageForProtocol(in.Message, in.MessageStructure, endpointPlatform(a))
			if err != nil {
				return nil, err
			}
			err = s.push(ctx, arn, awslocal.OutboxMessage{ID: id, Source: c.Arn, Body: body, Attributes: rawAttrs(in.MessageAttributes)})
			return &publishOut{MessageId: id}, err
		}
	}
	ref, err := parseTopicARN(arn)
	if err != nil {
		return nil, errInvalid("TargetArn: only topics can be published to")
	}
	id, seq, err := s.publish(ctx, publishReq{topic: ref, message: in.Message, subject: in.Subject, structure: in.MessageStructure,
		attrs: in.MessageAttributes, group: in.MessageGroupId, dedup: in.MessageDeduplicationId})
	if err != nil {
		return nil, err
	}
	return &publishOut{MessageId: id, SequenceNumber: seq}, nil
}

func validatePublish(message, subject, structure string, attrs map[string]MessageAttr) error {
	if message == "" {
		return errInvalid("Empty message")
	}
	size := len(message)
	for k, a := range attrs {
		size += len(k) + len(a.DataType) + len(a.StringValue) + len(a.BinaryValue)
	}
	if size > maxMessageBytes {
		return errInvalid("Message too long")
	}
	if err := validateSubject(subject); err != nil {
		return err
	}
	if err := validateStructure(message, structure); err != nil {
		return err
	}
	return validateAttrs(attrs)
}

func (s *Service) publishBatch(ctx context.Context, in *publishBatchIn) (*publishBatchOut, error) {
	ref, err := parseTopicARN(in.TopicArn)
	if err != nil {
		return nil, err
	}
	entries := in.PublishBatchRequestEntries
	if len(entries) == 0 {
		return nil, protocol.Errorf(http.StatusBadRequest, "EmptyBatchRequest", "The batch request doesn't contain any entries.")
	}
	if len(entries) > 10 {
		return nil, protocol.Errorf(http.StatusBadRequest, "TooManyEntriesInBatchRequest", "The batch request contains more entries than permissible.")
	}
	seen := map[string]bool{}
	total := 0
	for _, e := range entries {
		if !regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`).MatchString(e.Id) {
			return nil, protocol.Errorf(http.StatusBadRequest, "InvalidBatchEntryId", "The Id of a batch entry in a batch request doesn't abide by the specification.")
		}
		if seen[e.Id] {
			return nil, protocol.Errorf(http.StatusBadRequest, "BatchEntryIdsNotDistinct", "Two or more batch entries in the request have the same Id.")
		}
		seen[e.Id] = true
		total += len(e.Message)
	}
	if total > maxMessageBytes {
		return nil, protocol.Errorf(http.StatusBadRequest, "BatchRequestTooLong", "The length of all the messages put together is more than the limit.")
	}
	out := &publishBatchOut{Successful: []publishResultEntry{}, Failed: []batchError{}}
	for _, e := range entries {
		id, seq, err := s.publish(ctx, publishReq{topic: ref, message: e.Message, subject: e.Subject, structure: e.MessageStructure,
			attrs: e.MessageAttributes, group: e.MessageGroupId, dedup: e.MessageDeduplicationId})
		if err != nil {
			var pe *protocol.Error
			if !errors.As(err, &pe) {
				return nil, err
			}
			out.Failed = append(out.Failed, batchError{Id: e.Id, Code: pe.Code, Message: pe.Message, SenderFault: pe.Fault() == "Sender"})
			continue
		}
		out.Successful = append(out.Successful, publishResultEntry{Id: e.Id, MessageId: id, SequenceNumber: seq})
	}
	return out, nil
}

// publish stores nothing: it checks the message, applies FIFO rules, and
// delivers to every confirmed subscription whose filter policy passes.
func (s *Service) publish(ctx context.Context, r publishReq) (id, seq string, err error) {
	if err := validatePublish(r.message, r.subject, r.structure, r.attrs); err != nil {
		return "", "", err
	}
	now := s.nowMs()
	var subs []*sub
	id = newID()
	err = s.inTopic(ctx, r.topic, func(tx *sql.Tx, t *topic) error {
		if !t.fifo() {
			if r.group != "" || r.dedup != "" {
				return errInvalid("The MessageGroupId and MessageDeduplicationId parameters are only valid for FIFO topics")
			}
		} else {
			if r.group == "" {
				return errInvalid("The MessageGroupId parameter is required for FIFO topics")
			}
			if r.dedup == "" {
				if strings.ToLower(t.attrs["ContentBasedDeduplication"]) != "true" {
					return errInvalid("The topic should either have ContentBasedDeduplication enabled or MessageDeduplicationId provided explicitly")
				}
				r.dedup = contentDedup(r.message)
			}
			var prevID, prevSeq string
			err := tx.QueryRowContext(ctx, `SELECT message_id, seq FROM sns_dedup WHERE region = ? AND topic = ? AND key = ? AND expires > ?`,
				r.topic.region, r.topic.name, r.dedup, now).Scan(&prevID, &prevSeq)
			if err == nil {
				id, seq = prevID, prevSeq
				subs = nil
				return errDuplicate
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			t.seq++
			seq = fmtSeq(t.seq)
			if err := t.save(ctx, tx); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM sns_dedup WHERE expires <= ?`, now); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO sns_dedup (region, topic, key, message_id, seq, expires) VALUES (?, ?, ?, ?, ?, ?)`,
				r.topic.region, r.topic.name, r.dedup, id, seq, now+5*60*1000); err != nil {
				return err
			}
		}
		rows, err := tx.QueryContext(ctx, `SELECT `+subCols+` FROM sns_subs WHERE region = ? AND topic = ? AND confirmed = 1 ORDER BY created, arn`, r.topic.region, r.topic.name)
		if err != nil {
			return err
		}
		subs, err = scanSubs(rows)
		return err
	})
	if errors.Is(err, errDuplicate) {
		return id, seq, nil
	}
	if err != nil {
		return "", "", err
	}
	s.topicMetric(ctx, r.topic, "NumberOfMessagesPublished", "Count", 1)
	s.topicMetric(ctx, r.topic, "PublishSize", "Bytes", float64(len(r.message)))
	s.fanOut(ctx, r, id, subs)
	return id, seq, nil
}

var errDuplicate = errors.New("duplicate FIFO publish")

// fanOut delivers one published message to the subscriptions, each as its
// protocol wants it. A delivery that fails is queued for retry; it doesn't
// fail the publish.
func (s *Service) fanOut(ctx context.Context, r publishReq, id string, subs []*sub) {
	topicARN := r.topic.arn()
	at := s.now()
	base := s.deliveryURL(ctx)
	for _, u := range subs {
		key := u.protocol
		if key == "application" {
			if a, err := mobileARN(u.endpoint, "endpoint"); err == nil {
				key = endpointPlatform(a)
			}
		}
		text, err := messageForProtocol(r.message, r.structure, key)
		if err != nil {
			continue
		}
		scope := u.attrs["FilterPolicyScope"]
		if scope == "" {
			scope = ScopeAttributes
		}
		if ok, err := MatchFilterPolicy(u.attrs["FilterPolicy"], scope, filterAttrs(r.attrs), text); err != nil || !ok {
			s.topicMetric(ctx, r.topic, "NumberOfNotificationsFilteredOut", "Count", 1)
			continue
		}
		n := notification{MessageID: id, TopicARN: topicARN, Subject: r.subject, Message: text, Timestamp: at, Attrs: r.attrs}
		p := retryPayload{Kind: "Notification", TopicARN: topicARN, MessageID: id, Subject: r.subject, Group: r.group, Dedup: r.dedup}
		raw := u.attrs["RawMessageDelivery"] == "true"
		switch {
		case u.protocol == "email" || u.protocol == "sms" || u.protocol == "application":
			p.Body = text
			p.Attrs = rawAttrs(r.attrs)
		case u.protocol == "email-json":
			p.Body = string(notificationEnvelope(n, r.topic.region, u.arn, base))
			p.Attrs = rawAttrs(r.attrs)
		case u.protocol == "lambda":
			p.Body = string(lambdaEvent(n, r.topic.region, u.arn, base))
		case raw && (u.protocol == "sqs" || u.protocol == "http" || u.protocol == "https" || u.protocol == "firehose"):
			p.Body, p.Raw = text, true
			if u.protocol == "sqs" {
				p.Attrs = rawAttrs(r.attrs)
			}
		default:
			p.Body = string(notificationEnvelope(n, r.topic.region, u.arn, base))
		}
		if err := s.deliver(ctx, u, p); err != nil {
			s.scheduleRetry(ctx, u, p)
		}
	}
}

// deliver makes one attempt to deliver to a subscription.
func (s *Service) deliver(ctx context.Context, u *sub, p retryPayload) (err error) {
	if p.Kind == "Notification" && s.metricSink != nil {
		defer func() {
			ref, e := parseTopicARN(p.TopicARN)
			if e != nil {
				return
			}
			name := "NumberOfNotificationsDelivered"
			if err != nil {
				name = "NumberOfNotificationsFailed"
			}
			s.topicMetric(ctx, ref, name, "Count", 1)
		}()
	}
	switch u.protocol {
	case "sqs", "lambda", "firehose":
		if s.targets == nil {
			return errors.New("no delivery targets are configured")
		}
		m := awslocal.Message{Body: []byte(p.Body), Attributes: p.Attrs, Source: p.TopicARN}
		if u.protocol == "firehose" {
			m.RoleARN = u.attrs["SubscriptionRoleArn"]
		}
		if u.protocol == "sqs" {
			m.GroupID, m.DeduplicationID = p.Group, p.Dedup
		}
		return s.targets.Send(ctx, u.endpoint, m)
	case "http", "https":
		return s.deliverHTTP(ctx, u, p)
	case "email", "email-json", "sms", "application":
		return s.deliverOutbox(ctx, u, p)
	}
	return nil
}

func (s *Service) deliverHTTP(ctx context.Context, u *sub, p retryPayload) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.endpoint, strings.NewReader(p.Body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain; charset=UTF-8")
	req.Header.Set("User-Agent", "Amazon Simple Notification Service Agent")
	req.Header.Set("x-amz-sns-message-type", p.Kind)
	req.Header.Set("x-amz-sns-message-id", p.MessageID)
	req.Header.Set("x-amz-sns-topic-arn", p.TopicARN)
	if p.Kind == "Notification" {
		req.Header.Set("x-amz-sns-subscription-arn", u.arn)
	}
	if p.Raw {
		req.Header.Set("x-amz-sns-rawdelivery", "true")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%s answered %d", u.endpoint, resp.StatusCode)
	}
	return nil
}

// retryDelay is how long to wait after the nth failed attempt: 1, 2, 4 seconds.
func retryDelay(attempts int) time.Duration { return time.Second << (attempts - 1) }

// maxAttempts is the first try and three retries.
const maxAttempts = 4

func (s *Service) scheduleRetry(ctx context.Context, u *sub, p retryPayload) {
	ref, err := parseSubARN(u.arn)
	if err != nil {
		return
	}
	raw, _ := json.Marshal(p)
	s.inTx(ctx, ref.account, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO sns_retries (sub_arn, payload, attempts, next_at) VALUES (?, ?, 1, ?)`,
			u.arn, string(raw), s.nowMs()+retryDelay(1).Milliseconds())
		return err
	})
}

// Tick retries failed deliveries that are due, and sends the ones out of
// retries to their subscription's dead-letter queue.
func (s *Service) Tick(ctx context.Context) {
	accounts, err := awslocal.ListAccounts(s.stateDir)
	if err != nil {
		return
	}
	for _, account := range accounts {
		db, err := s.dbs.For(account)
		if err != nil {
			continue
		}
		type due struct {
			id       int64
			subARN   string
			payload  string
			attempts int
		}
		var dues []due
		rows, err := db.QueryContext(ctx, `SELECT id, sub_arn, payload, attempts FROM sns_retries WHERE next_at <= ? ORDER BY id`, s.nowMs())
		if err != nil {
			continue
		}
		for rows.Next() {
			var d due
			if rows.Scan(&d.id, &d.subARN, &d.payload, &d.attempts) == nil {
				dues = append(dues, d)
			}
		}
		rows.Close()
		for _, d := range dues {
			u, err := loadSub(ctx, db, d.subARN)
			var p retryPayload
			if err != nil || json.Unmarshal([]byte(d.payload), &p) != nil {
				db.ExecContext(ctx, `DELETE FROM sns_retries WHERE id = ?`, d.id)
				continue
			}
			if s.deliver(ctx, u, p) == nil {
				db.ExecContext(ctx, `DELETE FROM sns_retries WHERE id = ?`, d.id)
				continue
			}
			attempts := d.attempts + 1
			if attempts >= maxAttempts {
				db.ExecContext(ctx, `DELETE FROM sns_retries WHERE id = ?`, d.id)
				s.giveUp(ctx, u, p)
				continue
			}
			db.ExecContext(ctx, `UPDATE sns_retries SET attempts = ?, next_at = ? WHERE id = ?`, attempts, s.nowMs()+retryDelay(attempts).Milliseconds(), d.id)
		}
	}
}

// giveUp sends a message that couldn't be delivered to the subscription's
// RedrivePolicy queue, if it has one.
func (s *Service) giveUp(ctx context.Context, u *sub, p retryPayload) {
	if s.targets == nil || u.attrs["RedrivePolicy"] == "" {
		return
	}
	target, err := redriveTarget(u.attrs["RedrivePolicy"])
	if err != nil {
		return
	}
	s.targets.Send(ctx, target, awslocal.Message{Body: []byte(p.Body), Source: p.TopicARN, GroupID: p.Group, DeduplicationID: p.Dedup})
}

// Receive publishes a message from another service (S3 notifications,
// EventBridge) to the topic arn names. Its Attributes become String message
// attributes. GroupID and DeduplicationID are for FIFO topics.
func (s *Service) Receive(ctx context.Context, arn string, m awslocal.Message) error {
	ref, err := parseTopicARN(arn)
	if err != nil {
		return err
	}
	r := publishReq{topic: ref, message: string(m.Body), group: m.GroupID, dedup: m.DeduplicationID}
	for k, v := range m.Attributes {
		if v == "" {
			continue
		}
		if r.attrs == nil {
			r.attrs = map[string]MessageAttr{}
		}
		r.attrs[k] = MessageAttr{DataType: "String", StringValue: v}
	}
	_, _, err = s.publish(ctx, r)
	return err
}

func (s *Service) topicMetric(ctx context.Context, ref topicRef, name, unit string, value float64) {
	if s.metricSink == nil {
		return
	}
	_ = s.metricSink.EmitMetrics(context.WithoutCancel(ctx), ref.account, ref.region, awslocal.Metric{
		Namespace: "AWS/SNS", Name: name, Unit: unit, Dimensions: map[string]string{"TopicName": ref.name}, Timestamp: s.now(), Value: value,
	})
}
