package sns_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awssns "github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/sns/types"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

func (e *env) smsTo(t *testing.T, phone string) []awslocal.OutboxMessage {
	t.Helper()
	out, err := e.sns.Messages(context.Background(), "000000000000", "us-east-1", awslocal.MessageFilter{Kind: "sms", To: phone})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSMSSandbox(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	const phone = "+15555550100"
	publish := func() error {
		_, err := e.c.Publish(ctx, &awssns.PublishInput{PhoneNumber: aws.String(phone), Message: aws.String("hello")})
		return err
	}

	// Out of the sandbox, which is how a new service starts, any number works.
	status, err := e.c.GetSMSSandboxAccountStatus(ctx, &awssns.GetSMSSandboxAccountStatusInput{})
	if err != nil || status.IsInSandbox {
		t.Fatalf("status outside the sandbox = %+v, %v", status, err)
	}
	if err := publish(); err != nil || len(e.smsTo(t, phone)) != 1 {
		t.Fatalf("publish outside the sandbox: %v, %d messages", err, len(e.smsTo(t, phone)))
	}
	if _, err := e.c.CreateSMSSandboxPhoneNumber(ctx, &awssns.CreateSMSSandboxPhoneNumberInput{PhoneNumber: aws.String(phone)}); code(err) != "UserError" {
		t.Errorf("create outside the sandbox: %v", err)
	}

	e.sns.SetSandbox(true)
	e.sns.SetRandom(bytes.NewReader(bytes.Repeat([]byte{0x01, 0x23, 0x45}, 20)))
	status, err = e.c.GetSMSSandboxAccountStatus(ctx, &awssns.GetSMSSandboxAccountStatusInput{})
	if err != nil || !status.IsInSandbox {
		t.Fatalf("status in the sandbox = %+v, %v", status, err)
	}
	if code(publish()) != "InvalidParameter" || len(e.smsTo(t, phone)) != 1 {
		t.Fatalf("publish to an unverified number should fail, got %v", publish())
	}

	if _, err := e.c.CreateSMSSandboxPhoneNumber(ctx, &awssns.CreateSMSSandboxPhoneNumberInput{PhoneNumber: aws.String("5555550100")}); code(err) != "InvalidParameter" {
		t.Errorf("number without a plus sign: %v", err)
	}
	if _, err := e.c.CreateSMSSandboxPhoneNumber(ctx, &awssns.CreateSMSSandboxPhoneNumberInput{PhoneNumber: aws.String(phone)}); err != nil {
		t.Fatal(err)
	}
	messages := e.smsTo(t, phone)
	otp, ok := strings.CutPrefix(messages[0].Body, "Your Amazon SNS verification code is ")
	if len(messages) != 2 || !ok || len(otp) != 6 {
		t.Fatalf("one-time password message = %+v", messages)
	}
	list, err := e.c.ListSMSSandboxPhoneNumbers(ctx, &awssns.ListSMSSandboxPhoneNumbersInput{})
	if err != nil || len(list.PhoneNumbers) != 1 || list.PhoneNumbers[0].Status != types.SMSSandboxPhoneNumberVerificationStatusPending {
		t.Fatalf("pending list = %+v, %v", list, err)
	}
	if code(publish()) != "InvalidParameter" {
		t.Error("a pending number should not receive SMS")
	}

	if _, err := e.c.VerifySMSSandboxPhoneNumber(ctx, &awssns.VerifySMSSandboxPhoneNumberInput{PhoneNumber: aws.String(phone), OneTimePassword: aws.String("000000")}); code(err) != "VerificationException" {
		t.Errorf("wrong one-time password: %v", err)
	}
	if _, err := e.c.VerifySMSSandboxPhoneNumber(ctx, &awssns.VerifySMSSandboxPhoneNumberInput{PhoneNumber: aws.String("+15555550199"), OneTimePassword: aws.String(otp)}); code(err) != "ResourceNotFound" {
		t.Errorf("verify an unknown number: %v", err)
	}
	if _, err := e.c.VerifySMSSandboxPhoneNumber(ctx, &awssns.VerifySMSSandboxPhoneNumberInput{PhoneNumber: aws.String(phone), OneTimePassword: aws.String(otp)}); err != nil {
		t.Fatal(err)
	}
	list, err = e.c.ListSMSSandboxPhoneNumbers(ctx, &awssns.ListSMSSandboxPhoneNumbersInput{})
	if err != nil || list.PhoneNumbers[0].Status != types.SMSSandboxPhoneNumberVerificationStatusVerified {
		t.Fatalf("verified list = %+v, %v", list, err)
	}
	if err := publish(); err != nil {
		t.Fatalf("publish to a verified number: %v", err)
	}
	if got := e.smsTo(t, phone); len(got) != 3 || got[0].Body != "hello" {
		t.Fatalf("messages after verifying = %+v", got)
	}

	// A subscription to a topic is held to the same rule: delivery to an unverified number is dropped.
	topic := e.topic(t, "alerts", nil)
	const other = "+15555550101"
	e.subscribe(t, topic, "sms", other, nil)
	if _, err := e.c.Publish(ctx, &awssns.PublishInput{TopicArn: &topic, Message: aws.String("topic message")}); err != nil {
		t.Fatal(err)
	}
	if got := e.smsTo(t, other); len(got) != 0 {
		t.Errorf("topic delivery to an unverified number reached the outbox: %+v", got)
	}

	if _, err := e.c.DeleteSMSSandboxPhoneNumber(ctx, &awssns.DeleteSMSSandboxPhoneNumberInput{PhoneNumber: aws.String(phone)}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.DeleteSMSSandboxPhoneNumber(ctx, &awssns.DeleteSMSSandboxPhoneNumberInput{PhoneNumber: aws.String(phone)}); code(err) != "ResourceNotFound" {
		t.Errorf("delete twice: %v", err)
	}
	if code(publish()) != "InvalidParameter" {
		t.Error("a deleted number should not receive SMS")
	}
}

func TestSMSSpendLimit(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	set := func(attrs map[string]string) error {
		_, err := e.c.SetSMSAttributes(ctx, &awssns.SetSMSAttributesInput{Attributes: attrs})
		return err
	}
	for _, attrs := range []map[string]string{
		{"DefaultSMSType": "Express"}, {"MonthlySpendLimit": "-1"}, {"DeliveryStatusSuccessSamplingRate": "101"},
	} {
		if code(set(attrs)) != "InvalidParameter" {
			t.Errorf("SetSMSAttributes(%v) was accepted", attrs)
		}
	}
	if err := set(map[string]string{"DefaultSMSType": "Transactional", "MonthlySpendLimit": "0.02"}); err != nil {
		t.Fatal(err)
	}
	send := func(phone string) {
		t.Helper()
		if _, err := e.c.Publish(ctx, &awssns.PublishInput{PhoneNumber: aws.String(phone), Message: aws.String("hi")}); err != nil {
			t.Fatal(err)
		}
	}
	const phone = "+15555550100"
	for range 3 {
		send(phone)
	}
	if got := len(e.smsTo(t, phone)); got != 2 {
		t.Fatalf("messages under a 0.02 limit at 0.01 each = %d, want 2", got)
	}
	// The spend counts calendar months on the service clock.
	e.clock.Advance(31 * 24 * time.Hour)
	send(phone)
	if got := len(e.smsTo(t, phone)); got != 3 {
		t.Fatalf("messages after the month changed = %d, want 3", got)
	}
}
