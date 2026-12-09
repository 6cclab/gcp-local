package cognito

import (
	"context"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

// A Purpose is why Cognito sends a message. It names the CustomMessage
// trigger's source and picks the default text.
const (
	purposeSignUp          = "SignUp"
	purposeResend          = "ResendCode"
	purposeForgotPassword  = "ForgotPassword"
	purposeUpdateAttribute = "UpdateUserAttribute"
	purposeVerifyAttribute = "VerifyUserAttribute"
	purposeAdminCreate     = "AdminCreateUser"
	purposeAuthentication  = "Authentication"
)

type codeDeliveryDetails struct {
	Destination    string `json:"Destination"`
	DeliveryMedium string `json:"DeliveryMedium"`
	AttributeName  string `json:"AttributeName"`
}

// recipient is where a message goes.
type recipient struct {
	medium string // "EMAIL" or "SMS"
	attr   string // "email" or "phone_number"
	to     string
}

func (r recipient) details() *codeDeliveryDetails {
	d := mask(r.to)
	return &codeDeliveryDetails{Destination: d, DeliveryMedium: r.medium, AttributeName: r.attr}
}

func recipientFor(attr, value string) recipient {
	if attr == "phone_number" {
		return recipient{"SMS", attr, value}
	}
	return recipient{"EMAIL", attr, value}
}

// mask hides most of an email address or phone number, as Cognito does in
// CodeDeliveryDetails: j***@e***.com, +*******1234.
func mask(to string) string {
	if at := strings.LastIndex(to, "@"); at > 0 {
		domain := to[at+1:]
		host, tld := domain, ""
		if dot := strings.Index(domain, "."); dot > 0 {
			host, tld = domain[:dot], domain[dot:]
		}
		return to[:1] + "***@" + host[:min(1, len(host))] + "***" + tld
	}
	if len(to) > 4 {
		return to[:1] + strings.Repeat("*", len(to)-5) + to[len(to)-4:]
	}
	return to
}

// pickRecipient chooses where to send a user a message: the attribute asked
// for, else the email address, else the phone number.
func pickRecipient(u *user, attr string) (recipient, bool) {
	if attr != "" {
		if v := u.Attrs[attr]; v != "" {
			return recipientFor(attr, v), true
		}
		return recipient{}, false
	}
	for _, a := range []string{"email", "phone_number"} {
		if v := u.Attrs[a]; v != "" {
			return recipientFor(a, v), true
		}
	}
	return recipient{}, false
}

// messageText is the subject and body Cognito sends when no template or
// trigger changes them.
func messageText(p *poolRecord, purpose string, to recipient) (subject, body string) {
	pool := &p.Pool
	switch purpose {
	case purposeAdminCreate:
		subject, body = "Your temporary password", "Your username is {username} and temporary password is {####}."
		if t := pool.AdminCreateUserConfig; t != nil && t.InviteMessageTemplate != nil {
			if to.medium == "EMAIL" {
				subject = firstOf(t.InviteMessageTemplate.EmailSubject, subject)
				body = firstOf(t.InviteMessageTemplate.EmailMessage, body)
			} else {
				body = firstOf(t.InviteMessageTemplate.SMSMessage, body)
			}
		}
	case purposeAuthentication:
		body = firstOf(pool.SmsAuthenticationMessage, "Your authentication code is {####}")
	default:
		subject, body = "Your verification code", "Your verification code is {####}"
		if to.medium == "EMAIL" {
			subject = firstOf(pool.VerificationMessageTemplate.EmailSubject, pool.EmailVerificationSubject, subject)
			body = firstOf(pool.VerificationMessageTemplate.EmailMessage, pool.EmailVerificationMessage, body)
		} else {
			body = firstOf(pool.VerificationMessageTemplate.SmsMessage, pool.SmsVerificationMessage, body)
		}
	}
	return subject, body
}

func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// send builds a message for a user, lets the CustomMessage trigger change it,
// and records it in the outbox. code replaces {####}, which is the temporary
// password for an admin-created user.
func (s *Service) send(ctx context.Context, sc scope, p *poolRecord, clientID string, u *user, to recipient, purpose, code string, meta map[string]string) error {
	subject, body := messageText(p, purpose, to)
	ev := s.event(p, clientID, "CustomMessage_"+purpose, u.Username, object{
		"userAttributes": userAttrs(u), "codeParameter": "{####}", "usernameParameter": "{username}",
		"clientMetadata": meta,
	})
	resp, called, err := s.trigger(ctx, p, "CustomMessage", ev)
	if err != nil {
		return err
	}
	if called {
		if to.medium == "EMAIL" {
			subject = firstOf(strOf(resp["emailSubject"]), subject)
			body = firstOf(strOf(resp["emailMessage"]), body)
		} else {
			body = firstOf(strOf(resp["smsMessage"]), body)
		}
	}
	replace := strings.NewReplacer("{####}", code, "{username}", u.Username)
	m := awslocal.OutboxMessage{
		Kind: strings.ToLower(to.medium), ID: s.uuid(), Time: s.now().UTC(), Source: p.Pool.Arn,
		Destination: to.to, Body: replace.Replace(body),
		Attributes: map[string]string{"Code": code, "Purpose": purpose, "UserPoolId": p.Pool.Id, "Username": u.Username},
	}
	if to.medium == "EMAIL" {
		m.Subject = replace.Replace(subject)
	}
	return s.Record(ctx, sc.db, p.region(), m)
}
