package ses

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// simulatorDomain is where SES's mailbox simulator addresses live. Mail to
// them never leaves SES: each one produces a fixed outcome.
const simulatorDomain = "simulator.amazonses.com"

// Daily quota and send rate. A new account in the sandbox has the first pair;
// one with production access has the second. Real accounts' limits grow with
// use, which isn't emulated.
const (
	sandboxDailyQuota    = 200
	sandboxSendRate      = 1
	productionDailyQuota = 50000
	productionSendRate   = 14
)

// outcome is what happens to one recipient of a message.
type outcome struct {
	Recipient string
	// Kind is Delivery, Bounce or Complaint.
	Kind string
	// SubType is a bounce's subtype: General, or OnAccountSuppressionList.
	SubType string
}

// classify decides what happens to a recipient. The mailbox simulator's
// addresses (bounce@, complaint@, success@, ooto@, suppressionlist@) give the
// outcome their name says; a suppressed address bounces; everything else is
// delivered.
func classify(recipient string, suppressed bool) outcome {
	address := recipient
	if parsed, err := mail.ParseAddress(recipient); err == nil {
		address = parsed.Address
	}
	out := outcome{Recipient: recipient, Kind: "Delivery"}
	local, domain, _ := strings.Cut(strings.ToLower(address), "@")
	if domain == simulatorDomain {
		local, _, _ = strings.Cut(local, "+")
		switch local {
		case "bounce":
			return outcome{recipient, "Bounce", "General"}
		case "complaint":
			return outcome{recipient, "Complaint", ""}
		case "suppressionlist":
			return outcome{recipient, "Bounce", "OnAccountSuppressionList"}
		}
		return out
	}
	if suppressed {
		return outcome{recipient, "Bounce", "OnAccountSuppressionList"}
	}
	return out
}

// accountSettings is what an account has set that changes how it sends.
type accountSettings struct {
	production bool
	// reasons are the suppression list reasons that block a send.
	reasons []string
}

func (s *Service) accountSettings(d dataStore) (accountSettings, error) {
	a := accountSettings{production: !s.sandbox, reasons: []string{"BOUNCE", "COMPLAINT"}}
	details := document{}
	if err := d.get("account", "details", &details); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return a, err
	}
	if production, ok := details["ProductionAccessEnabled"].(bool); ok {
		a.production = production
	}
	var suppression struct{ SuppressedReasons []string }
	err := d.get("account", "suppression", &suppression)
	if err == nil {
		a.reasons = suppression.SuppressedReasons
	} else if !errors.Is(err, sql.ErrNoRows) {
		return a, err
	}
	return a, nil
}

// sendLimits is the daily quota and the send rate, in messages per second.
func (s *Service) sendLimits(production bool) (daily, rate float64) {
	if s.sandbox && production {
		return productionDailyQuota, productionSendRate
	}
	return sandboxDailyQuota, sandboxSendRate
}

func (c configuration) option(group, key string) (any, bool) {
	value, ok := object(c.Options[group])[key]
	return value, ok
}

// sendingPaused reports whether the configuration set stops sending: the
// SESv2 SendingOptions or SES v1's ReputationOptions turn it off.
func (c configuration) sendingPaused() bool {
	for _, group := range []string{"SendingOptions", "ReputationOptions"} {
		if enabled, ok := c.option(group, "SendingEnabled"); ok && enabled == false {
			return true
		}
	}
	return false
}

// suppressedReasons are the reasons that block a send: the configuration
// set's, when it sets any, and the account's otherwise.
func (c configuration) suppressedReasons(account accountSettings) []string {
	value, ok := c.option("SuppressionOptions", "SuppressedReasons")
	if !ok {
		return account.reasons
	}
	var reasons []string
	if convert(value, &reasons) != nil {
		return account.reasons
	}
	return reasons
}

func isSuppressed(d dataStore, address string, reasons []string) (bool, error) {
	var entry suppressedDestination
	err := d.get("suppressed destination", strings.ToLower(address), &entry)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && slices.Contains(reasons, entry.Reason), err
}

// checkSandbox rejects a send to an address that isn't a verified identity
// while the account is in the sandbox. The mailbox simulator is always allowed.
func (s *Service) checkSandbox(d dataStore, account accountSettings, to []string) error {
	if !s.sandbox || account.production {
		return nil
	}
	var failed []string
	for _, recipient := range to {
		parsed, err := mail.ParseAddress(recipient)
		if err != nil {
			return protocol.Invalid("Invalid email address: %s", recipient)
		}
		if _, domain, _ := strings.Cut(strings.ToLower(parsed.Address), "@"); domain == simulatorDomain {
			continue
		}
		if _, err := verifiedIdentity(d, recipient); err != nil {
			var api *protocol.Error
			if !errors.As(err, &api) || api.Code != "MessageRejected" {
				return err
			}
			failed = append(failed, parsed.Address)
		}
	}
	if len(failed) > 0 {
		return protocol.Errorf(400, "MessageRejected",
			"Email address is not verified. The following identities failed the check in region %s: %s",
			strings.ToUpper(d.caller.Region), strings.Join(failed, ", "))
	}
	return nil
}

// checkQuota applies the daily quota and the send rate on the service clock.
// SES does this to every account; here it is part of the sandbox setting,
// because existing users send without limits.
func (s *Service) checkQuota(d dataStore, account accountSettings, recipients int, rest bool) error {
	if !s.sandbox {
		return nil
	}
	code := "Throttling"
	if rest {
		code = "TooManyRequestsException"
	}
	daily, rate := s.sendLimits(account.production)
	sent, err := s.sentLast24(d)
	if err != nil {
		return err
	}
	if float64(sent)+float64(recipients) > daily {
		return protocol.Errorf(400, code, "Daily message quota exceeded")
	}
	var lastSecond int64
	err = d.tx.QueryRowContext(d.ctx, `SELECT COUNT(*) FROM ses_outbox WHERE region = ? AND kind = 'email' AND time > ?`,
		d.caller.Region, s.now().Add(-time.Second).UnixNano()).Scan(&lastSecond)
	if err != nil {
		return err
	}
	if float64(lastSecond) >= rate {
		return protocol.Errorf(400, code, "Maximum sending rate exceeded.")
	}
	return nil
}

func mailDocument(d dataStore, m outgoing, id string, now time.Time, headers bool) (document, string, error) {
	sender, err := mail.ParseAddress(m.source)
	if err != nil {
		return nil, "", err
	}
	arn := awslocal.MakeARN("ses", d.caller.Region, d.caller.Account, "identity/"+sender.Address)
	doc := document{"timestamp": now.Format(time.RFC3339Nano), "source": m.source, "sourceArn": arn,
		"sendingAccountId": d.caller.Account, "messageId": id, "destination": m.to}
	if headers {
		doc["headersTruncated"] = false
		doc["headers"] = []document{{"name": "From", "value": m.source}, {"name": "To", "value": strings.Join(m.to, ", ")}, {"name": "Subject", "value": m.subject}}
		doc["commonHeaders"] = document{"from": []string{m.source}, "to": m.to, "subject": m.subject, "messageId": id}
	}
	return doc, arn, nil
}

type sendEvent struct {
	kind       string
	recipients []string
	detail     document
}

// sendEvents describes what happened to a message: it was sent, then each
// group of recipients was delivered, bounced or complained.
func sendEvents(outcomes []outcome, stamp string, feedbackID func() string) []sendEvent {
	events := []sendEvent{{kind: "Send", detail: document{}}}
	var delivered, complained []string
	var bounces []sendEvent
	for _, o := range outcomes {
		switch o.Kind {
		case "Delivery":
			delivered = append(delivered, o.Recipient)
		case "Complaint":
			complained = append(complained, o.Recipient)
		case "Bounce":
			i := slices.IndexFunc(bounces, func(e sendEvent) bool { return e.detail["bounceSubType"] == o.SubType })
			if i < 0 {
				bounces = append(bounces, sendEvent{kind: "Bounce", detail: document{"bounceType": "Permanent", "bounceSubType": o.SubType,
					"bouncedRecipients": []document{}, "timestamp": stamp, "feedbackId": feedbackID(), "reportingMTA": "dsn; aws-local"}})
				i = len(bounces) - 1
			}
			diagnostic, status := "smtp; 550 5.1.1 user unknown", "5.1.1"
			if o.SubType == "OnAccountSuppressionList" {
				diagnostic = "Amazon SES did not send the message to this address because it is on the suppression list for your account."
			}
			bounces[i].recipients = append(bounces[i].recipients, o.Recipient)
			bounces[i].detail["bouncedRecipients"] = append(bounces[i].detail["bouncedRecipients"].([]document),
				document{"emailAddress": o.Recipient, "action": "failed", "status": status, "diagnosticCode": diagnostic})
		}
	}
	if len(delivered) > 0 {
		events = append(events, sendEvent{kind: "Delivery", recipients: delivered, detail: document{"timestamp": stamp, "processingTimeMillis": 0,
			"recipients": delivered, "smtpResponse": "250 OK", "reportingMTA": "dsn; aws-local"}})
	}
	events = append(events, bounces...)
	if len(complained) > 0 {
		recipients := make([]document, len(complained))
		for i, address := range complained {
			recipients[i] = document{"emailAddress": address}
		}
		events = append(events, sendEvent{kind: "Complaint", recipients: complained, detail: document{"complainedRecipients": recipients,
			"timestamp": stamp, "feedbackId": feedbackID(), "complaintFeedbackType": "abuse", "arrivalDate": stamp,
			"userAgent": "Amazon SES Mailbox Simulator"}})
	}
	return events
}

func (s *Service) enqueue(d dataStore, arn, source string, payload any, now time.Time) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = d.tx.ExecContext(d.ctx, `INSERT INTO ses_events(arn,body,source,due) VALUES (?,?,?,?)`, arn, body, source, now.UnixMilli())
	return err
}

// publishEvents sends what happened to a message to the configuration set's
// event destinations and the sender identity's notification topics.
func (s *Service) publishEvents(d dataStore, cfg configuration, sender identity, m outgoing, id string, now time.Time, outcomes []outcome) error {
	tags := map[string][]string{}
	for _, t := range m.tags {
		tags[t.Name] = []string{t.Value}
	}
	if cfg.Name != "" {
		tags["ses:configuration-set"] = []string{cfg.Name}
	}
	full, source, err := mailDocument(d, m, id, now, true)
	if err != nil {
		return err
	}
	full["tags"] = tags
	lean, _, _ := mailDocument(d, m, id, now, false)
	feedback := 0
	events := sendEvents(outcomes, now.Format(time.RFC3339Nano), func() string {
		feedback++
		return fmt.Sprintf("%s-%04d", id, feedback)
	})
	notify := sender.Notification
	for _, e := range events {
		detail := document{"eventType": e.kind, "mail": full, strings.ToLower(e.kind): e.detail}
		detailType := map[string]string{"Send": "Email Sent", "Delivery": "Email Delivered", "Bounce": "Email Bounced", "Complaint": "Email Complaint Received"}[e.kind]
		for _, dest := range cfg.Destinations {
			if !truthy(dest.Options["Enabled"]) || !dest.matches(e.kind) {
				continue
			}
			for _, target := range []struct{ key, field string }{
				{"SnsDestination", "TopicArn"}, {"KinesisFirehoseDestination", "DeliveryStreamArn"}, {"EventBridgeDestination", "EventBusArn"},
			} {
				arn := stringField(object(dest.Options[target.key]), target.field)
				if arn == "" {
					continue
				}
				var payload any = detail
				if target.key == "EventBridgeDestination" {
					payload = document{"source": "aws.ses", "detail-type": detailType, "detail": detail,
						"account": d.caller.Account, "region": d.caller.Region, "time": now.Format(time.RFC3339Nano), "resources": []string{source}}
				}
				if err := s.enqueue(d, arn, source, payload, now); err != nil {
					return err
				}
			}
		}
		topic, headers := "", false
		switch e.kind {
		case "Bounce":
			topic, headers = notify.BounceTopic, notify.HeadersInBounceNotificationsEnabled
		case "Complaint":
			topic, headers = notify.ComplaintTopic, notify.HeadersInComplaintNotificationsEnabled
		case "Delivery":
			topic, headers = notify.DeliveryTopic, notify.HeadersInDeliveryNotificationsEnabled
		default:
			continue
		}
		if topic != "" {
			mailDoc := lean
			if headers {
				mailDoc = full
			}
			note := document{"notificationType": e.kind, "mail": mailDoc, strings.ToLower(e.kind): e.detail}
			if err := s.enqueue(d, topic, source, note, now); err != nil {
				return err
			}
		} else if e.kind != "Delivery" && notify.ForwardingEnabled {
			// Without a topic, AWS emails bounces and complaints to the sender.
			subject := "Delivery Status Notification (Failure)"
			if e.kind == "Complaint" {
				subject = "Complaint Notification"
			}
			body, _ := json.MarshalIndent(e.detail, "", "  ")
			err := s.Record(d.ctx, d.tx, d.caller.Region, awslocal.OutboxMessage{Kind: "feedback", ID: id, Time: now,
				Source: "mailer-daemon@amazonses.com", Destination: m.source, Subject: subject, Body: string(body),
				Attributes: map[string]string{"NotificationType": e.kind}})
			if err != nil {
				return err
			}
		}
	}
	return nil
}
