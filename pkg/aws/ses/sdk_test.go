package ses_test

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	sesv1 "github.com/aws/aws-sdk-go-v2/service/ses"
	v1 "github.com/aws/aws-sdk-go-v2/service/ses/types"
	sesv2 "github.com/aws/aws-sdk-go-v2/service/sesv2"
	v2 "github.com/aws/aws-sdk-go-v2/service/sesv2/types"
)

func TestSESSDKClients(t *testing.T) {
	cfg, edge := start(t)
	first, second := sesv1.NewFromConfig(cfg), sesv2.NewFromConfig(cfg)
	ctx := t.Context()
	from, to := aws.String("sender@example.test"), aws.String("recipient@other.test")
	_, err := first.VerifyEmailIdentity(ctx, &sesv1.VerifyEmailIdentityInput{EmailAddress: from})
	must(t, err)
	identity, err := second.GetEmailIdentity(ctx, &sesv2.GetEmailIdentityInput{EmailIdentity: from})
	must(t, err)
	if !identity.VerifiedForSendingStatus {
		t.Fatal("SES v2 could not see the identity verified by SES v1")
	}
	raw := []byte("From: sender@example.test\r\nTo: recipient@other.test\r\nSubject: Raw\r\n\r\nRaw body")
	template := aws.String("sdk-template")
	_, err = second.CreateEmailTemplate(ctx, &sesv2.CreateEmailTemplateInput{
		TemplateName:    template,
		TemplateContent: &v2.EmailTemplateContent{Subject: aws.String("Template"), Text: aws.String("Hello {{name}}")},
	})
	must(t, err)
	v1Destination := &v1.Destination{ToAddresses: []string{*to}}
	v2Destination := &v2.Destination{ToAddresses: []string{*to}}
	send, err := first.SendEmail(ctx, &sesv1.SendEmailInput{
		Source: from, Destination: v1Destination,
		Message: &v1.Message{Subject: &v1.Content{Data: aws.String("Simple")}, Body: &v1.Body{Text: &v1.Content{Data: aws.String("v1 simple")}}},
	})
	must(t, err)
	raw1, err := first.SendRawEmail(ctx, &sesv1.SendRawEmailInput{RawMessage: &v1.RawMessage{Data: raw}})
	must(t, err)
	templated, err := first.SendTemplatedEmail(ctx, &sesv1.SendTemplatedEmailInput{
		Source: from, Destination: v1Destination, Template: template, TemplateData: aws.String(`{"name":"v1"}`),
	})
	must(t, err)
	bulk, err := first.SendBulkTemplatedEmail(ctx, &sesv1.SendBulkTemplatedEmailInput{
		Source: from, Template: template, DefaultTemplateData: aws.String(`{"name":"bulk"}`),
		Destinations: []v1.BulkEmailDestination{{Destination: v1Destination}},
	})
	must(t, err)
	if len(bulk.Status) != 1 || bulk.Status[0].Status != v1.BulkEmailStatusSuccess {
		t.Fatalf("bulk status: %+v", bulk.Status)
	}
	simple2, err := second.SendEmail(ctx, &sesv2.SendEmailInput{
		FromEmailAddress: from, Destination: v2Destination,
		Content: &v2.EmailContent{Simple: &v2.Message{
			Subject: &v2.Content{Data: aws.String("Simple")}, Body: &v2.Body{Text: &v2.Content{Data: aws.String("v2 simple")}},
		}},
	})
	must(t, err)
	raw2, err := second.SendEmail(ctx, &sesv2.SendEmailInput{
		FromEmailAddress: from, Content: &v2.EmailContent{Raw: &v2.RawMessage{Data: raw}},
	})
	must(t, err)
	template2, err := second.SendEmail(ctx, &sesv2.SendEmailInput{
		FromEmailAddress: from, Destination: v2Destination,
		Content: &v2.EmailContent{Template: &v2.Template{TemplateName: template, TemplateData: aws.String(`{"name":"v2"}`)}},
	})
	must(t, err)

	expected := map[string]string{
		aws.ToString(send.MessageId): "v1 simple", aws.ToString(raw1.MessageId): "Raw body",
		aws.ToString(templated.MessageId): "Hello v1", aws.ToString(bulk.Status[0].MessageId): "Hello bulk",
		aws.ToString(simple2.MessageId): "v2 simple", aws.ToString(raw2.MessageId): "Raw body",
		aws.ToString(template2.MessageId): "Hello v2",
	}
	deliveries := outbox(t, edge, "?service=ses&kind=email")
	if len(expected) != 7 || len(deliveries) != len(expected) {
		t.Fatalf("message IDs = %v, deliveries = %+v", expected, deliveries)
	}
	for _, message := range deliveries {
		if message.ID == "" || message.Body != expected[message.ID] || message.Destination != *to {
			t.Fatalf("unexpected delivery: %+v", message)
		}
	}
}
