package ses_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/smtp"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	lambdasdk "github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	s3sdk "github.com/aws/aws-sdk-go-v2/service/s3"
	sesv1 "github.com/aws/aws-sdk-go-v2/service/ses"
	v1 "github.com/aws/aws-sdk-go-v2/service/ses/types"
	sesv2 "github.com/aws/aws-sdk-go-v2/service/sesv2"
	v2 "github.com/aws/aws-sdk-go-v2/service/sesv2/types"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/s3"
	"github.com/6cclab/stackyard/pkg/aws/ses"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

const account, region = "000000000000", "us-east-1"

// mailEnv is a stack with the SMTP listener on, for tests that send and receive mail.
type mailEnv struct {
	cfg   aws.Config
	st    *stack.Stack
	ses   *ses.Service
	clock *awstest.Clock
	smtp  string
	ctx   context.Context
}

func startMail(t *testing.T, sandbox bool, runtime containers.Runtime) *mailEnv {
	t.Helper()
	clock := awstest.NewClock()
	cfg := &awslocal.Config{StateDir: t.TempDir(), DefaultRegion: region, Sandbox: sandbox}
	st, err := stack.Open(cfg, stack.Options{Now: clock.Now, Runtime: runtime})
	must(t, err)
	t.Cleanup(func() { st.Close() })
	st.SetEndpoint(edgeURL)
	svc := stack.Get[*ses.Service](st, "ses")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	svc.ServeSMTP(ln)
	awsCfg := aws.Config{Region: region, Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
		BaseEndpoint: aws.String(edgeURL), HTTPClient: edgeClient{st.Edge}}
	return &mailEnv{cfg: awsCfg, st: st, ses: svc, clock: clock, smtp: ln.Addr().String(), ctx: t.Context()}
}

func (e *mailEnv) outbox(t *testing.T, filter awslocal.MessageFilter) []awslocal.OutboxMessage {
	t.Helper()
	messages, err := e.ses.Messages(e.ctx, account, region, filter)
	must(t, err)
	return messages
}

// topicQueue makes an SNS topic that delivers to an SQS queue, and returns the topic's ARN
// and a function that reads what the topic has published.
func (e *mailEnv) topicQueue(t *testing.T, name string) (string, func() []string) {
	t.Helper()
	snsClient, sqsClient := sns.NewFromConfig(e.cfg), sqs.NewFromConfig(e.cfg)
	topic, err := snsClient.CreateTopic(e.ctx, &sns.CreateTopicInput{Name: aws.String(name)})
	must(t, err)
	queue, err := sqsClient.CreateQueue(e.ctx, &sqs.CreateQueueInput{QueueName: aws.String(name)})
	must(t, err)
	attrs, err := sqsClient.GetQueueAttributes(e.ctx, &sqs.GetQueueAttributesInput{QueueUrl: queue.QueueUrl, AttributeNames: []sqstypes.QueueAttributeName{sqstypes.QueueAttributeNameQueueArn}})
	must(t, err)
	_, err = snsClient.Subscribe(e.ctx, &sns.SubscribeInput{TopicArn: topic.TopicArn, Protocol: aws.String("sqs"),
		Endpoint: aws.String(attrs.Attributes["QueueArn"]), Attributes: map[string]string{"RawMessageDelivery": "true"}})
	must(t, err)
	return aws.ToString(topic.TopicArn), func() []string {
		t.Helper()
		out, err := sqsClient.ReceiveMessage(e.ctx, &sqs.ReceiveMessageInput{QueueUrl: queue.QueueUrl, MaxNumberOfMessages: 10})
		must(t, err)
		var bodies []string
		for _, m := range out.Messages {
			bodies = append(bodies, aws.ToString(m.Body))
			_, err := sqsClient.DeleteMessage(e.ctx, &sqs.DeleteMessageInput{QueueUrl: queue.QueueUrl, ReceiptHandle: m.ReceiptHandle})
			must(t, err)
		}
		return bodies
	}
}

func zipped(t *testing.T, name, source string) []byte {
	t.Helper()
	var data bytes.Buffer
	w := zip.NewWriter(&data)
	f, err := w.Create(name)
	must(t, err)
	_, err = io.WriteString(f, source)
	must(t, err)
	must(t, w.Close())
	return data.Bytes()
}

// sendMail delivers a message to the SMTP listener. It returns the listener's
// refusal, if it refuses the sender, a recipient or the message.
func sendMail(t *testing.T, addr, from string, to []string, subject, body string) error {
	t.Helper()
	conn, err := smtp.Dial(addr)
	must(t, err)
	defer conn.Close()
	if err := conn.Mail(from); err != nil {
		return err
	}
	for _, rcpt := range to {
		if err := conn.Rcpt(rcpt); err != nil {
			return err
		}
	}
	w, err := conn.Data()
	must(t, err)
	msg := "From: " + from + "\r\nTo: " + strings.Join(to, ", ") + "\r\nSubject: " + subject + "\r\n\r\n" + body + "\r\n"
	_, err = io.WriteString(w, msg)
	must(t, err)
	if err := w.Close(); err != nil {
		return err
	}
	return conn.Quit()
}

func TestReceiptRulesRunOnSMTPMail(t *testing.T) {
	events := make(chan map[string]any, 4)
	fake := containerstest.New()
	fake.Handler = func(containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var event map[string]any
			must(t, json.NewDecoder(r.Body).Decode(&event))
			events <- event
			io.WriteString(w, `{"disposition":"STOP_RULE_SET"}`)
		})
	}
	e := startMail(t, false, fake)
	first, lambdaClient, s3Client := sesv1.NewFromConfig(e.cfg), lambdasdk.NewFromConfig(e.cfg), s3sdk.NewFromConfig(e.cfg, func(o *s3sdk.Options) { o.UsePathStyle = true })
	ctx := e.ctx
	for _, bucket := range []string{"mail"} {
		_, err := s3Client.CreateBucket(ctx, &s3sdk.CreateBucketInput{Bucket: aws.String(bucket)})
		must(t, err)
	}
	topic, received := e.topicQueue(t, "received")
	fn, err := lambdaClient.CreateFunction(ctx, &lambdasdk.CreateFunctionInput{
		FunctionName: aws.String("inbound"), Role: aws.String("arn:aws:iam::000000000000:role/function"), Handler: aws.String("main.handler"),
		Runtime: lambdatypes.RuntimePython313, Code: &lambdatypes.FunctionCode{ZipFile: zipped(t, "main.py", "def handler(e, c): pass")},
	})
	must(t, err)

	_, err = first.VerifyDomainIdentity(ctx, &sesv1.VerifyDomainIdentityInput{Domain: aws.String("example.test")})
	must(t, err)
	_, err = first.CreateReceiptRuleSet(ctx, &sesv1.CreateReceiptRuleSetInput{RuleSetName: aws.String("inbound")})
	must(t, err)
	rules := []v1.ReceiptRule{
		{Name: aws.String("inbox"), Enabled: true, Recipients: []string{"inbox@example.test"}, Actions: []v1.ReceiptAction{
			{AddHeaderAction: &v1.AddHeaderAction{HeaderName: aws.String("X-Local"), HeaderValue: aws.String("seen")}},
			{S3Action: &v1.S3Action{BucketName: aws.String("mail"), ObjectKeyPrefix: aws.String("inbox/")}},
			{SNSAction: &v1.SNSAction{TopicArn: aws.String(topic)}},
			{LambdaAction: &v1.LambdaAction{FunctionArn: fn.FunctionArn, InvocationType: v1.InvocationTypeRequestResponse}},
		}},
		{Name: aws.String("everything"), Enabled: true, Actions: []v1.ReceiptAction{
			{S3Action: &v1.S3Action{BucketName: aws.String("mail"), ObjectKeyPrefix: aws.String("all/")}},
		}},
		{Name: aws.String("bounced"), Enabled: true, Recipients: []string{"nobody@example.test"}, Actions: []v1.ReceiptAction{
			{BounceAction: &v1.BounceAction{Sender: aws.String("postmaster@example.test"), SmtpReplyCode: aws.String("550"),
				StatusCode: aws.String("5.1.1"), Message: aws.String("Mailbox does not exist")}},
		}},
	}
	// A rule created without a position goes first, so create them in reverse order.
	for _, i := range []int{1, 2, 0} {
		_, err = first.CreateReceiptRule(ctx, &sesv1.CreateReceiptRuleInput{RuleSetName: aws.String("inbound"), Rule: &rules[i]})
		must(t, err)
	}

	// Mail is refused until a rule set is active.
	if err := sendMail(t, e.smtp, "friend@elsewhere.test", []string{"inbox@example.test"}, "early", "too soon"); err == nil || !strings.Contains(err.Error(), "550") {
		t.Fatalf("mail before a rule set is active: %v", err)
	}
	_, err = first.SetActiveReceiptRuleSet(ctx, &sesv1.SetActiveReceiptRuleSetInput{RuleSetName: aws.String("inbound")})
	must(t, err)
	if err := sendMail(t, e.smtp, "friend@elsewhere.test", []string{"inbox@unverified.test"}, "stray", "no identity"); err == nil || !strings.Contains(err.Error(), "550") {
		t.Fatalf("mail for a domain without an identity: %v", err)
	}

	// The inbox rule matches, runs its four actions and the function stops the rule set.
	if err := sendMail(t, e.smtp, "friend@elsewhere.test", []string{"inbox@example.test"}, "hello", "message body"); err != nil {
		t.Fatal(err)
	}
	objects := stack.Get[*s3.Service](e.st, "s3")
	listed, err := s3Client.ListObjectsV2(ctx, &s3sdk.ListObjectsV2Input{Bucket: aws.String("mail")})
	must(t, err)
	if len(listed.Contents) != 1 || !strings.HasPrefix(aws.ToString(listed.Contents[0].Key), "inbox/") {
		t.Fatalf("objects after the first message: %+v", listed.Contents)
	}
	stored, err := objects.GetObject(ctx, account, region, "mail", aws.ToString(listed.Contents[0].Key), "")
	must(t, err)
	for _, want := range []string{"X-Local: seen\r\n", "Return-Path: <friend@elsewhere.test>", "Subject: hello", "message body"} {
		if !strings.Contains(string(stored), want) {
			t.Errorf("stored message misses %q:\n%s", want, stored)
		}
	}
	notifications := received()
	if len(notifications) != 1 {
		t.Fatalf("SNS notifications = %v", notifications)
	}
	var note struct {
		NotificationType string
		Content          string
		Receipt          struct {
			Recipients  []string
			SpamVerdict struct{ Status string }
			Action      struct{ Type, TopicArn string }
		}
		Mail struct {
			Source        string
			CommonHeaders struct{ Subject string }
		}
	}
	must(t, json.Unmarshal([]byte(notifications[0]), &note))
	if note.NotificationType != "Received" || note.Receipt.Action.Type != "SNS" || note.Receipt.SpamVerdict.Status != "PASS" ||
		len(note.Receipt.Recipients) != 1 || note.Receipt.Recipients[0] != "inbox@example.test" ||
		note.Mail.Source != "friend@elsewhere.test" || note.Mail.CommonHeaders.Subject != "hello" || !strings.Contains(note.Content, "message body") {
		t.Fatalf("SNS notification = %+v", note)
	}
	select {
	case event := <-events:
		record := event["Records"].([]any)[0].(map[string]any)
		receipt := record["ses"].(map[string]any)["receipt"].(map[string]any)
		if record["eventSource"] != "aws:ses" || receipt["action"].(map[string]any)["invocationType"] != "RequestResponse" {
			t.Fatalf("Lambda event = %+v", record)
		}
	default:
		t.Fatal("the function was not invoked")
	}

	// Another address skips the inbox rule, so the catch-all runs.
	if err := sendMail(t, e.smtp, "friend@elsewhere.test", []string{"other@example.test"}, "second", "catch-all"); err != nil {
		t.Fatal(err)
	}
	listed, err = s3Client.ListObjectsV2(ctx, &s3sdk.ListObjectsV2Input{Bucket: aws.String("mail"), Prefix: aws.String("all/")})
	must(t, err)
	if len(listed.Contents) != 1 {
		t.Fatalf("catch-all objects = %+v", listed.Contents)
	}

	// A bounce rule sends a bounce to the outbox and ends the rule set.
	if err := sendMail(t, e.smtp, "friend@elsewhere.test", []string{"nobody@example.test"}, "bounce me", "x"); err != nil {
		t.Fatal(err)
	}
	bounces := e.outbox(t, awslocal.MessageFilter{Kind: "bounce"})
	if len(bounces) != 1 || bounces[0].Destination != "friend@elsewhere.test" || bounces[0].Source != "postmaster@example.test" ||
		bounces[0].Body != "Mailbox does not exist" || bounces[0].Attributes["SmtpReplyCode"] != "550" {
		t.Fatalf("bounce outbox = %+v", bounces)
	}
	listed, err = s3Client.ListObjectsV2(ctx, &s3sdk.ListObjectsV2Input{Bucket: aws.String("mail"), Prefix: aws.String("all/")})
	must(t, err)
	if len(listed.Contents) != 1 {
		t.Fatalf("catch-all ran after the bounce: %+v", listed.Contents)
	}
}

type feedbackNote struct {
	NotificationType string
	Bounce           struct {
		BounceType, BounceSubType string
		BouncedRecipients         []struct{ EmailAddress string }
	}
	Complaint struct {
		ComplainedRecipients  []struct{ EmailAddress string }
		ComplaintFeedbackType string
	}
	Delivery struct{ Recipients []string }
	Mail     struct {
		Source  string
		Headers []struct{ Name string }
	}
}

func TestFeedbackNotificationsAndSandbox(t *testing.T) {
	e := startMail(t, true, containerstest.New())
	first, second := sesv1.NewFromConfig(e.cfg), sesv2.NewFromConfig(e.cfg)
	ctx := e.ctx
	bounceTopic, bounces := e.topicQueue(t, "bounces")
	complaintTopic, complaints := e.topicQueue(t, "complaints")
	deliveryTopic, deliveries := e.topicQueue(t, "deliveries")
	_, err := first.VerifyDomainIdentity(ctx, &sesv1.VerifyDomainIdentityInput{Domain: aws.String("example.test")})
	must(t, err)
	for _, address := range []string{"known@other.test", "suppressed@other.test"} {
		_, err := first.VerifyEmailIdentity(ctx, &sesv1.VerifyEmailIdentityInput{EmailAddress: aws.String(address)})
		must(t, err)
	}
	for kind, topic := range map[v1.NotificationType]string{v1.NotificationTypeBounce: bounceTopic, v1.NotificationTypeComplaint: complaintTopic, v1.NotificationTypeDelivery: deliveryTopic} {
		_, err := first.SetIdentityNotificationTopic(ctx, &sesv1.SetIdentityNotificationTopicInput{Identity: aws.String("example.test"), NotificationType: kind, SnsTopic: aws.String(topic)})
		must(t, err)
	}
	_, err = first.SetIdentityHeadersInNotificationsEnabled(ctx, &sesv1.SetIdentityHeadersInNotificationsEnabledInput{
		Identity: aws.String("example.test"), NotificationType: v1.NotificationTypeBounce, Enabled: true})
	must(t, err)
	attrs, err := first.GetIdentityNotificationAttributes(ctx, &sesv1.GetIdentityNotificationAttributesInput{Identities: []string{"example.test"}})
	must(t, err)
	if got := attrs.NotificationAttributes["example.test"]; aws.ToString(got.BounceTopic) != bounceTopic || !got.HeadersInBounceNotificationsEnabled || got.HeadersInComplaintNotificationsEnabled {
		t.Fatalf("notification attributes = %+v", got)
	}

	send := func(to ...string) error {
		t.Helper()
		e.clock.Advance(2 * time.Second) // a sandbox account sends one message a second
		_, err := first.SendEmail(ctx, &sesv1.SendEmailInput{Source: aws.String("sender@example.test"), Destination: &v1.Destination{ToAddresses: to},
			Message: &v1.Message{Subject: &v1.Content{Data: aws.String("Hi")}, Body: &v1.Body{Text: &v1.Content{Data: aws.String("Body")}}}})
		return err
	}
	var feedback feedbackNote
	read := func(read func() []string, want string) {
		t.Helper()
		got := read()
		if len(got) != 1 {
			t.Fatalf("%s notifications = %v", want, got)
		}
		feedback = feedbackNote{}
		must(t, json.Unmarshal([]byte(got[0]), &feedback))
		if feedback.NotificationType != want || feedback.Mail.Source != "sender@example.test" {
			t.Fatalf("%s notification = %s", want, got[0])
		}
	}

	// The sandbox refuses an unverified recipient, and lets the mailbox simulator through.
	err = send("stranger@nowhere.test")
	if err == nil || !strings.Contains(err.Error(), "MessageRejected") || !strings.Contains(err.Error(), "US-EAST-1: stranger@nowhere.test") {
		t.Fatalf("send to an unverified recipient: %v", err)
	}
	must(t, send("bounce@simulator.amazonses.com"))
	read(bounces, "Bounce")
	if feedback.Bounce.BounceType != "Permanent" || feedback.Bounce.BounceSubType != "General" ||
		len(feedback.Bounce.BouncedRecipients) != 1 || feedback.Bounce.BouncedRecipients[0].EmailAddress != "bounce@simulator.amazonses.com" || len(feedback.Mail.Headers) == 0 {
		t.Fatalf("bounce notification = %+v", feedback)
	}
	must(t, send("complaint@simulator.amazonses.com"))
	read(complaints, "Complaint")
	if feedback.Complaint.ComplaintFeedbackType != "abuse" || len(feedback.Complaint.ComplainedRecipients) != 1 || len(feedback.Mail.Headers) != 0 {
		t.Fatalf("complaint notification = %+v (headers are on only for bounces)", feedback)
	}
	must(t, send("success@simulator.amazonses.com", "known@other.test"))
	read(deliveries, "Delivery")
	if len(feedback.Delivery.Recipients) != 2 {
		t.Fatalf("delivery notification = %+v", feedback)
	}

	// An address on the suppression list bounces and is not sent to.
	_, err = second.PutSuppressedDestination(ctx, &sesv2.PutSuppressedDestinationInput{EmailAddress: aws.String("suppressed@other.test"), Reason: v2.SuppressionListReasonBounce})
	must(t, err)
	got, err := second.GetSuppressedDestination(ctx, &sesv2.GetSuppressedDestinationInput{EmailAddress: aws.String("suppressed@other.test")})
	must(t, err)
	if got.SuppressedDestination.Reason != v2.SuppressionListReasonBounce {
		t.Fatalf("suppressed destination = %+v", got.SuppressedDestination)
	}
	must(t, send("suppressed@other.test"))
	read(bounces, "Bounce")
	if feedback.Bounce.BounceSubType != "OnAccountSuppressionList" {
		t.Fatalf("suppression bounce = %+v", feedback)
	}
	if sent := e.outbox(t, awslocal.MessageFilter{To: "suppressed@other.test"}); len(sent) != 0 {
		t.Fatalf("a suppressed address reached the outbox: %+v", sent)
	}
	// With BOUNCE removed from the account's reasons, the address is sent to.
	_, err = second.PutAccountSuppressionAttributes(ctx, &sesv2.PutAccountSuppressionAttributesInput{SuppressedReasons: []v2.SuppressionListReason{v2.SuppressionListReasonComplaint}})
	must(t, err)
	must(t, send("suppressed@other.test"))
	if sent := e.outbox(t, awslocal.MessageFilter{To: "suppressed@other.test"}); len(sent) != 1 {
		t.Fatalf("outbox after changing suppression reasons: %+v", sent)
	}
	read(deliveries, "Delivery")
	_, err = second.DeleteSuppressedDestination(ctx, &sesv2.DeleteSuppressedDestinationInput{EmailAddress: aws.String("suppressed@other.test")})
	must(t, err)
	_, err = second.GetSuppressedDestination(ctx, &sesv2.GetSuppressedDestinationInput{EmailAddress: aws.String("suppressed@other.test")})
	if err == nil || !strings.Contains(err.Error(), "NotFoundException") {
		t.Fatalf("get a deleted suppressed destination: %v", err)
	}

	// A configuration set can pause sending.
	_, err = second.CreateConfigurationSet(ctx, &sesv2.CreateConfigurationSetInput{ConfigurationSetName: aws.String("paused"), SendingOptions: &v2.SendingOptions{SendingEnabled: false}})
	must(t, err)
	e.clock.Advance(2 * time.Second)
	_, err = second.SendEmail(ctx, &sesv2.SendEmailInput{FromEmailAddress: aws.String("sender@example.test"), ConfigurationSetName: aws.String("paused"),
		Destination: &v2.Destination{ToAddresses: []string{"known@other.test"}},
		Content:     &v2.EmailContent{Simple: &v2.Message{Subject: &v2.Content{Data: aws.String("s")}, Body: &v2.Body{Text: &v2.Content{Data: aws.String("b")}}}}})
	if err == nil || !strings.Contains(err.Error(), "SendingPausedException") {
		t.Fatalf("send through a paused configuration set: %v", err)
	}

	// The send rate and the daily quota are on the service clock.
	must(t, send("known@other.test"))
	_, err = first.SendEmail(ctx, &sesv1.SendEmailInput{Source: aws.String("sender@example.test"), Destination: &v1.Destination{ToAddresses: []string{"known@other.test"}},
		Message: &v1.Message{Subject: &v1.Content{Data: aws.String("Hi")}, Body: &v1.Body{Text: &v1.Content{Data: aws.String("Body")}}}})
	if err == nil || !strings.Contains(err.Error(), "Maximum sending rate exceeded") {
		t.Fatalf("second send in the same second: %v", err)
	}
	quota, err := first.GetSendQuota(ctx, &sesv1.GetSendQuotaInput{})
	must(t, err)
	if quota.Max24HourSend != 200 || quota.MaxSendRate != 1 {
		t.Fatalf("sandbox quota = %+v", quota)
	}

	// Production access lifts the sandbox.
	_, err = second.PutAccountDetails(ctx, &sesv2.PutAccountDetailsInput{MailType: v2.MailTypeTransactional, WebsiteURL: aws.String("https://example.test"),
		ProductionAccessEnabled: aws.Bool(true), UseCaseDescription: aws.String("tests")})
	must(t, err)
	must(t, send("stranger@nowhere.test"))
	details, err := second.GetAccount(ctx, &sesv2.GetAccountInput{})
	must(t, err)
	if !details.ProductionAccessEnabled || details.SendQuota.Max24HourSend != 50000 {
		t.Fatalf("account after production access = %+v", details)
	}
}
