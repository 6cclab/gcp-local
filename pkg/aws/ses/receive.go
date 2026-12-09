package ses

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/mail"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// receiptScope is where an address receives mail: a region of an account that
// has an active receipt rule set and a verified identity for the address.
type receiptScope struct {
	account, region, ruleSet string
}

func (s *Service) receiptScopes(ctx context.Context, address string) ([]receiptScope, error) {
	accounts, err := awslocal.ListAccounts(s.stateDir)
	if err != nil {
		return nil, err
	}
	var scopes []receiptScope
	for _, account := range accounts {
		db, err := s.dbs.For(account)
		if err != nil {
			return nil, err
		}
		rows, err := db.QueryContext(ctx, `SELECT region, data FROM ses_resources WHERE kind = 'active receipt rule set'`)
		if err != nil {
			return nil, err
		}
		var found []receiptScope
		for rows.Next() {
			sc := receiptScope{account: account}
			var raw []byte
			if err := rows.Scan(&sc.region, &raw); err != nil {
				rows.Close()
				return nil, err
			}
			if err := json.Unmarshal(raw, &sc.ruleSet); err != nil {
				rows.Close()
				return nil, err
			}
			found = append(found, sc)
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		for _, sc := range found {
			_, err := findVerifiedIdentity(address, sc.region, func(key string) (identity, error) {
				var i identity
				var raw []byte
				err := db.QueryRowContext(ctx, `SELECT data FROM ses_resources WHERE region = ? AND kind = 'identity' AND name = ?`, sc.region, key).Scan(&raw)
				if err != nil {
					return i, err
				}
				return i, json.Unmarshal(raw, &i)
			})
			var api *protocol.Error
			switch {
			case err == nil:
				scopes = append(scopes, sc)
			case errors.As(err, &api) && api.Code == "MessageRejected":
			default:
				return nil, err
			}
		}
	}
	return scopes, nil
}

// recipientMatches applies a rule's Recipients: no entries match every address;
// an entry with an @ is one address; a domain matches its addresses; and a
// domain with a leading dot matches addresses in its subdomains.
func recipientMatches(rule ReceiptRule, address string) bool {
	if len(rule.Recipients) == 0 {
		return true
	}
	address = strings.ToLower(address)
	_, domain, _ := strings.Cut(address, "@")
	for _, entry := range rule.Recipients {
		entry = strings.ToLower(entry)
		switch {
		case strings.Contains(entry, "@"):
			if entry == address {
				return true
			}
		case strings.HasPrefix(entry, "."):
			if strings.HasSuffix(domain, entry) {
				return true
			}
		case entry == domain:
			return true
		}
	}
	return false
}

// actionKind names the action a ReceiptAction holds.
func actionKind(a ReceiptAction) string {
	switch {
	case a.S3Action != (S3Action{}):
		return "S3"
	case a.BounceAction != (BounceAction{}):
		return "Bounce"
	case a.WorkmailAction != (WorkmailAction{}):
		return "WorkMail"
	case a.LambdaAction != (LambdaAction{}):
		return "Lambda"
	case a.StopAction != (StopAction{}):
		return "Stop"
	case a.AddHeaderAction != (AddHeaderAction{}):
		return "AddHeader"
	case a.SNSAction != (SNSAction{}):
		return "SNS"
	case a.ConnectAction != (ConnectAction{}):
		return "Connect"
	}
	return ""
}

type mailHeader struct{ Name, Value string }

// parseHeaders lists a message's header fields in order, with folded lines joined.
func parseHeaders(raw []byte) []mailHeader {
	var headers []mailHeader
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			break
		}
		if (line[0] == ' ' || line[0] == '\t') && len(headers) > 0 {
			headers[len(headers)-1].Value += " " + strings.TrimSpace(line)
			continue
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		headers = append(headers, mailHeader{name, strings.TrimSpace(value)})
	}
	return headers
}

// inbound is one received message, for the recipients of one scope.
type inbound struct {
	id         string
	time       time.Time
	from       string
	recipients []string
	raw        []byte
	scope      receiptScope
}

func (m *inbound) mailDocument() document {
	headers := parseHeaders(m.raw)
	common := document{"returnPath": m.from}
	list := func(header string) []string {
		parsed, err := mail.ReadMessage(bytes.NewReader(m.raw))
		if err != nil || parsed.Header.Get(header) == "" {
			return nil
		}
		addresses, err := parsed.Header.AddressList(header)
		if err != nil {
			return []string{parsed.Header.Get(header)}
		}
		out := make([]string, len(addresses))
		for i, a := range addresses {
			out[i] = a.String()
		}
		return out
	}
	for key, header := range map[string]string{"from": "From", "to": "To", "cc": "Cc", "replyTo": "Reply-To"} {
		if values := list(header); values != nil {
			common[key] = values
		}
	}
	for key, header := range map[string]string{"date": "Date", "messageId": "Message-ID", "subject": "Subject"} {
		for _, h := range headers {
			if strings.EqualFold(h.Name, header) {
				common[key] = h.Value
				break
			}
		}
	}
	list2 := make([]document, len(headers))
	for i, h := range headers {
		list2[i] = document{"name": h.Name, "value": h.Value}
	}
	return document{"timestamp": m.time.Format(time.RFC3339Nano), "source": m.from, "messageId": m.id,
		"destination": m.recipients, "headersTruncated": false, "headers": list2, "commonHeaders": common}
}

func (m *inbound) receiptDocument(action document) document {
	verdict := document{"status": "PASS"}
	return document{"timestamp": m.time.Format(time.RFC3339Nano), "processingTimeMillis": 0, "recipients": m.recipients,
		"spamVerdict": verdict, "virusVerdict": verdict, "spfVerdict": verdict, "dkimVerdict": verdict, "dmarcVerdict": verdict,
		"action": action}
}

func actionDocument(kind string, a ReceiptAction, key string) document {
	doc := document{"type": kind}
	set := func(name, value string) {
		if value != "" {
			doc[name] = value
		}
	}
	switch kind {
	case "S3":
		set("topicArn", a.S3Action.TopicArn)
		set("bucketName", a.S3Action.BucketName)
		set("objectKeyPrefix", a.S3Action.ObjectKeyPrefix)
		set("objectKey", key)
	case "Lambda":
		set("topicArn", a.LambdaAction.TopicArn)
		set("functionArn", a.LambdaAction.FunctionArn)
		set("invocationType", lambdaInvocation(a.LambdaAction))
	case "SNS":
		set("topicArn", a.SNSAction.TopicArn)
		set("encoding", snsEncoding(a.SNSAction))
	case "Bounce":
		set("topicArn", a.BounceAction.TopicArn)
		set("smtpReplyCode", a.BounceAction.SmtpReplyCode)
		set("statusCode", a.BounceAction.StatusCode)
		set("message", a.BounceAction.Message)
		set("sender", a.BounceAction.Sender)
	case "Stop":
		set("topicArn", a.StopAction.TopicArn)
		set("scope", a.StopAction.Scope)
	case "AddHeader":
		set("headerName", a.AddHeaderAction.HeaderName)
		set("headerValue", a.AddHeaderAction.HeaderValue)
	case "WorkMail":
		set("topicArn", a.WorkmailAction.TopicArn)
		set("organizationArn", a.WorkmailAction.OrganizationArn)
	}
	return doc
}

func lambdaInvocation(a LambdaAction) string {
	if a.InvocationType == "" {
		return "Event"
	}
	return a.InvocationType
}

func snsEncoding(a SNSAction) string {
	if a.Encoding == "" {
		return "UTF-8"
	}
	return a.Encoding
}

// receive runs the active receipt rule set on a message for each scope its
// recipients are in, and returns the message ID.
func (s *Service) receive(ctx context.Context, from string, recipients []smtpRecipient, raw []byte) (string, error) {
	id, now := protocol.RequestID(), s.now().UTC()
	byScope := map[receiptScope][]string{}
	var order []receiptScope
	for _, rcpt := range recipients {
		for _, sc := range rcpt.scopes {
			if _, ok := byScope[sc]; !ok {
				order = append(order, sc)
			}
			byScope[sc] = append(byScope[sc], rcpt.address)
		}
	}
	// SES puts the envelope sender and the hop at the top of the stored message.
	header := fmt.Sprintf("Return-Path: <%s>\r\nReceived: from smtp-client by inbound-smtp.aws-local with SMTP id %s; %s\r\n",
		from, id, now.Format(time.RFC1123Z))
	raw = append([]byte(header), raw...)
	for _, sc := range order {
		m := &inbound{id: id, time: now, from: from, recipients: byScope[sc], raw: raw, scope: sc}
		if err := s.runRules(ctx, m); err != nil {
			return id, err
		}
	}
	return id, nil
}

type step int

const (
	next step = iota
	stopRule
	stopRuleSet
)

func (s *Service) runRules(ctx context.Context, m *inbound) error {
	var set receiptSet
	caller := protocol.Caller{Account: m.scope.account, Region: m.scope.region}
	err := s.inStoreAs(ctx, caller, func(d dataStore) error {
		var err error
		set, err = receiptSetByName(d, m.scope.ruleSet)
		return err
	})
	if err != nil {
		return err
	}
	all := m.recipients
	for _, rule := range set.Rules {
		if !rule.Enabled || rule.TlsPolicy == "Require" {
			// This listener has no TLS, so a rule that requires it never matches.
			continue
		}
		var matched []string
		for _, address := range all {
			if recipientMatches(rule, address) {
				matched = append(matched, address)
			}
		}
		if len(matched) == 0 {
			continue
		}
		m.recipients = matched
		ruleARN := awslocal.MakeARN("ses", m.scope.region, m.scope.account, "receipt-rule-set/"+set.Metadata.Name+":receipt-rule/"+rule.Name)
	actions:
		for _, action := range rule.Actions {
			switch s.runAction(ctx, m, action, ruleARN) {
			case stopRule:
				break actions
			case stopRuleSet:
				return nil
			}
		}
	}
	return nil
}

func (s *Service) runAction(ctx context.Context, m *inbound, action ReceiptAction, ruleARN string) step {
	kind := actionKind(action)
	key := ""
	if kind == "S3" {
		key = action.S3Action.ObjectKeyPrefix + m.id
	}
	doc := actionDocument(kind, action, key)
	fail := func(err error) step {
		log.Printf("ses: %s action of %s failed: %v", kind, ruleARN, err)
		return next
	}
	publish := func(topic string, payload document) error {
		if s.targets == nil {
			return errors.New("no targets to publish to")
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		return s.targets.Send(ctx, topic, awslocal.Message{Body: body, Source: ruleARN, SourceAccount: m.scope.account})
	}
	notification := func(topic string) {
		if topic == "" {
			return
		}
		err := publish(topic, document{"notificationType": "Received", "receipt": m.receiptDocument(doc), "mail": m.mailDocument()})
		if err != nil {
			log.Printf("ses: notify %s for %s: %v", topic, ruleARN, err)
		}
	}
	switch kind {
	case "S3":
		if s.objects == nil {
			return fail(errors.New("S3 is not running"))
		}
		a := action.S3Action
		if err := s.objects.PutObject(ctx, m.scope.account, m.scope.region, a.BucketName, key, m.raw); err != nil {
			return fail(err)
		}
		notification(a.TopicArn)
	case "SNS":
		a := action.SNSAction
		content := string(m.raw)
		if snsEncoding(a) == "Base64" {
			content = base64.StdEncoding.EncodeToString(m.raw)
		}
		err := publish(a.TopicArn, document{"notificationType": "Received", "receipt": m.receiptDocument(doc), "mail": m.mailDocument(), "content": content})
		if err != nil {
			return fail(err)
		}
	case "Lambda":
		a := action.LambdaAction
		event := document{"Records": []document{{"eventSource": "aws:ses", "eventVersion": "1.0",
			"ses": document{"receipt": m.receiptDocument(doc), "mail": m.mailDocument()}}}}
		body, _ := json.Marshal(event)
		if lambdaInvocation(a) == "RequestResponse" {
			if s.invoker == nil {
				return fail(errors.New("Lambda is not running"))
			}
			response, err := s.invoker.InvokeTarget(ctx, a.FunctionArn, body)
			notification(a.TopicArn)
			if err != nil {
				return fail(err)
			}
			var result struct{ Disposition string }
			json.Unmarshal(response, &result)
			switch result.Disposition {
			case "STOP_RULE":
				return stopRule
			case "STOP_RULE_SET":
				return stopRuleSet
			}
			return next
		}
		if s.targets == nil {
			return fail(errors.New("no targets to invoke"))
		}
		if err := s.targets.Send(ctx, a.FunctionArn, awslocal.Message{Body: body, Source: ruleARN, SourceAccount: m.scope.account}); err != nil {
			return fail(err)
		}
		notification(a.TopicArn)
	case "AddHeader":
		a := action.AddHeaderAction
		m.raw = append([]byte(a.HeaderName+": "+a.HeaderValue+"\r\n"), m.raw...)
	case "Stop":
		notification(action.StopAction.TopicArn)
		if action.StopAction.Scope == "RuleSet" {
			return stopRuleSet
		}
		return stopRule
	case "Bounce":
		a := action.BounceAction
		err := s.outbox(ctx, m, "bounce", func(address string) awslocal.OutboxMessage {
			return awslocal.OutboxMessage{Source: a.Sender, Destination: m.from, Subject: "Delivery Status Notification (Failure)",
				Body: a.Message, Attributes: map[string]string{"SmtpReplyCode": a.SmtpReplyCode, "StatusCode": a.StatusCode,
					"OriginalMessageId": m.id, "BouncedRecipient": address}}
		}, true)
		if err != nil {
			return fail(err)
		}
		notification(a.TopicArn)
		return stopRuleSet
	case "WorkMail", "Connect":
		err := s.outbox(ctx, m, strings.ToLower(kind), func(address string) awslocal.OutboxMessage {
			attrs := map[string]string{"OriginalMessageId": m.id}
			if kind == "WorkMail" {
				attrs["OrganizationArn"] = action.WorkmailAction.OrganizationArn
			} else {
				attrs["InstanceArn"] = action.ConnectAction.InstanceARN
			}
			return awslocal.OutboxMessage{Source: m.from, Destination: address, Raw: m.raw, Attributes: attrs}
		}, false)
		if err != nil {
			return fail(err)
		}
		notification(action.WorkmailAction.TopicArn)
	}
	return next
}

// outbox records what an action delivers to the outbox, once per recipient, or
// once in all when the message goes back to the sender.
func (s *Service) outbox(ctx context.Context, m *inbound, kind string, build func(address string) awslocal.OutboxMessage, once bool) error {
	caller := protocol.Caller{Account: m.scope.account, Region: m.scope.region}
	addresses := m.recipients
	if once {
		if m.from == "" {
			// A message with no return path can't be bounced.
			return nil
		}
		addresses = addresses[:1]
	}
	return s.inStoreAs(ctx, caller, func(d dataStore) error {
		for _, address := range addresses {
			message := build(address)
			message.Kind, message.ID, message.Time = kind, m.id, m.time
			if err := s.Record(ctx, d.tx, m.scope.region, message); err != nil {
				return err
			}
		}
		return nil
	})
}
