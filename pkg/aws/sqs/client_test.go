package sqs_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awssqs "github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/aws/smithy-go"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/sqs"
)

type env struct {
	st    *awstest.Stack
	svc   *sqs.Service
	clock *awstest.Clock
	c     *awssqs.Client
}

func start(t *testing.T) *env {
	t.Helper()
	st := awstest.New(t)
	clock := awstest.NewClock()
	svc := sqs.Open(st.StateDir, clock.Now)
	t.Cleanup(func() { svc.Close() })
	st.Edge.Handle("sqs", svc.Handler(), sqs.TargetPrefix)
	return &env{st: st, svc: svc, clock: clock, c: awssqs.NewFromConfig(st.Config())}
}

func code(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	return ""
}

func (e *env) create(t *testing.T, name string, attrs map[string]string) string {
	t.Helper()
	out, err := e.c.CreateQueue(context.Background(), &awssqs.CreateQueueInput{QueueName: aws.String(name), Attributes: attrs})
	if err != nil {
		t.Fatalf("CreateQueue %s: %v", name, err)
	}
	return aws.ToString(out.QueueUrl)
}

func (e *env) send(t *testing.T, url, body string) {
	t.Helper()
	if _, err := e.c.SendMessage(context.Background(), &awssqs.SendMessageInput{QueueUrl: &url, MessageBody: &body}); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
}

func (e *env) receive(t *testing.T, url string, n int) []types.Message {
	t.Helper()
	out, err := e.c.ReceiveMessage(context.Background(), &awssqs.ReceiveMessageInput{
		QueueUrl: &url, MaxNumberOfMessages: int32(n), MessageSystemAttributeNames: []types.MessageSystemAttributeName{"All"}, MessageAttributeNames: []string{"All"},
	})
	if err != nil {
		t.Fatalf("ReceiveMessage: %v", err)
	}
	return out.Messages
}

func bodies(ms []types.Message) []string {
	var out []string
	for _, m := range ms {
		out = append(out, aws.ToString(m.Body))
	}
	return out
}

func attrOf(t *testing.T, e *env, url string, names ...types.QueueAttributeName) map[string]string {
	t.Helper()
	out, err := e.c.GetQueueAttributes(context.Background(), &awssqs.GetQueueAttributesInput{QueueUrl: &url, AttributeNames: names})
	if err != nil {
		t.Fatal(err)
	}
	return out.Attributes
}

func TestQueueLifecycle(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	url := e.create(t, "orders", map[string]string{"VisibilityTimeout": "45"})
	if !strings.HasPrefix(url, e.st.URL+"/000000000000/orders") {
		t.Errorf("queue URL = %s, want the edge's address with account and name", url)
	}
	if again := e.create(t, "orders", map[string]string{"VisibilityTimeout": "45"}); again != url {
		t.Errorf("idempotent create returned %s", again)
	}
	_, err := e.c.CreateQueue(ctx, &awssqs.CreateQueueInput{QueueName: aws.String("orders"), Attributes: map[string]string{"VisibilityTimeout": "50"}})
	var exists *types.QueueNameExists
	if !errors.As(err, &exists) {
		t.Errorf("create with other attributes: %v, want QueueNameExists", err)
	}
	if _, err := e.c.CreateQueue(ctx, &awssqs.CreateQueueInput{QueueName: aws.String("bad name")}); code(err) != "InvalidParameterValue" {
		t.Errorf("bad name: %v", err)
	}
	if _, err := e.c.CreateQueue(ctx, &awssqs.CreateQueueInput{QueueName: aws.String("q2"), Attributes: map[string]string{"Bogus": "1"}}); code(err) != "InvalidAttributeName" {
		t.Errorf("unknown attribute: %v", err)
	}

	got, err := e.c.GetQueueUrl(ctx, &awssqs.GetQueueUrlInput{QueueName: aws.String("orders")})
	if err != nil || aws.ToString(got.QueueUrl) != url {
		t.Errorf("GetQueueUrl = %v, %v", got, err)
	}
	_, err = e.c.GetQueueUrl(ctx, &awssqs.GetQueueUrlInput{QueueName: aws.String("missing")})
	var none *types.QueueDoesNotExist
	if !errors.As(err, &none) {
		t.Errorf("GetQueueUrl on a missing queue: %v, want QueueDoesNotExist", err)
	}

	attrs := attrOf(t, e, url, types.QueueAttributeNameAll)
	for k, want := range map[string]string{
		"QueueArn": "arn:aws:sqs:us-east-1:000000000000:orders", "VisibilityTimeout": "45", "DelaySeconds": "0",
		"MessageRetentionPeriod": "345600", "ApproximateNumberOfMessages": "0", "SqsManagedSseEnabled": "true",
	} {
		if attrs[k] != want {
			t.Errorf("%s = %q, want %q", k, attrs[k], want)
		}
	}
	if attrs["CreatedTimestamp"] != "1796385600" {
		t.Errorf("CreatedTimestamp = %s, want the stepped clock's time", attrs["CreatedTimestamp"])
	}
	if _, ok := attrs["FifoQueue"]; ok {
		t.Error("a standard queue reports FifoQueue")
	}
	e.clock.Advance(time.Minute)
	pol := `{"Version":"2012-10-17","Statement":[]}`
	if _, err := e.c.SetQueueAttributes(ctx, &awssqs.SetQueueAttributesInput{QueueUrl: &url, Attributes: map[string]string{"Policy": pol, "DelaySeconds": "5"}}); err != nil {
		t.Fatal(err)
	}
	attrs = attrOf(t, e, url, "Policy", "DelaySeconds", "LastModifiedTimestamp")
	if attrs["Policy"] != pol || attrs["DelaySeconds"] != "5" || attrs["LastModifiedTimestamp"] != "1796385660" || len(attrs) != 3 {
		t.Errorf("after SetQueueAttributes: %v", attrs)
	}
	if _, err := e.c.SetQueueAttributes(ctx, &awssqs.SetQueueAttributesInput{QueueUrl: &url, Attributes: map[string]string{"Policy": ""}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := attrOf(t, e, url, "All")["Policy"]; ok {
		t.Error("an empty Policy should remove it")
	}

	// Tags, at creation and after.
	tagged, err := e.c.CreateQueue(ctx, &awssqs.CreateQueueInput{QueueName: aws.String("tagged"), Tags: map[string]string{"env": "dev"}})
	if err != nil {
		t.Fatal(err)
	}
	turl := aws.ToString(tagged.QueueUrl)
	e.c.TagQueue(ctx, &awssqs.TagQueueInput{QueueUrl: &turl, Tags: map[string]string{"team": "a", "env": "prod"}})
	e.c.UntagQueue(ctx, &awssqs.UntagQueueInput{QueueUrl: &turl, TagKeys: []string{"team"}})
	tags, err := e.c.ListQueueTags(ctx, &awssqs.ListQueueTagsInput{QueueUrl: &turl})
	if err != nil || len(tags.Tags) != 1 || tags.Tags["env"] != "prod" {
		t.Errorf("tags = %v, %v", tags, err)
	}

	// Listing, with a prefix and in pages.
	for _, n := range []string{"jobs-a", "jobs-b", "jobs-c"} {
		e.create(t, n, nil)
	}
	list, err := e.c.ListQueues(ctx, &awssqs.ListQueuesInput{QueueNamePrefix: aws.String("jobs-"), MaxResults: aws.Int32(2)})
	if err != nil || len(list.QueueUrls) != 2 || list.NextToken == nil {
		t.Fatalf("first page = %v, %v", list, err)
	}
	rest, err := e.c.ListQueues(ctx, &awssqs.ListQueuesInput{QueueNamePrefix: aws.String("jobs-"), MaxResults: aws.Int32(2), NextToken: list.NextToken})
	if err != nil || len(rest.QueueUrls) != 1 || rest.NextToken != nil || !strings.HasSuffix(rest.QueueUrls[0], "/jobs-c") {
		t.Errorf("second page = %v, %v", rest, err)
	}
	all, _ := e.c.ListQueues(ctx, &awssqs.ListQueuesInput{})
	if len(all.QueueUrls) != 5 {
		t.Errorf("all queues = %v", all.QueueUrls)
	}

	if _, err := e.c.DeleteQueue(ctx, &awssqs.DeleteQueueInput{QueueUrl: &url}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.DeleteQueue(ctx, &awssqs.DeleteQueueInput{QueueUrl: &url}); !errors.As(err, &none) {
		t.Errorf("second delete: %v", err)
	}
}

func TestSendReceiveDeleteAndVisibility(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	url := e.create(t, "q", map[string]string{"VisibilityTimeout": "30"})

	sent, err := e.c.SendMessage(ctx, &awssqs.SendMessageInput{
		QueueUrl: &url, MessageBody: aws.String("hello"),
		MessageAttributes: map[string]types.MessageAttributeValue{
			"color": {DataType: aws.String("String"), StringValue: aws.String("red")},
			"n":     {DataType: aws.String("Number"), StringValue: aws.String("3")},
			"raw":   {DataType: aws.String("Binary"), BinaryValue: []byte{1, 2, 3}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(sent.MD5OfMessageBody) != "5d41402abc4b2a76b9719d911017c592" {
		t.Errorf("MD5OfMessageBody = %s", aws.ToString(sent.MD5OfMessageBody))
	}
	if sent.MD5OfMessageAttributes == nil {
		t.Error("no MD5OfMessageAttributes")
	}
	if _, err := e.c.SendMessage(ctx, &awssqs.SendMessageInput{QueueUrl: &url, MessageBody: aws.String("x"), MessageAttributes: map[string]types.MessageAttributeValue{
		"bad": {DataType: aws.String("Nope"), StringValue: aws.String("x")}}}); code(err) != "InvalidParameterValue" {
		t.Errorf("bad attribute type: %v", err)
	}

	msgs := e.receive(t, url, 10)
	if len(msgs) != 1 {
		t.Fatalf("received %d messages", len(msgs))
	}
	m := msgs[0]
	if aws.ToString(m.Body) != "hello" || aws.ToString(m.MessageId) != aws.ToString(sent.MessageId) {
		t.Errorf("message = %+v", m)
	}
	if aws.ToString(m.MD5OfMessageAttributes) != aws.ToString(sent.MD5OfMessageAttributes) || len(m.MessageAttributes) != 3 {
		t.Errorf("attributes came back as %v (md5 %s vs %s)", m.MessageAttributes, aws.ToString(m.MD5OfMessageAttributes), aws.ToString(sent.MD5OfMessageAttributes))
	}
	if m.Attributes["ApproximateReceiveCount"] != "1" || m.Attributes["SentTimestamp"] != "1796385600000" || m.Attributes["SenderId"] == "" {
		t.Errorf("system attributes = %v", m.Attributes)
	}
	if got := attrOf(t, e, url, "ApproximateNumberOfMessages", "ApproximateNumberOfMessagesNotVisible"); got["ApproximateNumberOfMessages"] != "0" || got["ApproximateNumberOfMessagesNotVisible"] != "1" {
		t.Errorf("counts while in flight = %v", got)
	}
	if again := e.receive(t, url, 10); len(again) != 0 {
		t.Errorf("an in-flight message was received again: %v", bodies(again))
	}

	// Visibility timeout runs on the clock.
	e.clock.Advance(29 * time.Second)
	if again := e.receive(t, url, 10); len(again) != 0 {
		t.Error("visible before the timeout")
	}
	e.clock.Advance(2 * time.Second)
	again := e.receive(t, url, 10)
	if len(again) != 1 || again[0].Attributes["ApproximateReceiveCount"] != "2" {
		t.Fatalf("after the timeout: %v", again)
	}
	if aws.ToString(again[0].ReceiptHandle) == aws.ToString(m.ReceiptHandle) {
		t.Error("a new receive gets a new receipt handle")
	}

	// ChangeMessageVisibility moves the deadline; 0 makes it visible now.
	h := again[0].ReceiptHandle
	if _, err := e.c.ChangeMessageVisibility(ctx, &awssqs.ChangeMessageVisibilityInput{QueueUrl: &url, ReceiptHandle: h, VisibilityTimeout: 120}); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(60 * time.Second)
	if len(e.receive(t, url, 1)) != 0 {
		t.Error("extended timeout ended early")
	}
	if _, err := e.c.ChangeMessageVisibility(ctx, &awssqs.ChangeMessageVisibilityInput{QueueUrl: &url, ReceiptHandle: h, VisibilityTimeout: 0}); err != nil {
		t.Fatal(err)
	}
	third := e.receive(t, url, 1)
	if len(third) != 1 {
		t.Fatal("not visible after setting the timeout to 0")
	}
	if _, err := e.c.DeleteMessage(ctx, &awssqs.DeleteMessageInput{QueueUrl: &url, ReceiptHandle: third[0].ReceiptHandle}); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(time.Hour)
	if left := e.receive(t, url, 10); len(left) != 0 {
		t.Errorf("deleted message came back: %v", bodies(left))
	}
	var notInflight *types.MessageNotInflight
	if _, err := e.c.ChangeMessageVisibility(ctx, &awssqs.ChangeMessageVisibilityInput{QueueUrl: &url, ReceiptHandle: h, VisibilityTimeout: 5}); !errors.As(err, &notInflight) {
		t.Errorf("changing a deleted message: %v, want MessageNotInflight", err)
	}
	var badHandle *types.ReceiptHandleIsInvalid
	if _, err := e.c.DeleteMessage(ctx, &awssqs.DeleteMessageInput{QueueUrl: &url, ReceiptHandle: aws.String("garbage!")}); !errors.As(err, &badHandle) {
		t.Errorf("garbage handle: %v", err)
	}
}

func TestMessageAttributeAndSystemFilters(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	url := e.create(t, "q", nil)
	e.c.SendMessage(ctx, &awssqs.SendMessageInput{QueueUrl: &url, MessageBody: aws.String("b"), MessageAttributes: map[string]types.MessageAttributeValue{
		"order.id": {DataType: aws.String("String"), StringValue: aws.String("1")},
		"other":    {DataType: aws.String("String"), StringValue: aws.String("2")},
	}})
	out, err := e.c.ReceiveMessage(ctx, &awssqs.ReceiveMessageInput{QueueUrl: &url, MessageAttributeNames: []string{"order.*"}})
	if err != nil || len(out.Messages) != 1 {
		t.Fatal(err)
	}
	m := out.Messages[0]
	if len(m.MessageAttributes) != 1 || m.MessageAttributes["order.id"].StringValue == nil || len(m.Attributes) != 0 {
		t.Errorf("filtered message = attributes %v, system %v", m.MessageAttributes, m.Attributes)
	}
}

func TestDelayAndRetention(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	url := e.create(t, "q", map[string]string{"DelaySeconds": "10", "MessageRetentionPeriod": "120", "VisibilityTimeout": "3600"})
	e.send(t, url, "queue-delayed")
	if _, err := e.c.SendMessage(ctx, &awssqs.SendMessageInput{QueueUrl: &url, MessageBody: aws.String("short"), DelaySeconds: 3}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.SendMessage(ctx, &awssqs.SendMessageInput{QueueUrl: &url, MessageBody: aws.String("long"), DelaySeconds: 60}); err != nil {
		t.Fatal(err)
	}
	if got := bodies(e.receive(t, url, 10)); len(got) != 0 {
		t.Errorf("before any delay ends: %v", got)
	}
	if got := attrOf(t, e, url, "ApproximateNumberOfMessagesDelayed"); got["ApproximateNumberOfMessagesDelayed"] != "3" {
		t.Errorf("delayed = %v", got)
	}
	// DelaySeconds on the call overrides the queue's.
	e.clock.Advance(4 * time.Second)
	if got := bodies(e.receive(t, url, 10)); len(got) != 1 || got[0] != "short" {
		t.Errorf("after 4s: %v", got)
	}
	e.clock.Advance(7 * time.Second)
	if got := bodies(e.receive(t, url, 10)); len(got) != 1 || got[0] != "queue-delayed" {
		t.Errorf("after 11s: %v", got)
	}
	e.clock.Advance(50 * time.Second)
	if got := bodies(e.receive(t, url, 10)); len(got) != 1 || got[0] != "long" {
		t.Errorf("after 61s: %v", got)
	}

	// Retention: expired messages are deleted by Tick.
	e.send(t, url, "old")
	e.clock.Advance(11 * time.Second)
	e.clock.Advance(2 * time.Minute)
	e.svc.Tick(ctx)
	if n := attrOf(t, e, url, "ApproximateNumberOfMessages")["ApproximateNumberOfMessages"]; n != "0" {
		t.Errorf("messages after retention = %s", n)
	}
}

func TestDeadLetterRedrive(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	dlq := e.create(t, "dlq", nil)
	policy := `{"deadLetterTargetArn":"arn:aws:sqs:us-east-1:000000000000:dlq","maxReceiveCount":2}`
	src := e.create(t, "src", map[string]string{"VisibilityTimeout": "10", "RedrivePolicy": policy})
	if _, err := e.c.CreateQueue(ctx, &awssqs.CreateQueueInput{QueueName: aws.String("bad"), Attributes: map[string]string{
		"RedrivePolicy": `{"deadLetterTargetArn":"arn:aws:sqs:us-east-1:000000000000:nope","maxReceiveCount":2}`}}); code(err) != "InvalidParameterValue" {
		t.Errorf("redrive to a missing queue: %v", err)
	}

	sources, err := e.c.ListDeadLetterSourceQueues(ctx, &awssqs.ListDeadLetterSourceQueuesInput{QueueUrl: &dlq})
	if err != nil || len(sources.QueueUrls) != 1 || sources.QueueUrls[0] != src {
		t.Errorf("dead-letter sources = %v, %v", sources, err)
	}

	e.send(t, src, "poison")
	for range 2 {
		if len(e.receive(t, src, 1)) != 1 {
			t.Fatal("expected a delivery")
		}
		e.clock.Advance(11 * time.Second)
	}
	// Out of receives: the next look moves it, and nothing is handed out.
	if got := e.receive(t, src, 1); len(got) != 0 {
		t.Fatalf("a third delivery: %v", bodies(got))
	}
	moved := e.receive(t, dlq, 1)
	if len(moved) != 1 || aws.ToString(moved[0].Body) != "poison" {
		t.Fatalf("dead-letter queue got %v", moved)
	}
	if moved[0].Attributes["DeadLetterQueueSourceArn"] != "arn:aws:sqs:us-east-1:000000000000:src" || moved[0].Attributes["ApproximateReceiveCount"] != "1" {
		t.Errorf("moved message attributes = %v", moved[0].Attributes)
	}

	// Tick moves it too, without anyone receiving.
	e.send(t, src, "poison2")
	for range 2 {
		e.receive(t, src, 1)
		e.clock.Advance(11 * time.Second)
	}
	e.svc.Tick(ctx)
	if n := attrOf(t, e, dlq, "ApproximateNumberOfMessages")["ApproximateNumberOfMessages"]; n != "1" {
		t.Errorf("dead-letter queue has %s visible messages after Tick, want 1 (the first is in flight)", n)
	}
}

func TestFIFOQueue(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	if _, err := e.c.CreateQueue(ctx, &awssqs.CreateQueueInput{QueueName: aws.String("plain.fifo")}); code(err) != "InvalidParameterValue" {
		t.Errorf(".fifo without FifoQueue: %v", err)
	}
	url := e.create(t, "jobs.fifo", map[string]string{"FifoQueue": "true", "VisibilityTimeout": "30"})
	attrs := attrOf(t, e, url, "All")
	if attrs["FifoQueue"] != "true" || attrs["ContentBasedDeduplication"] != "false" || attrs["DeduplicationScope"] != "queue" {
		t.Errorf("FIFO attributes = %v", attrs)
	}
	send := func(body, group, dedup string) *awssqs.SendMessageOutput {
		in := &awssqs.SendMessageInput{QueueUrl: &url, MessageBody: &body}
		if group != "" {
			in.MessageGroupId = &group
		}
		if dedup != "" {
			in.MessageDeduplicationId = &dedup
		}
		out, err := e.c.SendMessage(ctx, in)
		if err != nil {
			t.Fatalf("send %s: %v", body, err)
		}
		return out
	}
	if _, err := e.c.SendMessage(ctx, &awssqs.SendMessageInput{QueueUrl: &url, MessageBody: aws.String("x"), MessageDeduplicationId: aws.String("d")}); code(err) != "MissingParameter" {
		t.Errorf("no group: %v", err)
	}
	if _, err := e.c.SendMessage(ctx, &awssqs.SendMessageInput{QueueUrl: &url, MessageBody: aws.String("x"), MessageGroupId: aws.String("g")}); code(err) != "InvalidParameterValue" {
		t.Errorf("no dedup id and no content-based dedup: %v", err)
	}

	a1 := send("a1", "A", "1")
	dup := send("a1 again", "A", "1")
	if aws.ToString(dup.MessageId) != aws.ToString(a1.MessageId) || aws.ToString(dup.SequenceNumber) != aws.ToString(a1.SequenceNumber) {
		t.Error("a duplicate within the window should return the original's ids")
	}
	a2 := send("a2", "A", "2")
	send("b1", "B", "3")
	if aws.ToString(a2.SequenceNumber) <= aws.ToString(a1.SequenceNumber) {
		t.Errorf("sequence numbers don't increase: %s then %s", aws.ToString(a1.SequenceNumber), aws.ToString(a2.SequenceNumber))
	}

	// One batch per group: A's two messages arrive together, in order, and B is separate
	// only if the call asks for more than A has; group A is then locked until it's done.
	got := e.receive(t, url, 10)
	if g := bodies(got); strings.Join(g, ",") != "a1,a2,b1" {
		t.Fatalf("first receive = %v", g)
	}
	if got[0].Attributes["MessageGroupId"] != "A" || got[0].Attributes["SequenceNumber"] == "" || got[0].Attributes["MessageDeduplicationId"] != "1" {
		t.Errorf("FIFO system attributes = %v", got[0].Attributes)
	}
	send("a3", "A", "4")
	if len(e.receive(t, url, 10)) != 0 {
		t.Error("group A has messages in flight, so a3 must wait")
	}
	e.c.DeleteMessageBatch(ctx, &awssqs.DeleteMessageBatchInput{QueueUrl: &url, Entries: []types.DeleteMessageBatchRequestEntry{
		{Id: aws.String("1"), ReceiptHandle: got[0].ReceiptHandle}, {Id: aws.String("2"), ReceiptHandle: got[1].ReceiptHandle}}})
	if g := bodies(e.receive(t, url, 10)); strings.Join(g, ",") != "a3" {
		t.Errorf("after deleting A's batch: %v", g)
	}

	// The window is 5 minutes.
	e.clock.Advance(5*time.Minute + time.Second)
	again := send("a1 later", "A", "1")
	if aws.ToString(again.MessageId) == aws.ToString(a1.MessageId) {
		t.Error("the same dedup id after the window should be a new message")
	}
	if _, err := e.c.SendMessage(ctx, &awssqs.SendMessageInput{QueueUrl: &url, MessageBody: aws.String("x"), MessageGroupId: aws.String("g"), MessageDeduplicationId: aws.String("z"), DelaySeconds: 5}); code(err) != "InvalidParameterValue" {
		t.Errorf("per-message delay on a FIFO queue: %v", err)
	}

	// Content-based deduplication.
	cb := e.create(t, "cb.fifo", map[string]string{"FifoQueue": "true", "ContentBasedDeduplication": "true"})
	first, _ := e.c.SendMessage(ctx, &awssqs.SendMessageInput{QueueUrl: &cb, MessageBody: aws.String("same"), MessageGroupId: aws.String("g")})
	second, err := e.c.SendMessage(ctx, &awssqs.SendMessageInput{QueueUrl: &cb, MessageBody: aws.String("same"), MessageGroupId: aws.String("g")})
	if err != nil || aws.ToString(first.MessageId) != aws.ToString(second.MessageId) {
		t.Errorf("content-based dedup: %v %v", first, second)
	}

	// A retry with the same ReceiveRequestAttemptId returns the same messages.
	aid := aws.String("attempt-1")
	r1, _ := e.c.ReceiveMessage(ctx, &awssqs.ReceiveMessageInput{QueueUrl: &cb, ReceiveRequestAttemptId: aid})
	r2, _ := e.c.ReceiveMessage(ctx, &awssqs.ReceiveMessageInput{QueueUrl: &cb, ReceiveRequestAttemptId: aid})
	if len(r1.Messages) != 1 || len(r2.Messages) != 1 || aws.ToString(r1.Messages[0].MessageId) != aws.ToString(r2.Messages[0].MessageId) {
		t.Errorf("attempt id retry: %v / %v", r1.Messages, r2.Messages)
	}
}

func TestBatches(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	url := e.create(t, "q", nil)
	out, err := e.c.SendMessageBatch(ctx, &awssqs.SendMessageBatchInput{QueueUrl: &url, Entries: []types.SendMessageBatchRequestEntry{
		{Id: aws.String("a"), MessageBody: aws.String("one")},
		{Id: aws.String("b"), MessageBody: aws.String("two"), MessageAttributes: map[string]types.MessageAttributeValue{"k": {DataType: aws.String("String"), StringValue: aws.String("v")}}},
		{Id: aws.String("c"), MessageBody: aws.String("")},
		{Id: aws.String("d"), MessageBody: aws.String("four"), DelaySeconds: 1000},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Successful) != 2 || len(out.Failed) != 2 {
		t.Fatalf("successful %d, failed %d", len(out.Successful), len(out.Failed))
	}
	for _, f := range out.Failed {
		if !f.SenderFault || aws.ToString(f.Code) == "" {
			t.Errorf("failure %+v", f)
		}
	}
	var notDistinct *types.BatchEntryIdsNotDistinct
	var tooMany *types.TooManyEntriesInBatchRequest
	if _, err := e.c.SendMessageBatch(ctx, &awssqs.SendMessageBatchInput{QueueUrl: &url, Entries: []types.SendMessageBatchRequestEntry{
		{Id: aws.String("a"), MessageBody: aws.String("1")}, {Id: aws.String("a"), MessageBody: aws.String("2")}}}); !errors.As(err, &notDistinct) {
		t.Errorf("duplicate ids: %v", err)
	}
	var many []types.SendMessageBatchRequestEntry
	for i := range 11 {
		many = append(many, types.SendMessageBatchRequestEntry{Id: aws.String(fmt.Sprint(i)), MessageBody: aws.String("x")})
	}
	if _, err := e.c.SendMessageBatch(ctx, &awssqs.SendMessageBatchInput{QueueUrl: &url, Entries: many}); !errors.As(err, &tooMany) {
		t.Errorf("11 entries: %v", err)
	}

	msgs := e.receive(t, url, 10)
	if len(msgs) != 2 {
		t.Fatalf("received %d", len(msgs))
	}
	del, err := e.c.DeleteMessageBatch(ctx, &awssqs.DeleteMessageBatchInput{QueueUrl: &url, Entries: []types.DeleteMessageBatchRequestEntry{
		{Id: aws.String("x"), ReceiptHandle: msgs[0].ReceiptHandle}, {Id: aws.String("y"), ReceiptHandle: aws.String("!!")}}})
	if err != nil || len(del.Successful) != 1 || len(del.Failed) != 1 || aws.ToString(del.Failed[0].Code) != "ReceiptHandleIsInvalid" {
		t.Errorf("DeleteMessageBatch = %+v, %v", del, err)
	}
	vis, err := e.c.ChangeMessageVisibilityBatch(ctx, &awssqs.ChangeMessageVisibilityBatchInput{QueueUrl: &url, Entries: []types.ChangeMessageVisibilityBatchRequestEntry{
		{Id: aws.String("x"), ReceiptHandle: msgs[1].ReceiptHandle, VisibilityTimeout: 0}}})
	if err != nil || len(vis.Successful) != 1 {
		t.Errorf("ChangeMessageVisibilityBatch = %+v, %v", vis, err)
	}
	if _, err := e.c.PurgeQueue(ctx, &awssqs.PurgeQueueInput{QueueUrl: &url}); err != nil {
		t.Fatal(err)
	}
	if n := attrOf(t, e, url, "ApproximateNumberOfMessages")["ApproximateNumberOfMessages"]; n != "0" {
		t.Errorf("after purge: %s", n)
	}
}

func TestLongPollReturnsAsSoonAsAMessageIsThere(t *testing.T) {
	e := start(t)
	url := e.create(t, "q", map[string]string{"ReceiveMessageWaitTimeSeconds": "20"})
	e.send(t, url, "ready")
	// The message is already there, so the 20 second default wait doesn't happen.
	out, err := e.c.ReceiveMessage(context.Background(), &awssqs.ReceiveMessageInput{QueueUrl: &url})
	if err != nil || len(out.Messages) != 1 {
		t.Errorf("receive = %v, %v", out, err)
	}
}

func TestAddAndRemovePermission(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	url := e.create(t, "q", nil)
	if _, err := e.c.AddPermission(ctx, &awssqs.AddPermissionInput{QueueUrl: &url, Label: aws.String("share"), AWSAccountIds: []string{"111122223333"}, Actions: []string{"SendMessage"}}); err != nil {
		t.Fatal(err)
	}
	pol := attrOf(t, e, url, "Policy")["Policy"]
	if !strings.Contains(pol, `"Sid":"share"`) || !strings.Contains(pol, "arn:aws:iam::111122223333:root") || !strings.Contains(pol, "SQS:SendMessage") {
		t.Errorf("policy = %s", pol)
	}
	if _, err := e.c.RemovePermission(ctx, &awssqs.RemovePermissionInput{QueueUrl: &url, Label: aws.String("share")}); err != nil {
		t.Fatal(err)
	}
	if _, ok := attrOf(t, e, url, "All")["Policy"]; ok {
		t.Error("policy remains after removing its only statement")
	}
}

// post sends an awsQuery form the way older SQS clients do.
func post(t *testing.T, target string, form url.Values) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20261204/us-east-1/sqs/aws4_request, SignedHeaders=host, Signature=x")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestAwsQueryProtocol(t *testing.T) {
	e := start(t)
	status, body := post(t, e.st.URL, url.Values{"Action": {"CreateQueue"}, "QueueName": {"legacy"}, "Attribute.1.Name": {"VisibilityTimeout"}, "Attribute.1.Value": {"15"},
		"Tag.1.Key": {"env"}, "Tag.1.Value": {"dev"}})
	qurl := e.st.URL + "/000000000000/legacy"
	if status != 200 || !strings.Contains(body, "<QueueUrl>"+qurl+"</QueueUrl>") || !strings.Contains(body, `xmlns="http://queue.amazonaws.com/doc/2012-11-05/"`) {
		t.Fatalf("CreateQueue: %d %s", status, body)
	}
	// POST to the queue URL, with no QueueUrl in the form.
	status, body = post(t, qurl, url.Values{"Action": {"SendMessage"}, "MessageBody": {"hi & bye"},
		"MessageAttribute.1.Name": {"k"}, "MessageAttribute.1.Value.DataType": {"String"}, "MessageAttribute.1.Value.StringValue": {"v"}})
	if status != 200 || !strings.Contains(body, "<MD5OfMessageBody>") || !strings.Contains(body, "<MD5OfMessageAttributes>") {
		t.Fatalf("SendMessage: %d %s", status, body)
	}
	status, body = post(t, qurl, url.Values{"Action": {"ReceiveMessage"}, "AttributeName.1": {"All"}, "MessageAttributeName.1": {"All"}})
	for _, want := range []string{"<Body>hi &amp; bye</Body>", "<Name>ApproximateReceiveCount</Name>", "<Value>1</Value>", "<MessageAttribute><Name>k</Name><Value><DataType>String</DataType><StringValue>v</StringValue></Value></MessageAttribute>"} {
		if !strings.Contains(body, want) {
			t.Errorf("ReceiveMessage lacks %s:\n%s", want, body)
		}
	}
	status, body = post(t, e.st.URL, url.Values{"Action": {"GetQueueUrl"}, "QueueName": {"missing"}})
	if status != 400 || !strings.Contains(body, "<Code>AWS.SimpleQueueService.NonExistentQueue</Code>") || !strings.Contains(body, "<Type>Sender</Type>") {
		t.Errorf("missing queue: %d %s", status, body)
	}
	status, body = post(t, e.st.URL, url.Values{"Action": {"ListQueueTags"}, "QueueUrl": {qurl}})
	if status != 200 || !strings.Contains(body, "<Tag><Key>env</Key><Value>dev</Value></Tag>") {
		t.Errorf("ListQueueTags: %d %s", status, body)
	}
}

func TestReceiverAndBatchAPI(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	std := e.create(t, "std", nil)
	fifo := e.create(t, "f.fifo", map[string]string{"FifoQueue": "true"})
	arn := "arn:aws:sqs:us-east-1:000000000000:std"

	if err := e.svc.Receive(ctx, arn, awslocal.Message{Body: []byte("from sns"), Attributes: map[string]string{"k": "v"}, Source: "arn:aws:sns:us-east-1:000000000000:t"}); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Receive(ctx, "arn:aws:sqs:us-east-1:000000000000:f.fifo", awslocal.Message{Body: []byte("one"), GroupID: "g", DeduplicationID: "d"}); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Receive(ctx, "arn:aws:sqs:us-east-1:000000000000:f.fifo", awslocal.Message{Body: []byte("one"), GroupID: "g", DeduplicationID: "d"}); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Receive(ctx, "arn:aws:sqs:us-east-1:000000000000:nope", awslocal.Message{Body: []byte("x")}); err == nil || !strings.Contains(err.Error(), "QueueDoesNotExist") {
		t.Errorf("delivery to a missing queue: %v", err)
	}
	if got := e.receive(t, fifo, 10); len(got) != 1 {
		t.Errorf("FIFO queue got %d messages, the second delivery was a duplicate", len(got))
	}

	msgs, err := e.svc.ReceiveBatch(ctx, arn, 5, 0)
	if err != nil || len(msgs) != 1 || msgs[0].Body != "from sns" || msgs[0].MessageAttributes["k"].StringValue != "v" || msgs[0].Attributes["SenderId"] != "arn:aws:sns:us-east-1:000000000000:t" {
		t.Fatalf("ReceiveBatch = %+v, %v", msgs, err)
	}
	if more, _ := e.svc.ReceiveBatch(ctx, arn, 5, 0); len(more) != 0 {
		t.Error("batch messages should be in flight")
	}
	if err := e.svc.DeleteBatch(ctx, arn, []string{msgs[0].ReceiptHandle}); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(time.Hour)
	if more, _ := e.svc.ReceiveBatch(ctx, arn, 5, 0); len(more) != 0 {
		t.Errorf("deleted batch message came back: %v", more)
	}
	if n := attrOf(t, e, std, "ApproximateNumberOfMessages")["ApproximateNumberOfMessages"]; n != "0" {
		t.Errorf("queue holds %s messages", n)
	}
}

func TestPurgeQueueLock(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	queue := e.create(t, "purge", nil)
	other := e.create(t, "other", nil)
	purge := func(url string) error {
		_, err := e.c.PurgeQueue(ctx, &awssqs.PurgeQueueInput{QueueUrl: &url})
		return err
	}
	e.send(t, queue, "purge me")
	if err := purge(queue); err != nil {
		t.Fatal(err)
	}
	e.send(t, queue, "keep me")
	e.clock.Advance(59 * time.Second)
	var inProgress *types.PurgeQueueInProgress
	if err := purge(queue); !errors.As(err, &inProgress) {
		t.Fatalf("second purge after 59s = %v, want PurgeQueueInProgress", err)
	}
	status, body := post(t, queue, url.Values{"Action": {"PurgeQueue"}})
	if status != http.StatusBadRequest || !strings.Contains(body, "<Code>AWS.SimpleQueueService.PurgeQueueInProgress</Code>") {
		t.Fatalf("awsQuery purge while locked: %d %s", status, body)
	}
	if err := purge(other); err != nil {
		t.Fatalf("purge of a different queue: %v", err)
	}
	if got := e.receive(t, queue, 1); len(got) != 1 || aws.ToString(got[0].Body) != "keep me" {
		t.Fatalf("after rejected purge, got %v", bodies(got))
	}
	e.clock.Advance(time.Second)
	if err := purge(queue); err != nil {
		t.Fatalf("purge after 60s: %v", err)
	}
}

func TestMessageMoveTasks(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	dlq := e.create(t, "dlq", nil)
	dlqARN := attrOf(t, e, dlq, "QueueArn")["QueueArn"]
	src := e.create(t, "source", map[string]string{
		"VisibilityTimeout": "10",
		"RedrivePolicy":     fmt.Sprintf(`{"deadLetterTargetArn":%q,"maxReceiveCount":1}`, dlqARN),
	})
	srcARN := attrOf(t, e, src, "QueueArn")["QueueArn"]
	if _, err := e.c.StartMessageMoveTask(ctx, &awssqs.StartMessageMoveTaskInput{SourceArn: &srcARN}); code(err) != "InvalidParameterValue" {
		t.Fatalf("start on non-DLQ: %v", err)
	}
	var missing *types.ResourceNotFoundException
	if _, err := e.c.StartMessageMoveTask(ctx, &awssqs.StartMessageMoveTaskInput{
		SourceArn: aws.String(srcARN + "-missing"),
	}); !errors.As(err, &missing) {
		t.Fatalf("start on missing queue: %v", err)
	}

	sent, err := e.c.SendMessage(ctx, &awssqs.SendMessageInput{QueueUrl: &src, MessageBody: aws.String("first"),
		MessageAttributes: map[string]types.MessageAttributeValue{"key": {DataType: aws.String("String"), StringValue: aws.String("value")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.send(t, src, "second")
	if got := e.receive(t, src, 2); len(got) != 2 {
		t.Fatalf("initial deliveries: %v", bodies(got))
	}
	e.clock.Advance(10 * time.Second)
	if got := e.receive(t, src, 2); len(got) != 0 {
		t.Fatalf("deliveries after maxReceiveCount: %v", bodies(got))
	}
	if got := attrOf(t, e, dlq, "ApproximateNumberOfMessages")["ApproximateNumberOfMessages"]; got != "2" {
		t.Fatalf("DLQ count = %s, want 2", got)
	}

	startMove := func(dest *string, rate *int32) *string {
		t.Helper()
		out, err := e.c.StartMessageMoveTask(ctx, &awssqs.StartMessageMoveTaskInput{
			SourceArn: &dlqARN, DestinationArn: dest, MaxNumberOfMessagesPerSecond: rate,
		})
		if err != nil || aws.ToString(out.TaskHandle) == "" {
			t.Fatalf("start move = %+v, %v", out, err)
		}
		return out.TaskHandle
	}
	list := func(limit *int32) []types.ListMessageMoveTasksResultEntry {
		t.Helper()
		out, err := e.c.ListMessageMoveTasks(ctx, &awssqs.ListMessageMoveTasksInput{SourceArn: &dlqARN, MaxResults: limit})
		if err != nil || len(out.Results) == 0 {
			t.Fatalf("list moves = %+v, %v", out, err)
		}
		return out.Results
	}
	check := func(status string, moved, toMove int64) types.ListMessageMoveTasksResultEntry {
		t.Helper()
		tasks := list(nil)
		task := tasks[0]
		if len(tasks) != 1 || aws.ToString(task.Status) != status || task.ApproximateNumberOfMessagesMoved != moved ||
			aws.ToInt64(task.ApproximateNumberOfMessagesToMove) != toMove {
			t.Fatalf("latest task = %+v, want status %s, %d moved, %d to move",
				tasks, status, moved, toMove)
		}
		return task
	}

	started := e.clock.Now().UnixMilli()
	handle := startMove(nil, aws.Int32(1))
	task := check("RUNNING", 0, 2)
	if aws.ToString(task.TaskHandle) != *handle || task.StartedTimestamp != started ||
		aws.ToString(task.SourceArn) != dlqARN || aws.ToInt32(task.MaxNumberOfMessagesPerSecond) != 1 || task.DestinationArn != nil {
		t.Fatalf("running task fields = %+v", task)
	}
	status, body := post(t, e.st.URL, url.Values{"Action": {"ListMessageMoveTasks"}, "SourceArn": {dlqARN}})
	if status != http.StatusOK || !strings.Contains(body, "<Result>") ||
		!strings.Contains(body, "<ApproximateNumberOfMessagesMoved>0</ApproximateNumberOfMessagesMoved>") ||
		!strings.Contains(body, "<TaskHandle>"+*handle+"</TaskHandle>") {
		t.Fatalf("awsQuery task list: %d %s", status, body)
	}
	var conflict *types.UnsupportedOperation
	if _, err := e.c.StartMessageMoveTask(ctx, &awssqs.StartMessageMoveTaskInput{SourceArn: &dlqARN}); !errors.As(err, &conflict) {
		t.Fatalf("start while running: %v", err)
	}

	e.clock.Advance(999 * time.Millisecond)
	e.svc.Tick(ctx)
	check("RUNNING", 0, 2)
	e.clock.Advance(time.Millisecond)
	e.svc.Tick(ctx)
	e.svc.Tick(ctx)
	check("RUNNING", 1, 2)
	first := e.receive(t, src, 2)
	if len(first) != 1 || aws.ToString(first[0].Body) != "first" ||
		aws.ToString(first[0].MessageAttributes["key"].StringValue) != "value" ||
		first[0].Attributes["ApproximateReceiveCount"] != "1" || aws.ToString(first[0].MessageId) == aws.ToString(sent.MessageId) {
		t.Fatalf("first redriven message = %+v", first)
	}
	e.clock.Advance(time.Second)
	e.svc.Tick(ctx)
	if completed := check("COMPLETED", 2, 0); completed.TaskHandle != nil {
		t.Fatalf("completed task still has a handle: %+v", completed)
	}
	if second := e.receive(t, src, 2); len(second) != 1 || aws.ToString(second[0].Body) != "second" {
		t.Fatalf("second redriven delivery: %v", bodies(second))
	}

	dest := e.create(t, "destination", nil)
	destARN := attrOf(t, e, dest, "QueueArn")["QueueArn"]
	e.send(t, dlq, "custom destination")
	e.send(t, dlq, "cancelled")
	handle = startMove(&destARN, aws.Int32(1))
	e.clock.Advance(time.Second)
	e.svc.Tick(ctx)
	cancelled, err := e.c.CancelMessageMoveTask(ctx, &awssqs.CancelMessageMoveTaskInput{TaskHandle: handle})
	if err != nil || cancelled.ApproximateNumberOfMessagesMoved != 1 {
		t.Fatalf("cancel move = %+v, %v", cancelled, err)
	}
	check("CANCELLING", 1, 2)
	e.clock.Advance(time.Second)
	e.svc.Tick(ctx)
	check("CANCELLED", 1, 2)
	if _, err := e.c.CancelMessageMoveTask(ctx, &awssqs.CancelMessageMoveTaskInput{TaskHandle: handle}); !errors.As(err, &missing) {
		t.Fatalf("cancel inactive task: %v", err)
	}
	tasks := list(aws.Int32(10))
	if len(tasks) != 2 || aws.ToString(tasks[0].DestinationArn) != destARN || aws.ToString(tasks[1].Status) != "COMPLETED" {
		t.Fatalf("task history = %+v", tasks)
	}
	if got := e.receive(t, dest, 2); len(got) != 1 || aws.ToString(got[0].Body) != "custom destination" {
		t.Fatalf("custom destination received %v", bodies(got))
	}
	if got := e.receive(t, dlq, 2); len(got) != 1 || aws.ToString(got[0].Body) != "cancelled" {
		t.Fatalf("DLQ after cancellation received %v", bodies(got))
	}

	e.send(t, dlq, "no original source")
	startMove(nil, nil)
	if task := check("RUNNING", 0, 2); task.MaxNumberOfMessagesPerSecond != nil {
		t.Fatalf("default rate should be omitted: %+v", task)
	}
	e.clock.Advance(time.Second)
	e.svc.Tick(ctx)
	if task := check("FAILED", 0, 2); aws.ToString(task.FailureReason) == "" {
		t.Fatalf("failed task missing failure reason: %+v", task)
	}
}
