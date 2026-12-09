package sns_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awssns "github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/sns/types"
	awssqs "github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/aws/smithy-go"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/sns"
	"github.com/6cclab/stackyard/pkg/aws/sqs"
)

type env struct {
	st    *awstest.Stack
	clock *awstest.Clock
	sns   *sns.Service
	c     *awssns.Client
	q     *awssqs.Client
}

func start(t *testing.T) *env {
	t.Helper()
	st := awstest.New(t)
	clock := awstest.NewClock()
	targets := awslocal.NewTargets()
	queues := sqs.Open(st.StateDir, clock.Now)
	t.Cleanup(func() { queues.Close() })
	targets.Register("sqs", queues)
	st.Edge.Handle("sqs", queues.Handler(), sqs.TargetPrefix)
	topics := sns.Open(st.StateDir, targets, clock.Now, nil)
	t.Cleanup(func() { topics.Close() })
	targets.Register("sns", topics)
	st.Edge.Handle("sns", topics.Handler())
	st.Edge.UnsignedActions("sns", "ConfirmSubscription", "Unsubscribe")
	return &env{st: st, clock: clock, sns: topics, c: awssns.NewFromConfig(st.Config()), q: awssqs.NewFromConfig(st.Config())}
}

func code(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	return ""
}

func (e *env) topic(t *testing.T, name string, attrs map[string]string) string {
	t.Helper()
	out, err := e.c.CreateTopic(context.Background(), &awssns.CreateTopicInput{Name: aws.String(name), Attributes: attrs})
	if err != nil {
		t.Fatalf("CreateTopic %s: %v", name, err)
	}
	return aws.ToString(out.TopicArn)
}

func (e *env) queue(t *testing.T, name string, attrs map[string]string) (url, arn string) {
	t.Helper()
	out, err := e.q.CreateQueue(context.Background(), &awssqs.CreateQueueInput{QueueName: aws.String(name), Attributes: attrs})
	if err != nil {
		t.Fatal(err)
	}
	url = aws.ToString(out.QueueUrl)
	return url, "arn:aws:sqs:us-east-1:000000000000:" + name
}

func (e *env) subscribe(t *testing.T, topicARN, proto, endpoint string, attrs map[string]string) string {
	t.Helper()
	out, err := e.c.Subscribe(context.Background(), &awssns.SubscribeInput{TopicArn: &topicARN, Protocol: &proto, Endpoint: &endpoint, Attributes: attrs, ReturnSubscriptionArn: true})
	if err != nil {
		t.Fatalf("Subscribe %s %s: %v", proto, endpoint, err)
	}
	return aws.ToString(out.SubscriptionArn)
}

func (e *env) drain(t *testing.T, queueURL string) []sqstypes.Message {
	t.Helper()
	var all []sqstypes.Message
	for {
		out, err := e.q.ReceiveMessage(context.Background(), &awssqs.ReceiveMessageInput{QueueUrl: &queueURL, MaxNumberOfMessages: 10, MessageAttributeNames: []string{"All"}, VisibilityTimeout: 600})
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Messages) == 0 {
			return all
		}
		all = append(all, out.Messages...)
	}
}

func TestTopicLifecycle(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	arn := e.topic(t, "alerts", map[string]string{"DisplayName": "Alerts"})
	if arn != "arn:aws:sns:us-east-1:000000000000:alerts" {
		t.Errorf("arn = %s", arn)
	}
	if again := e.topic(t, "alerts", map[string]string{"DisplayName": "Alerts"}); again != arn {
		t.Errorf("idempotent create = %s", again)
	}
	if _, err := e.c.CreateTopic(ctx, &awssns.CreateTopicInput{Name: aws.String("alerts"), Attributes: map[string]string{"DisplayName": "Other"}}); code(err) != "InvalidParameter" {
		t.Errorf("create with other attributes: %v", err)
	}
	for _, bad := range []string{"has space", "x.fifo"} {
		if _, err := e.c.CreateTopic(ctx, &awssns.CreateTopicInput{Name: aws.String(bad)}); code(err) != "InvalidParameter" {
			t.Errorf("CreateTopic %q: %v", bad, err)
		}
	}
	if _, err := e.c.CreateTopic(ctx, &awssns.CreateTopicInput{Name: aws.String("t2"), Attributes: map[string]string{"Bogus": "1"}}); code(err) != "InvalidParameter" {
		t.Errorf("unknown attribute: %v", err)
	}

	attrs, err := e.c.GetTopicAttributes(ctx, &awssns.GetTopicAttributesInput{TopicArn: &arn})
	if err != nil {
		t.Fatal(err)
	}
	a := attrs.Attributes
	if a["TopicArn"] != arn || a["DisplayName"] != "Alerts" || a["Owner"] != "000000000000" || a["SubscriptionsConfirmed"] != "0" || !strings.Contains(a["Policy"], "__default_statement_ID") {
		t.Errorf("attributes = %v", a)
	}
	policy := `{"Version":"2012-10-17","Statement":[]}`
	if _, err := e.c.SetTopicAttributes(ctx, &awssns.SetTopicAttributesInput{TopicArn: &arn, AttributeName: aws.String("Policy"), AttributeValue: &policy}); err != nil {
		t.Fatal(err)
	}
	attrs, _ = e.c.GetTopicAttributes(ctx, &awssns.GetTopicAttributesInput{TopicArn: &arn})
	if attrs.Attributes["Policy"] != policy {
		t.Errorf("Policy = %s, want it as sent", attrs.Attributes["Policy"])
	}
	if _, err := e.c.SetTopicAttributes(ctx, &awssns.SetTopicAttributesInput{TopicArn: &arn, AttributeName: aws.String("Policy"), AttributeValue: aws.String("nope")}); code(err) != "InvalidParameter" {
		t.Errorf("bad policy JSON: %v", err)
	}

	missing := "arn:aws:sns:us-east-1:000000000000:missing"
	var nf *types.NotFoundException
	if _, err := e.c.GetTopicAttributes(ctx, &awssns.GetTopicAttributesInput{TopicArn: &missing}); !errors.As(err, &nf) {
		t.Errorf("GetTopicAttributes on a missing topic: %v, want NotFoundException", err)
	}

	// Tags.
	if _, err := e.c.TagResource(ctx, &awssns.TagResourceInput{ResourceArn: &arn, Tags: []types.Tag{{Key: aws.String("env"), Value: aws.String("dev")}, {Key: aws.String("team"), Value: aws.String("a")}}}); err != nil {
		t.Fatal(err)
	}
	e.c.UntagResource(ctx, &awssns.UntagResourceInput{ResourceArn: &arn, TagKeys: []string{"team"}})
	tags, err := e.c.ListTagsForResource(ctx, &awssns.ListTagsForResourceInput{ResourceArn: &arn})
	if err != nil || len(tags.Tags) != 1 || aws.ToString(tags.Tags[0].Key) != "env" {
		t.Errorf("tags = %v, %v", tags, err)
	}
	var rnf *types.ResourceNotFoundException
	if _, err := e.c.ListTagsForResource(ctx, &awssns.ListTagsForResourceInput{ResourceArn: &missing}); !errors.As(err, &rnf) {
		t.Errorf("tags of a missing topic: %v", err)
	}

	list, err := e.c.ListTopics(ctx, &awssns.ListTopicsInput{})
	if err != nil || len(list.Topics) != 1 {
		t.Errorf("topics = %v, %v", list, err)
	}
	if _, err := e.c.DeleteTopic(ctx, &awssns.DeleteTopicInput{TopicArn: &arn}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.DeleteTopic(ctx, &awssns.DeleteTopicInput{TopicArn: &arn}); err != nil {
		t.Errorf("deleting a deleted topic: %v", err)
	}
	if list, _ := e.c.ListTopics(ctx, &awssns.ListTopicsInput{}); len(list.Topics) != 0 {
		t.Errorf("topics after delete = %v", list.Topics)
	}
}

func TestSubscriptions(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	topic := e.topic(t, "t", nil)
	_, qarn := e.queue(t, "q", nil)

	sub := e.subscribe(t, topic, "sqs", qarn, map[string]string{"RawMessageDelivery": "true", "FilterPolicy": `{"kind":["a"]}`})
	if !strings.HasPrefix(sub, topic+":") {
		t.Errorf("subscription arn = %s", sub)
	}
	if again := e.subscribe(t, topic, "sqs", qarn, map[string]string{"RawMessageDelivery": "true", "FilterPolicy": `{"kind":["a"]}`}); again != sub {
		t.Errorf("subscribing twice gave %s", again)
	}
	if _, err := e.c.Subscribe(ctx, &awssns.SubscribeInput{TopicArn: &topic, Protocol: aws.String("sqs"), Endpoint: &qarn, Attributes: map[string]string{"RawMessageDelivery": "false"}}); code(err) != "InvalidParameter" {
		t.Errorf("subscribing with other attributes: %v", err)
	}

	attrs, err := e.c.GetSubscriptionAttributes(ctx, &awssns.GetSubscriptionAttributesInput{SubscriptionArn: &sub})
	if err != nil {
		t.Fatal(err)
	}
	a := attrs.Attributes
	if a["RawMessageDelivery"] != "true" || a["FilterPolicy"] != `{"kind":["a"]}` || a["FilterPolicyScope"] != "MessageAttributes" ||
		a["PendingConfirmation"] != "false" || a["Protocol"] != "sqs" || a["Endpoint"] != qarn || a["TopicArn"] != topic {
		t.Errorf("attributes = %v", a)
	}
	if _, err := e.c.SetSubscriptionAttributes(ctx, &awssns.SetSubscriptionAttributesInput{SubscriptionArn: &sub, AttributeName: aws.String("FilterPolicy"), AttributeValue: aws.String(`{"kind":[{"bogus":1}]}`)}); code(err) != "InvalidParameter" {
		t.Errorf("invalid filter policy: %v", err)
	}
	if _, err := e.c.SetSubscriptionAttributes(ctx, &awssns.SetSubscriptionAttributesInput{SubscriptionArn: &sub, AttributeName: aws.String("FilterPolicyScope"), AttributeValue: aws.String("MessageBody")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.SetSubscriptionAttributes(ctx, &awssns.SetSubscriptionAttributesInput{SubscriptionArn: &sub, AttributeName: aws.String("FilterPolicy"), AttributeValue: aws.String(`{"order":{"id":[1]}}`)}); err != nil {
		t.Errorf("nested policy with the MessageBody scope: %v", err)
	}
	if _, err := e.c.SetSubscriptionAttributes(ctx, &awssns.SetSubscriptionAttributesInput{SubscriptionArn: &sub, AttributeName: aws.String("Bogus"), AttributeValue: aws.String("x")}); code(err) != "InvalidParameter" {
		t.Errorf("unknown attribute: %v", err)
	}

	for _, bad := range []struct{ proto, endpoint string }{{"carrier-pigeon", "x"}, {"sqs", "not-an-arn"}, {"http", "ftp://x"}, {"email", "nobody"}, {"lambda", qarn}} {
		if _, err := e.c.Subscribe(ctx, &awssns.SubscribeInput{TopicArn: &topic, Protocol: &bad.proto, Endpoint: &bad.endpoint}); code(err) != "InvalidParameter" {
			t.Errorf("Subscribe %s %s: %v", bad.proto, bad.endpoint, err)
		}
	}
	missing := "arn:aws:sns:us-east-1:000000000000:missing"
	if _, err := e.c.Subscribe(ctx, &awssns.SubscribeInput{TopicArn: &missing, Protocol: aws.String("sqs"), Endpoint: &qarn}); code(err) != "NotFound" {
		t.Errorf("Subscribe to a missing topic: %v", err)
	}

	// Email waits for confirmation and shows as pending.
	out, err := e.c.Subscribe(ctx, &awssns.SubscribeInput{TopicArn: &topic, Protocol: aws.String("email"), Endpoint: aws.String("dev@example.com")})
	if err != nil || aws.ToString(out.SubscriptionArn) != "pending confirmation" {
		t.Errorf("email subscribe = %v, %v", out, err)
	}
	byTopic, err := e.c.ListSubscriptionsByTopic(ctx, &awssns.ListSubscriptionsByTopicInput{TopicArn: &topic})
	if err != nil || len(byTopic.Subscriptions) != 2 {
		t.Fatalf("by topic = %v, %v", byTopic, err)
	}
	if aws.ToString(byTopic.Subscriptions[1].SubscriptionArn) != "PendingConfirmation" || aws.ToString(byTopic.Subscriptions[0].SubscriptionArn) != sub {
		t.Errorf("subscriptions = %+v", byTopic.Subscriptions)
	}
	if all, _ := e.c.ListSubscriptions(ctx, &awssns.ListSubscriptionsInput{}); len(all.Subscriptions) != 2 {
		t.Errorf("all subscriptions = %d", len(all.Subscriptions))
	}
	ta, _ := e.c.GetTopicAttributes(ctx, &awssns.GetTopicAttributesInput{TopicArn: &topic})
	if ta.Attributes["SubscriptionsConfirmed"] != "1" || ta.Attributes["SubscriptionsPending"] != "1" {
		t.Errorf("subscription counts = %v", ta.Attributes)
	}

	if _, err := e.c.Unsubscribe(ctx, &awssns.UnsubscribeInput{SubscriptionArn: &sub}); err != nil {
		t.Fatal(err)
	}
	var nf *types.NotFoundException
	if _, err := e.c.GetSubscriptionAttributes(ctx, &awssns.GetSubscriptionAttributesInput{SubscriptionArn: &sub}); !errors.As(err, &nf) {
		t.Errorf("after unsubscribe: %v", err)
	}
	// Deleting the topic removes its subscriptions.
	e.c.DeleteTopic(ctx, &awssns.DeleteTopicInput{TopicArn: &topic})
	if all, _ := e.c.ListSubscriptions(ctx, &awssns.ListSubscriptionsInput{}); len(all.Subscriptions) != 0 {
		t.Errorf("subscriptions left after the topic was deleted: %v", all.Subscriptions)
	}
}

// The core path: a publish reaches the queue as SNS's envelope, and a filter
// policy keeps a message that doesn't match out.
func TestPublishToQueueWithFilterPolicy(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	topic := e.topic(t, "orders", nil)
	qurl, qarn := e.queue(t, "orders-q", nil)
	e.subscribe(t, topic, "sqs", qarn, map[string]string{"FilterPolicy": `{"kind":["order"]}`})

	str := func(v string) types.MessageAttributeValue {
		return types.MessageAttributeValue{DataType: aws.String("String"), StringValue: aws.String(v)}
	}
	pub, err := e.c.Publish(ctx, &awssns.PublishInput{TopicArn: &topic, Message: aws.String("order 1"), Subject: aws.String("New order"),
		MessageAttributes: map[string]types.MessageAttributeValue{"kind": str("order"), "n": {DataType: aws.String("Number"), StringValue: aws.String("5")}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.Publish(ctx, &awssns.PublishInput{TopicArn: &topic, Message: aws.String("refund 1"), MessageAttributes: map[string]types.MessageAttributeValue{"kind": str("refund")}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.Publish(ctx, &awssns.PublishInput{TopicArn: &topic, Message: aws.String("untyped")}); err != nil {
		t.Fatal(err)
	}

	got := e.drain(t, qurl)
	if len(got) != 1 {
		t.Fatalf("the queue got %d messages, want only the matching one", len(got))
	}
	var env struct {
		Type, MessageId, TopicArn, Subject, Message, Timestamp, SignatureVersion, Signature, SigningCertURL, UnsubscribeURL string
		MessageAttributes                                                                                                   map[string]struct{ Type, Value string }
	}
	if err := json.Unmarshal([]byte(aws.ToString(got[0].Body)), &env); err != nil {
		t.Fatalf("body isn't the SNS envelope: %v\n%s", err, aws.ToString(got[0].Body))
	}
	if env.Type != "Notification" || env.MessageId != aws.ToString(pub.MessageId) || env.TopicArn != topic || env.Subject != "New order" || env.Message != "order 1" ||
		env.Timestamp != "2026-12-04T12:00:00.000Z" || env.SignatureVersion != "1" || env.Signature == "" || env.SigningCertURL == "" ||
		!strings.HasPrefix(env.UnsubscribeURL, e.st.URL+"/?Action=Unsubscribe&SubscriptionArn=") {
		t.Errorf("envelope = %+v", env)
	}
	if env.MessageAttributes["kind"].Value != "order" || env.MessageAttributes["n"].Type != "Number" || env.MessageAttributes["n"].Value != "5" {
		t.Errorf("envelope attributes = %v", env.MessageAttributes)
	}
}

func TestRawDeliveryAndMessageStructure(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	topic := e.topic(t, "t", nil)
	rawURL, rawARN := e.queue(t, "raw", nil)
	envURL, envARN := e.queue(t, "wrapped", nil)
	e.subscribe(t, topic, "sqs", rawARN, map[string]string{"RawMessageDelivery": "true"})
	e.subscribe(t, topic, "sqs", envARN, nil)

	_, err := e.c.Publish(ctx, &awssns.PublishInput{TopicArn: &topic, MessageStructure: aws.String("json"),
		Message:           aws.String(`{"default":"fallback","sqs":"for queues"}`),
		MessageAttributes: map[string]types.MessageAttributeValue{"k": {DataType: aws.String("String"), StringValue: aws.String("v")}}})
	if err != nil {
		t.Fatal(err)
	}
	raw := e.drain(t, rawURL)
	if len(raw) != 1 || aws.ToString(raw[0].Body) != "for queues" || aws.ToString(raw[0].MessageAttributes["k"].StringValue) != "v" {
		t.Fatalf("raw delivery = %+v", raw)
	}
	wrapped := e.drain(t, envURL)
	if len(wrapped) != 1 || !strings.Contains(aws.ToString(wrapped[0].Body), `"Message": "for queues"`) {
		t.Errorf("wrapped delivery = %+v", wrapped)
	}

	for name, msg := range map[string]string{"no default": `{"sqs":"x"}`, "not JSON": `nope`, "non-string entry": `{"default":1}`} {
		if _, err := e.c.Publish(ctx, &awssns.PublishInput{TopicArn: &topic, MessageStructure: aws.String("json"), Message: aws.String(msg)}); code(err) != "InvalidParameter" {
			t.Errorf("%s: %v", name, err)
		}
	}
	bad := []awssns.PublishInput{
		{TopicArn: &topic, Message: aws.String("")},
		{TopicArn: &topic, Message: aws.String("x"), Subject: aws.String(strings.Repeat("s", 101))},
		{TopicArn: &topic, Message: aws.String("x"), Subject: aws.String("line\nbreak")},
		{TopicArn: &topic, Message: aws.String(strings.Repeat("x", 262145))},
		{TopicArn: &topic, Message: aws.String("x"), MessageGroupId: aws.String("g")},
		{TopicArn: &topic, Message: aws.String("x"), MessageAttributes: map[string]types.MessageAttributeValue{"a": {DataType: aws.String("Bogus"), StringValue: aws.String("x")}}},
	}
	for i := range bad {
		if _, err := e.c.Publish(ctx, &bad[i]); code(err) != "InvalidParameter" {
			t.Errorf("bad publish %d: %v", i, err)
		}
	}
	missing := "arn:aws:sns:us-east-1:000000000000:missing"
	if _, err := e.c.Publish(ctx, &awssns.PublishInput{TopicArn: &missing, Message: aws.String("x")}); code(err) != "NotFound" {
		t.Errorf("publish to a missing topic: %v", err)
	}
}

func TestMessageBodyFilterScope(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	topic := e.topic(t, "t", nil)
	qurl, qarn := e.queue(t, "q", nil)
	e.subscribe(t, topic, "sqs", qarn, map[string]string{"RawMessageDelivery": "true", "FilterPolicyScope": "MessageBody",
		"FilterPolicy": `{"order":{"total":[{"numeric":[">",100]}],"region":[{"prefix":"eu-"}]}}`})
	for _, body := range []string{`{"order":{"total":150,"region":"eu-west-1"}}`, `{"order":{"total":50,"region":"eu-west-1"}}`, `{"order":{"total":150,"region":"us-east-1"}}`, `not json`} {
		if _, err := e.c.Publish(ctx, &awssns.PublishInput{TopicArn: &topic, Message: aws.String(body)}); err != nil {
			t.Fatal(err)
		}
	}
	got := e.drain(t, qurl)
	if len(got) != 1 || !strings.Contains(aws.ToString(got[0].Body), `"total":150,"region":"eu-west-1"`) {
		t.Errorf("delivered %d messages: %v", len(got), got)
	}
}

func TestPublishBatchAndPhoneNumber(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	topic := e.topic(t, "t", nil)
	qurl, qarn := e.queue(t, "q", nil)
	e.subscribe(t, topic, "sqs", qarn, map[string]string{"RawMessageDelivery": "true"})
	out, err := e.c.PublishBatch(ctx, &awssns.PublishBatchInput{TopicArn: &topic, PublishBatchRequestEntries: []types.PublishBatchRequestEntry{
		{Id: aws.String("a"), Message: aws.String("one")},
		{Id: aws.String("b"), Message: aws.String("two")},
		{Id: aws.String("c"), Message: aws.String("")},
	}})
	if err != nil || len(out.Successful) != 2 || len(out.Failed) != 1 || aws.ToString(out.Failed[0].Id) != "c" || aws.ToString(out.Failed[0].Code) != "InvalidParameter" || !out.Failed[0].SenderFault {
		t.Fatalf("PublishBatch = %+v, %v", out, err)
	}
	if got := e.drain(t, qurl); len(got) != 2 {
		t.Errorf("queue got %d messages", len(got))
	}
	var dup *types.BatchEntryIdsNotDistinctException
	if _, err := e.c.PublishBatch(ctx, &awssns.PublishBatchInput{TopicArn: &topic, PublishBatchRequestEntries: []types.PublishBatchRequestEntry{
		{Id: aws.String("a"), Message: aws.String("1")}, {Id: aws.String("a"), Message: aws.String("2")}}}); !errors.As(err, &dup) {
		t.Errorf("duplicate batch ids: %v", err)
	}
	if pub, err := e.c.Publish(ctx, &awssns.PublishInput{PhoneNumber: aws.String("+15555550100"), Message: aws.String("hi")}); err != nil || pub.MessageId == nil {
		t.Errorf("SMS publish = %v, %v", pub, err)
	}
}

func TestFIFOTopicToFIFOQueue(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	topic := e.topic(t, "t.fifo", map[string]string{"FifoTopic": "true"})
	qurl, qarn := e.queue(t, "q.fifo", map[string]string{"FifoQueue": "true"})
	_, stdARN := e.queue(t, "std", nil)
	if _, err := e.c.Subscribe(ctx, &awssns.SubscribeInput{TopicArn: &topic, Protocol: aws.String("sqs"), Endpoint: &stdARN}); code(err) != "InvalidParameter" {
		t.Errorf("standard queue on a FIFO topic: %v", err)
	}
	e.subscribe(t, topic, "sqs", qarn, map[string]string{"RawMessageDelivery": "true"})

	if _, err := e.c.Publish(ctx, &awssns.PublishInput{TopicArn: &topic, Message: aws.String("x")}); code(err) != "InvalidParameter" {
		t.Errorf("no group id: %v", err)
	}
	if _, err := e.c.Publish(ctx, &awssns.PublishInput{TopicArn: &topic, Message: aws.String("x"), MessageGroupId: aws.String("g")}); code(err) != "InvalidParameter" {
		t.Errorf("no dedup id: %v", err)
	}
	publish := func(msg, group, dedup string) *awssns.PublishOutput {
		out, err := e.c.Publish(ctx, &awssns.PublishInput{TopicArn: &topic, Message: &msg, MessageGroupId: &group, MessageDeduplicationId: &dedup})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	first := publish("m1", "g", "d1")
	dup := publish("m1 again", "g", "d1")
	publish("m2", "g", "d2")
	if aws.ToString(first.MessageId) != aws.ToString(dup.MessageId) || aws.ToString(first.SequenceNumber) == "" {
		t.Errorf("duplicate within the window: %v vs %v", first, dup)
	}
	got, _ := e.q.ReceiveMessage(ctx, &awssqs.ReceiveMessageInput{QueueUrl: &qurl, MaxNumberOfMessages: 10, MessageSystemAttributeNames: []sqstypes.MessageSystemAttributeName{"All"}})
	if len(got.Messages) != 2 || aws.ToString(got.Messages[0].Body) != "m1" || aws.ToString(got.Messages[1].Body) != "m2" || got.Messages[0].Attributes["MessageGroupId"] != "g" {
		t.Errorf("FIFO queue got %+v", got.Messages)
	}
	e.clock.Advance(6 * time.Minute)
	after := publish("m1 later", "g", "d1")
	if aws.ToString(after.MessageId) == aws.ToString(first.MessageId) {
		t.Error("the same dedup id after the window should publish again")
	}
	cb := e.topic(t, "cb.fifo", map[string]string{"FifoTopic": "true", "ContentBasedDeduplication": "true"})
	a, _ := e.c.Publish(ctx, &awssns.PublishInput{TopicArn: &cb, Message: aws.String("same"), MessageGroupId: aws.String("g")})
	b, err := e.c.Publish(ctx, &awssns.PublishInput{TopicArn: &cb, Message: aws.String("same"), MessageGroupId: aws.String("g")})
	if err != nil || aws.ToString(a.MessageId) != aws.ToString(b.MessageId) {
		t.Errorf("content-based dedup: %v %v %v", a, b, err)
	}
}

// receiver collects what an HTTP subscription is sent.
type receiver struct {
	mu     sync.Mutex
	got    []recorded
	status atomic.Int32
	srv    *httptest.Server
}

type recorded struct {
	header http.Header
	body   string
}

func newReceiver(t *testing.T) *receiver {
	r := &receiver{}
	r.status.Store(200)
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.got = append(r.got, recorded{req.Header.Clone(), string(b)})
		r.mu.Unlock()
		w.WriteHeader(int(r.status.Load()))
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *receiver) messages() []recorded {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recorded(nil), r.got...)
}

func TestHTTPSubscriptionConfirmationAndDelivery(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	hook := newReceiver(t)
	topic := e.topic(t, "t", nil)

	out, err := e.c.Subscribe(ctx, &awssns.SubscribeInput{TopicArn: &topic, Protocol: aws.String("http"), Endpoint: &hook.srv.URL})
	if err != nil || aws.ToString(out.SubscriptionArn) != "pending confirmation" {
		t.Fatalf("Subscribe = %v, %v", out, err)
	}
	msgs := hook.messages()
	if len(msgs) != 1 || msgs[0].header.Get("x-amz-sns-message-type") != "SubscriptionConfirmation" || msgs[0].header.Get("x-amz-sns-topic-arn") != topic {
		t.Fatalf("confirmation request = %+v", msgs)
	}
	var conf struct{ Type, Token, SubscribeURL, TopicArn string }
	if err := json.Unmarshal([]byte(msgs[0].body), &conf); err != nil || conf.Type != "SubscriptionConfirmation" || conf.Token == "" {
		t.Fatalf("confirmation body = %s (%v)", msgs[0].body, err)
	}

	// Nothing is delivered until the subscription is confirmed.
	e.c.Publish(ctx, &awssns.PublishInput{TopicArn: &topic, Message: aws.String("too early")})
	if n := len(hook.messages()); n != 1 {
		t.Errorf("a pending subscription received a notification (%d requests)", n)
	}
	if _, err := e.c.ConfirmSubscription(ctx, &awssns.ConfirmSubscriptionInput{TopicArn: &topic, Token: aws.String("wrong")}); code(err) != "InvalidParameter" {
		t.Errorf("wrong token: %v", err)
	}
	// The SubscribeURL works without credentials, as it does for a real endpoint.
	resp, err := http.Get(conf.SubscribeURL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("SubscribeURL answered %d: %s", resp.StatusCode, body)
	}
	subs, _ := e.c.ListSubscriptionsByTopic(ctx, &awssns.ListSubscriptionsByTopicInput{TopicArn: &topic})
	if len(subs.Subscriptions) != 1 || aws.ToString(subs.Subscriptions[0].SubscriptionArn) == "PendingConfirmation" {
		t.Fatalf("subscriptions after confirming = %+v", subs.Subscriptions)
	}
	subARN := aws.ToString(subs.Subscriptions[0].SubscriptionArn)

	pub, _ := e.c.Publish(ctx, &awssns.PublishInput{TopicArn: &topic, Message: aws.String("hello"), Subject: aws.String("hi")})
	msgs = hook.messages()
	if len(msgs) != 2 {
		t.Fatalf("requests = %d", len(msgs))
	}
	n := msgs[1]
	if n.header.Get("x-amz-sns-message-type") != "Notification" || n.header.Get("x-amz-sns-message-id") != aws.ToString(pub.MessageId) ||
		n.header.Get("x-amz-sns-subscription-arn") != subARN || !strings.HasPrefix(n.header.Get("Content-Type"), "text/plain") {
		t.Errorf("notification headers = %v", n.header)
	}
	if !strings.Contains(n.body, `"Message": "hello"`) || !strings.Contains(n.body, `"Subject": "hi"`) {
		t.Errorf("notification body = %s", n.body)
	}

	// Unsubscribing through the link in the message.
	var notif struct{ UnsubscribeURL string }
	json.Unmarshal([]byte(n.body), &notif)
	resp, err = http.Get(notif.UnsubscribeURL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if subs, _ := e.c.ListSubscriptionsByTopic(ctx, &awssns.ListSubscriptionsByTopicInput{TopicArn: &topic}); len(subs.Subscriptions) != 0 {
		t.Errorf("subscription survived its UnsubscribeURL: %v", subs.Subscriptions)
	}
}

func TestFailedDeliveriesRetryThenDeadLetter(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	hook := newReceiver(t)
	dlqURL, dlqARN := e.queue(t, "dlq", nil)
	topic := e.topic(t, "t", nil)

	sub := e.subscribe(t, topic, "http", hook.srv.URL, map[string]string{"RedrivePolicy": `{"deadLetterTargetArn":"` + dlqARN + `"}`})
	if _, err := e.c.ConfirmSubscription(ctx, &awssns.ConfirmSubscriptionInput{TopicArn: &topic, Token: aws.String(tokenOf(t, hook))}); err != nil {
		t.Fatal(err)
	}
	_ = sub
	before := len(hook.messages())

	hook.status.Store(500)
	e.c.Publish(ctx, &awssns.PublishInput{TopicArn: &topic, Message: aws.String("flaky")})
	if n := len(hook.messages()) - before; n != 1 {
		t.Fatalf("first attempt count = %d", n)
	}
	// Retries are due after 1, 2 and 4 seconds on the clock; nothing before.
	e.sns.Tick(ctx)
	if n := len(hook.messages()) - before; n != 1 {
		t.Errorf("retried before the delay: %d attempts", n)
	}
	e.clock.Advance(time.Second)
	e.sns.Tick(ctx)
	if n := len(hook.messages()) - before; n != 2 {
		t.Errorf("after 1s: %d attempts, want 2", n)
	}
	e.clock.Advance(time.Second)
	e.sns.Tick(ctx)
	if n := len(hook.messages()) - before; n != 2 {
		t.Errorf("the second retry came after 1s instead of 2: %d attempts", n)
	}
	e.clock.Advance(time.Second)
	e.sns.Tick(ctx)
	e.clock.Advance(4 * time.Second)
	e.sns.Tick(ctx)
	if n := len(hook.messages()) - before; n != 4 {
		t.Errorf("attempts = %d, want the first try and three retries", n)
	}
	if got := e.drain(t, dlqURL); len(got) != 1 || !strings.Contains(aws.ToString(got[0].Body), `"Message": "flaky"`) {
		t.Errorf("dead-letter queue = %v", got)
	}
	e.clock.Advance(time.Hour)
	e.sns.Tick(ctx)
	if n := len(hook.messages()) - before; n != 4 {
		t.Errorf("kept retrying after giving up: %d attempts", n)
	}

	// A retry that succeeds stops the retries.
	e.c.Publish(ctx, &awssns.PublishInput{TopicArn: &topic, Message: aws.String("recovers")})
	hook.status.Store(200)
	count := len(hook.messages())
	e.clock.Advance(time.Second)
	e.sns.Tick(ctx)
	e.clock.Advance(time.Minute)
	e.sns.Tick(ctx)
	if n := len(hook.messages()) - count; n != 1 {
		t.Errorf("attempts after recovery = %d, want 1", n)
	}
}

func tokenOf(t *testing.T, r *receiver) string {
	t.Helper()
	for _, m := range r.messages() {
		var c struct{ Type, Token string }
		if json.Unmarshal([]byte(m.body), &c) == nil && c.Type == "SubscriptionConfirmation" {
			return c.Token
		}
	}
	t.Fatal("no confirmation message was sent")
	return ""
}

// Other services publish through the "sns" receiver.
func TestReceiverPublishesToTopic(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	topic := e.topic(t, "events", nil)
	qurl, qarn := e.queue(t, "q", nil)
	e.subscribe(t, topic, "sqs", qarn, map[string]string{"RawMessageDelivery": "true", "FilterPolicy": `{"source":["s3"]}`})
	err := e.sns.Receive(ctx, topic, awslocal.Message{Body: []byte(`{"Records":[]}`), Attributes: map[string]string{"source": "s3"}})
	if err != nil {
		t.Fatal(err)
	}
	e.sns.Receive(ctx, topic, awslocal.Message{Body: []byte("other"), Attributes: map[string]string{"source": "ec2"}})
	got := e.drain(t, qurl)
	if len(got) != 1 || aws.ToString(got[0].Body) != `{"Records":[]}` {
		t.Errorf("queue got %v", got)
	}
	if err := e.sns.Receive(ctx, "arn:aws:sns:us-east-1:000000000000:nope", awslocal.Message{Body: []byte("x")}); err == nil || !strings.Contains(err.Error(), "NotFound") {
		t.Errorf("receive for a missing topic: %v", err)
	}
}

// A subscription to a lambda function goes through the "lambda" receiver as
// the event Lambda would get.
func TestLambdaDeliveryUsesTheLambdaEventShape(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	targets := awslocal.NewTargets()
	topics := sns.Open(e.st.StateDir, targets, e.clock.Now, nil)
	t.Cleanup(func() { topics.Close() })
	st := awstest.New(t)
	st.Edge.Handle("sns", topics.Handler())
	c := awssns.NewFromConfig(st.Config())
	fn := &captureReceiver{}
	targets.Register("lambda", fn)

	out, _ := c.CreateTopic(ctx, &awssns.CreateTopicInput{Name: aws.String("t")})
	arn := "arn:aws:lambda:us-east-1:000000000000:function:handler"
	if _, err := c.Subscribe(ctx, &awssns.SubscribeInput{TopicArn: out.TopicArn, Protocol: aws.String("lambda"), Endpoint: &arn}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Publish(ctx, &awssns.PublishInput{TopicArn: out.TopicArn, Message: aws.String("go"), Subject: aws.String("s")}); err != nil {
		t.Fatal(err)
	}
	var ev struct {
		Records []struct {
			EventSource          string
			EventSubscriptionArn string
			Sns                  struct{ Type, Message, Subject, TopicArn string }
		}
	}
	if err := json.Unmarshal(fn.body, &ev); err != nil || len(ev.Records) != 1 {
		t.Fatalf("event = %s (%v)", fn.body, err)
	}
	r := ev.Records[0]
	if fn.arn != arn || r.EventSource != "aws:sns" || r.Sns.Message != "go" || r.Sns.Subject != "s" || r.Sns.Type != "Notification" || !strings.HasPrefix(r.EventSubscriptionArn, aws.ToString(out.TopicArn)+":") {
		t.Errorf("event = %+v sent to %s", r, fn.arn)
	}
}

type captureReceiver struct {
	arn  string
	body []byte
}

func (c *captureReceiver) Receive(_ context.Context, arn string, m awslocal.Message) error {
	c.arn, c.body = arn, m.Body
	return nil
}

func TestTopicPermissions(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	arn := e.topic(t, "permissions", nil)
	getPolicy := func() string {
		t.Helper()
		out, err := e.c.GetTopicAttributes(ctx, &awssns.GetTopicAttributesInput{TopicArn: &arn})
		if err != nil {
			t.Fatal(err)
		}
		return out.Attributes["Policy"]
	}
	original := getPolicy()
	in := &awssns.AddPermissionInput{
		TopicArn: &arn, Label: aws.String("allow-publish"),
		AWSAccountId: []string{"111122223333", "444455556666"}, ActionName: []string{"Publish", "GetTopicAttributes"},
	}
	if _, err := e.c.AddPermission(ctx, in); err != nil {
		t.Fatal(err)
	}
	var policy struct {
		Statement []struct {
			Sid, Effect, Resource string
			Principal             struct{ AWS json.RawMessage }
			Action                []string
		}
	}
	if err := json.Unmarshal([]byte(getPolicy()), &policy); err != nil {
		t.Fatal(err)
	}
	if len(policy.Statement) != 2 || policy.Statement[0].Sid != "__default_statement_ID" {
		t.Fatalf("policy statements = %+v", policy.Statement)
	}
	grant := policy.Statement[1]
	if grant.Sid != *in.Label || grant.Effect != "Allow" || grant.Resource != arn ||
		string(grant.Principal.AWS) != `["111122223333","444455556666"]` ||
		strings.Join(grant.Action, ",") != "sns:Publish,sns:GetTopicAttributes" {
		t.Fatalf("permission statement = %+v", grant)
	}
	if _, err := e.c.AddPermission(ctx, in); code(err) != "InvalidParameter" {
		t.Fatalf("duplicate permission: %v", err)
	}
	remove := &awssns.RemovePermissionInput{TopicArn: &arn, Label: in.Label}
	if _, err := e.c.RemovePermission(ctx, remove); err != nil {
		t.Fatal(err)
	}
	if got := getPolicy(); got != original {
		t.Fatalf("policy after removal = %s, want %s", got, original)
	}
	if _, err := e.c.RemovePermission(ctx, remove); code(err) != "InvalidParameter" {
		t.Fatalf("remove unknown label: %v", err)
	}
	remove.TopicArn = aws.String(arn + "-missing")
	if _, err := e.c.RemovePermission(ctx, remove); code(err) != "NotFound" {
		t.Fatalf("remove from missing topic: %v", err)
	}
}
