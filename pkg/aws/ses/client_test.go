package ses_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/console"
	"github.com/6cclab/stackyard/pkg/aws/stack"
)

const edgeURL = "http://localhost:4566"
const messagesPath = "/_aws-local/api/v1/accounts/000000000000/regions/us-east-1/messages"

type edgeClient struct{ handler http.Handler }

func (c edgeClient) Do(r *http.Request) (*http.Response, error) {
	req := r.Clone(r.Context())
	if req.Host == "" {
		req.Host = req.URL.Host
	}
	req.URL.Scheme, req.URL.Host = "", ""
	if req.Body == nil {
		// A server always gives its handler a body.
		req.Body = http.NoBody
	}
	w := httptest.NewRecorder()
	c.handler.ServeHTTP(w, req)
	return w.Result(), nil
}

func start(t *testing.T) (aws.Config, edgeClient) {
	t.Helper()
	cfg := &awslocal.Config{StateDir: t.TempDir(), DefaultRegion: "us-east-1"}
	st, err := stack.Open(cfg, stack.Options{Now: func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	st.SetEndpoint(edgeURL)
	c := &console.Console{Tables: st.Tables, Outboxes: st.Outboxes(), DefaultRegion: cfg.DefaultRegion, StateDir: cfg.StateDir, URL: st.Endpoint}
	st.Edge.Console(c.Handler())
	client := edgeClient{st.Edge}
	return aws.Config{Region: cfg.DefaultRegion, Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
		BaseEndpoint: aws.String(edgeURL), HTTPClient: client}, client
}

func request(t *testing.T, c edgeClient, method, path, contentType, body, service string, want int) []byte {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), method, edgeURL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if service != "" {
		r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20260102/us-east-1/"+service+"/aws4_request")
	}
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	resp, err := c.Do(r)
	must(t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	must(t, err)
	if resp.StatusCode != want {
		t.Fatalf("%s %s: got HTTP %d, want %d: %s", method, path, resp.StatusCode, want, data)
	}
	return data
}

func query(t *testing.T, c edgeClient, op string, fields map[string]string, want int) string {
	t.Helper()
	p := url.Values{"Action": {op}, "Version": {"2010-12-01"}}
	for k, v := range fields {
		p.Set(k, v)
	}
	return string(request(t, c, "POST", "/", "application/x-www-form-urlencoded", p.Encode(), "ses", want))
}

func rest(t *testing.T, c edgeClient, method, path, body string, want int) string {
	t.Helper()
	return string(request(t, c, method, "/v2/email/"+path, "application/json", body, "ses", want))
}

func outbox(t *testing.T, c edgeClient, query string) []awslocal.OutboxMessage {
	t.Helper()
	var messages []awslocal.OutboxMessage
	must(t, json.Unmarshal(request(t, c, "GET", messagesPath+query, "", "", "", 200), &messages))
	return messages
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestSESProtocolsAndOutbox(t *testing.T) {
	_, c := start(t)
	send := map[string]string{"Source": "Sender <sender@example.test>", "Destination.ToAddresses.member.1": "recipient@other.test",
		"Message.Subject.Data": "Subject", "Message.Body.Text.Data": "Query text"}
	rejected := query(t, c, "SendEmail", send, 400)
	if !strings.Contains(rejected, "MessageRejected") || !strings.Contains(rejected, "region US-EAST-1: sender@example.test") {
		t.Fatal(rejected)
	}
	query(t, c, "VerifyDomainIdentity", map[string]string{"Domain": "example.test"}, 200)
	query(t, c, "SendEmail", send, 200)
	raw := "From: sender@example.test\r\nTo: raw@other.test\r\nSubject: Raw\r\n\r\nRaw text"
	query(t, c, "SendRawEmail", map[string]string{"RawMessage.Data": base64.StdEncoding.EncodeToString([]byte(raw))}, 200)
	rest(t, c, "POST", "templates", `{"TemplateName":"hello","TemplateContent":{"Subject":"Welcome","Text":"Hello {{user.name}}"}}`, 200)
	query(t, c, "SendTemplatedEmail", map[string]string{"Source": "sender@example.test", "Destination.ToAddresses.member.1": "template@other.test",
		"Template": "hello", "TemplateData": `{"user":{"name":"Query"}}`}, 200)
	query(t, c, "SendBulkTemplatedEmail", map[string]string{"Source": "sender@example.test", "Destinations.member.1.Destination.ToAddresses.member.1": "bulk@other.test",
		"Template": "hello", "DefaultTemplateData": `{"user":{"name":"Bulk"}}`}, 200)
	rest(t, c, "POST", "identities", `{"EmailIdentity":"v2@example.net"}`, 200)
	rest(t, c, "POST", "outbound-emails", `{"FromEmailAddress":"v2@example.net","Destination":{"ToAddresses":["simple@other.test"]},"Content":{"Simple":{"Subject":{"Data":"Simple"},"Body":{"Text":{"Data":"REST text"}}}}}`, 200)
	rest(t, c, "POST", "outbound-emails", fmt.Sprintf(`{"FromEmailAddress":"v2@example.net","Content":{"Raw":{"Data":%q}}}`, base64.StdEncoding.EncodeToString([]byte(raw))), 200)
	rest(t, c, "POST", "outbound-emails", `{"FromEmailAddress":"v2@example.net","Destination":{"ToAddresses":["rest@other.test"]},"Content":{"Template":{"TemplateName":"hello","TemplateData":"{\"user\":{\"name\":\"REST\"}}"}}}`, 200)

	got := outbox(t, c, "?service=ses&kind=email")
	if len(got) != 7 || got[0].Body != "Hello REST" || got[1].Body != "Raw text" || string(got[1].Raw) != raw ||
		got[2].Body != "REST text" || got[3].Body != "Hello Bulk" || got[4].Body != "Hello Query" || got[6].Body != "Query text" {
		t.Fatalf("outbox: %+v", got)
	}
	quota := query(t, c, "GetSendQuota", nil, 200)
	if !strings.Contains(quota, "<SentLast24Hours>7</SentLast24Hours>") {
		t.Fatal(quota)
	}
	if got := outbox(t, c, "?to=rest%40other.test"); len(got) != 1 {
		t.Fatalf("filtered: %+v", got)
	}
	request(t, c, "DELETE", messagesPath, "", "", "", 204)
	if got := outbox(t, c, ""); len(got) != 0 {
		t.Fatalf("after clearing: %+v", got)
	}
}

func TestConfigurationSetDelivery(t *testing.T) {
	cfg, c := start(t)
	ctx := context.Background()
	snsClient, sqsClient := sns.NewFromConfig(cfg), sqs.NewFromConfig(cfg)
	topic, err := snsClient.CreateTopic(ctx, &sns.CreateTopicInput{Name: aws.String("mail-events")})
	must(t, err)
	queue, err := sqsClient.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("mail-events")})
	must(t, err)
	attrs, err := sqsClient.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{QueueUrl: queue.QueueUrl, AttributeNames: []sqstypes.QueueAttributeName{sqstypes.QueueAttributeNameQueueArn}})
	must(t, err)
	_, err = snsClient.Subscribe(ctx, &sns.SubscribeInput{TopicArn: topic.TopicArn, Protocol: aws.String("sqs"),
		Endpoint: aws.String(attrs.Attributes["QueueArn"]), Attributes: map[string]string{"RawMessageDelivery": "true"}})
	must(t, err)
	query(t, c, "VerifyDomainIdentity", map[string]string{"Domain": "example.test"}, 200)
	query(t, c, "CreateConfigurationSet", map[string]string{"ConfigurationSet.Name": "events"}, 200)
	query(t, c, "CreateConfigurationSetEventDestination", map[string]string{"ConfigurationSetName": "events", "EventDestination.Name": "sns",
		"EventDestination.Enabled": "true", "EventDestination.MatchingEventTypes.member.1": "send", "EventDestination.MatchingEventTypes.member.2": "delivery",
		"EventDestination.SNSDestination.TopicARN": aws.ToString(topic.TopicArn)}, 200)
	rest(t, c, "POST", "outbound-emails", `{"FromEmailAddress":"sender@example.test","Destination":{"ToAddresses":["recipient@other.test"]},"ConfigurationSetName":"events","Content":{"Simple":{"Subject":{"Data":"Subject"},"Body":{"Text":{"Data":"Body"}}}}}`, 200)
	received, err := sqsClient.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: queue.QueueUrl, MaxNumberOfMessages: 2})
	must(t, err)
	if len(received.Messages) != 2 {
		t.Fatalf("received: %+v", received.Messages)
	}
	kinds := map[string]bool{}
	for _, message := range received.Messages {
		var event struct {
			EventType string
			Mail      struct {
				MessageID, Source string
				Destination       []string
			}
		}
		must(t, json.Unmarshal([]byte(aws.ToString(message.Body)), &event))
		if event.Mail.MessageID == "" || event.Mail.Source != "sender@example.test" || len(event.Mail.Destination) != 1 {
			t.Fatalf("event: %+v", event)
		}
		kinds[event.EventType] = true
	}
	if !kinds["Send"] || !kinds["Delivery"] {
		t.Fatalf("event types: %v", kinds)
	}
}

func TestSNSOutboxDeliveries(t *testing.T) {
	cfg, c := start(t)
	client := sns.NewFromConfig(cfg)
	ctx := t.Context()
	topic, err := client.CreateTopic(ctx, &sns.CreateTopicInput{Name: aws.String("notifications")})
	must(t, err)
	phone := aws.String("+12025550100")
	for _, proto := range []string{"email", "email-json"} {
		addr := proto + "@example.test"
		pending, err := client.Subscribe(ctx, &sns.SubscribeInput{TopicArn: topic.TopicArn, Protocol: aws.String(proto), Endpoint: aws.String(addr)})
		must(t, err)
		if aws.ToString(pending.SubscriptionArn) != "pending confirmation" {
			t.Fatalf("%s subscription: %v", proto, pending)
		}
		got := outbox(t, c, "?service=sns&to="+url.QueryEscape(addr))
		if len(got) != 1 || got[0].Attributes["Type"] != "SubscriptionConfirmation" || got[0].Attributes["Token"] == "" {
			t.Fatalf("%s confirmation: %+v", proto, got)
		}
		_, err = client.Publish(ctx, &sns.PublishInput{TopicArn: topic.TopicArn, Message: aws.String("still pending")})
		must(t, err)
		if got := outbox(t, c, "?to="+url.QueryEscape(addr)); len(got) != 1 {
			t.Fatalf("pending email delivered: %+v", got)
		}
		path := strings.TrimPrefix(got[0].Attributes["SubscribeURL"], edgeURL)
		request(t, c, "GET", path, "", "", "", 200)
	}
	_, err = client.Subscribe(ctx, &sns.SubscribeInput{TopicArn: topic.TopicArn, Protocol: aws.String("sms"), Endpoint: phone})
	must(t, err)
	_, err = client.SetSMSAttributes(ctx, &sns.SetSMSAttributesInput{Attributes: map[string]string{"DefaultSMSType": "Transactional", "DefaultSenderID": "Example"}})
	must(t, err)
	smsAttrs, err := client.GetSMSAttributes(ctx, &sns.GetSMSAttributesInput{Attributes: []string{"DefaultSMSType"}})
	must(t, err)
	if len(smsAttrs.Attributes) != 1 || smsAttrs.Attributes["DefaultSMSType"] != "Transactional" {
		t.Fatalf("sms attributes: %+v", smsAttrs)
	}
	sandbox, err := client.GetSMSSandboxAccountStatus(ctx, &sns.GetSMSSandboxAccountStatusInput{})
	must(t, err)
	if sandbox.IsInSandbox {
		t.Fatal("SMS account is in the sandbox")
	}
	_, err = client.OptInPhoneNumber(ctx, &sns.OptInPhoneNumberInput{PhoneNumber: phone})
	must(t, err)
	opted, err := client.CheckIfPhoneNumberIsOptedOut(ctx, &sns.CheckIfPhoneNumberIsOptedOutInput{PhoneNumber: phone})
	must(t, err)
	if opted.IsOptedOut {
		t.Fatal("phone number is opted out")
	}
	_, err = client.Publish(ctx, &sns.PublishInput{PhoneNumber: phone, Message: aws.String("direct sms")})
	must(t, err)
	app, err := client.CreatePlatformApplication(ctx, &sns.CreatePlatformApplicationInput{
		Name: aws.String("mobile"), Platform: aws.String("GCM"), Attributes: map[string]string{"PlatformCredential": "local-only"}})
	must(t, err)
	apps, err := client.ListPlatformApplications(ctx, &sns.ListPlatformApplicationsInput{})
	must(t, err)
	if len(apps.PlatformApplications) != 1 || apps.PlatformApplications[0].Attributes["PlatformCredential"] != "local-only" {
		t.Fatalf("applications: %+v", apps.PlatformApplications)
	}
	endpoint, err := client.CreatePlatformEndpoint(ctx, &sns.CreatePlatformEndpointInput{PlatformApplicationArn: app.PlatformApplicationArn, Token: aws.String("device-token")})
	must(t, err)
	endpoints, err := client.ListEndpointsByPlatformApplication(ctx, &sns.ListEndpointsByPlatformApplicationInput{PlatformApplicationArn: app.PlatformApplicationArn})
	must(t, err)
	if len(endpoints.Endpoints) != 1 || endpoints.Endpoints[0].Attributes["Token"] != "device-token" {
		t.Fatalf("endpoints: %+v", endpoints.Endpoints)
	}
	_, err = client.Subscribe(ctx, &sns.SubscribeInput{TopicArn: topic.TopicArn, Protocol: aws.String("application"), Endpoint: endpoint.EndpointArn})
	must(t, err)
	_, err = client.Publish(ctx, &sns.PublishInput{TargetArn: endpoint.EndpointArn, MessageStructure: aws.String("json"),
		Message: aws.String(`{"default":"fallback","APNS":"apple"}`)})
	must(t, err)
	pub, err := client.Publish(ctx, &sns.PublishInput{TopicArn: topic.TopicArn, Subject: aws.String("Topic subject"), MessageStructure: aws.String("json"),
		Message: aws.String(`{"default":"generic","email":"plain email","email-json":"enveloped email","sms":"topic sms","GCM":"android"}`)})
	must(t, err)

	check := func(kind, to string, want ...string) {
		t.Helper()
		list := outbox(t, c, "?kind="+kind+"&to="+url.QueryEscape(to))
		if len(list) < len(want) {
			t.Fatalf("%s deliveries: %+v", kind, list)
		}
		for i, body := range want {
			if list[i].Body != body {
				t.Fatalf("%s delivery %d: got %q, want %q", kind, i, list[i].Body, body)
			}
		}
	}
	check("email", "email@example.test", "plain email")
	check("sms", aws.ToString(phone), "topic sms", "direct sms")
	check("push", aws.ToString(endpoint.EndpointArn), "android", "fallback")
	emails := outbox(t, c, "?kind=email&to=email-json%40example.test")
	var envelope struct{ Type, Message, MessageId, Subject string }
	must(t, json.Unmarshal([]byte(emails[0].Body), &envelope))
	if envelope.Type != "Notification" || envelope.Message != "enveloped email" || envelope.MessageId != aws.ToString(pub.MessageId) || envelope.Subject != "Topic subject" {
		t.Fatalf("SNS notification: %+v", envelope)
	}
	_, err = client.SetEndpointAttributes(ctx, &sns.SetEndpointAttributesInput{EndpointArn: endpoint.EndpointArn, Attributes: map[string]string{"Enabled": "false"}})
	must(t, err)
	_, err = client.Publish(ctx, &sns.PublishInput{TargetArn: endpoint.EndpointArn, Message: aws.String("disabled")})
	if err == nil || !strings.Contains(err.Error(), "EndpointDisabled") {
		t.Fatalf("disabled endpoint returned %v", err)
	}
	request(t, c, "DELETE", messagesPath, "", "", "", 204)
	if got := outbox(t, c, "?service=sns"); len(got) != 0 {
		t.Fatalf("outbox after clearing: %+v", got)
	}
}

func TestOutboxScope(t *testing.T) {
	cfg, c := start(t)
	for _, scope := range []struct{ account, region string }{
		{"000000000000", "us-east-1"}, {"000000000000", "eu-west-1"}, {"123456789012", "us-east-1"},
	} {
		cfg.Region = scope.region
		cfg.Credentials = credentials.NewStaticCredentialsProvider(scope.account, "test", "")
		client := sns.NewFromConfig(cfg)
		_, err := client.Publish(t.Context(), &sns.PublishInput{PhoneNumber: aws.String("+12025550100"), Message: aws.String(scope.region)})
		must(t, err)
	}
	request(t, c, "DELETE", messagesPath, "", "", "", 204)
	if got := outbox(t, c, ""); len(got) != 0 {
		t.Fatalf("cleared scope: %+v", got)
	}
	for _, path := range []string{
		"/_aws-local/api/v1/accounts/000000000000/regions/eu-west-1/messages",
		"/_aws-local/api/v1/accounts/123456789012/regions/us-east-1/messages",
	} {
		var messages []awslocal.OutboxMessage
		must(t, json.Unmarshal(request(t, c, "GET", path, "", "", "", 200), &messages))
		if len(messages) != 1 {
			t.Fatalf("%s: %+v", path, messages)
		}
	}
}
