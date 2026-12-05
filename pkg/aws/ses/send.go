package ses

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/mail"
	"strings"
	"time"

	"gcp-local/pkg/aws/awslocal"
	"gcp-local/pkg/aws/protocol"
)

type outgoing struct {
	source, headerFrom, configuration, subject, text, html string
	to                                                     []string
	raw                                                    []byte
	tags                                                   []MessageTag
}

func recipients(d Destination) []string {
	return append(append(append([]string{}, d.ToAddresses...), d.CcAddresses...), d.BccAddresses...)
}

func rawEmail(m *outgoing) error {
	raw, err := mail.ReadMessage(bytes.NewReader(m.raw))
	if err != nil {
		return protocol.Invalid("Invalid raw email: %v", err)
	}
	m.headerFrom = raw.Header.Get("From")
	if m.source == "" {
		m.source = m.headerFrom
	}
	if len(m.to) == 0 {
		for _, header := range []string{"To", "Cc", "Bcc"} {
			if raw.Header.Get(header) == "" {
				continue
			}
			addresses, err := raw.Header.AddressList(header)
			if err != nil {
				return protocol.Invalid("Invalid %s header: %v", header, err)
			}
			for _, address := range addresses {
				m.to = append(m.to, address.Address)
			}
		}
	}
	m.subject, err = new(mime.WordDecoder).DecodeHeader(raw.Header.Get("Subject"))
	if err != nil {
		m.subject = raw.Header.Get("Subject")
	}
	body, err := io.ReadAll(raw.Body)
	m.text = string(body)
	return err
}

func (s *Service) send(d dataStore, m outgoing, notFound string) (string, error) {
	i, err := verifiedIdentity(d, m.source)
	if err != nil {
		return "", err
	}
	if m.headerFrom != "" && m.headerFrom != m.source {
		if _, err := verifiedIdentity(d, m.headerFrom); err != nil {
			return "", err
		}
	}
	if len(m.to) == 0 {
		return "", protocol.Invalid("There must be at least one recipient.")
	}
	if m.configuration == "" {
		m.configuration = i.ConfigurationSetName
	}
	var cfg configuration
	if m.configuration != "" {
		if err := require(d, "configuration set", m.configuration, &cfg, notFound); err != nil {
			return "", err
		}
	}
	id, now := protocol.RequestID(), s.now().UTC()
	attrs := map[string]string{}
	for _, tag := range m.tags {
		attrs[tag.Name] = tag.Value
	}
	if m.configuration != "" {
		attrs["ConfigurationSetName"] = m.configuration
	}
	body := m.text
	if body == "" {
		body = m.html
	} else if m.html != "" {
		attrs["HtmlBody"] = m.html
	}
	for _, to := range m.to {
		if err := s.Record(d.ctx, d.tx, d.caller.Region, awslocal.OutboxMessage{
			Kind: "email", ID: id, Time: now, Source: m.source, Destination: to,
			Subject: m.subject, Body: body, Raw: m.raw, Attributes: attrs,
		}); err != nil {
			return "", err
		}
	}
	if len(cfg.Destinations) > 0 {
		if err := s.enqueueEvents(d, cfg, m, id, now); err != nil {
			return "", err
		}
	}
	return id, nil
}

func (s *Service) registerQuerySend() {
	protocol.Register(s.query, "SendEmail", func(ctx context.Context, in *SendEmailRequest) (*SendEmailResponse, error) {
		out := new(SendEmailResponse)
		err := s.sendQuery(ctx, outgoing{
			source: in.Source, to: recipients(in.Destination), configuration: in.ConfigurationSetName, tags: in.Tags,
			subject: in.Message.Subject.Data, text: in.Message.Body.Text.Data, html: in.Message.Body.Html.Data,
		}, &out.MessageId)
		return out, err
	})
	protocol.Register(s.query, "SendRawEmail", func(ctx context.Context, in *SendRawEmailRequest) (*SendRawEmailResponse, error) {
		out := new(SendRawEmailResponse)
		m := outgoing{source: in.Source, to: in.Destinations, raw: in.RawMessage.Data, configuration: in.ConfigurationSetName, tags: in.Tags}
		if err := rawEmail(&m); err != nil {
			return nil, err
		}
		return out, s.sendQuery(ctx, m, &out.MessageId)
	})
	protocol.Register(s.query, "SendTemplatedEmail", func(ctx context.Context, in *SendTemplatedEmailRequest) (*SendTemplatedEmailResponse, error) {
		out := new(SendTemplatedEmailResponse)
		err := s.inStore(ctx, func(d dataStore) error {
			m := outgoing{source: in.Source, to: recipients(in.Destination), configuration: in.ConfigurationSetName, tags: in.Tags}
			if err := applyTemplate(d, &m, in.Template, in.TemplateArn, in.TemplateData, "TemplateDoesNotExist"); err != nil {
				return err
			}
			var err error
			out.MessageId, err = s.send(d, m, "ConfigurationSetDoesNotExist")
			return err
		})
		if err == nil {
			s.deliverEvents(ctx, protocol.CallerFrom(ctx).Account)
		}
		return out, err
	})
	protocol.Register(s.query, "SendBulkTemplatedEmail", s.sendBulk)
	queryOp(s, "GetSendQuota", func(d dataStore, _ *struct{}, out *GetSendQuotaResponse) error {
		out.Max24HourSend, out.MaxSendRate = 200, 1
		count, err := s.sentLast24(d)
		out.SentLast24Hours = float64(count)
		return err
	})
	queryOp(s, "GetSendStatistics", func(d dataStore, _ *struct{}, out *GetSendStatisticsResponse) error {
		const interval = 15 * time.Minute
		rows, err := d.tx.QueryContext(d.ctx, `SELECT (time / ?) * ?, COUNT(*)
			FROM ses_outbox WHERE region = ? AND time >= ? GROUP BY 1 ORDER BY 1`,
			interval.Nanoseconds(), interval.Nanoseconds(), d.caller.Region, s.now().Add(-14*24*time.Hour).UnixNano())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ts, count int64
			if err := rows.Scan(&ts, &count); err != nil {
				return err
			}
			out.SendDataPoints = append(out.SendDataPoints, SendDataPoint{Timestamp: protocol.At(time.Unix(0, ts)), DeliveryAttempts: count})
		}
		return rows.Err()
	})
}

func (s *Service) sentLast24(d dataStore) (int64, error) {
	var sent int64
	err := d.tx.QueryRowContext(d.ctx, `SELECT COUNT(*) FROM ses_outbox WHERE region = ? AND time >= ?`,
		d.caller.Region, s.now().Add(-24*time.Hour).UnixNano()).Scan(&sent)
	return sent, err
}

func (s *Service) sendQuery(ctx context.Context, m outgoing, id *string) error {
	err := s.inStore(ctx, func(d dataStore) error {
		var err error
		*id, err = s.send(d, m, "ConfigurationSetDoesNotExist")
		return err
	})
	if err == nil {
		s.deliverEvents(ctx, protocol.CallerFrom(ctx).Account)
	}
	return err
}

func applyTemplate(d dataStore, m *outgoing, name, arn, data, code string) error {
	t, err := getTemplate(d, templateName(name, arn), code)
	if err != nil {
		return err
	}
	return renderOutgoing(m, t.Template, data)
}

func templateName(name, arn string) string {
	if name != "" || arn == "" {
		return name
	}
	a, err := awslocal.ParseARN(arn)
	if err != nil || a.Service != "ses" {
		return ""
	}
	name, _ = strings.CutPrefix(a.Resource, "template/")
	return name
}

func renderOutgoing(m *outgoing, t Template, data string) error {
	result, err := render(t, data)
	if err != nil {
		return err
	}
	m.subject, m.text, m.html = result.SubjectPart, result.TextPart, result.HtmlPart
	return nil
}

func (s *Service) sendBulk(ctx context.Context, in *SendBulkTemplatedEmailRequest) (*SendBulkTemplatedEmailResponse, error) {
	out := new(SendBulkTemplatedEmailResponse)
	err := s.inStore(ctx, func(d dataStore) error {
		if _, err := verifiedIdentity(d, in.Source); err != nil {
			return err
		}
		if len(in.Destinations) == 0 || len(in.Destinations) > 50 {
			return protocol.Invalid("Specify between 1 and 50 destinations.")
		}
		if in.ConfigurationSetName != "" {
			var cfg configuration
			if err := require(d, "configuration set", in.ConfigurationSetName, &cfg, "ConfigurationSetDoesNotExist"); err != nil {
				return err
			}
		}
		t, err := getTemplate(d, templateName(in.Template, in.TemplateArn), "TemplateDoesNotExist")
		if err != nil {
			return err
		}
		for _, dst := range in.Destinations {
			m := outgoing{source: in.Source, to: recipients(dst.Destination), configuration: in.ConfigurationSetName,
				tags: append(append([]MessageTag{}, in.DefaultTags...), dst.ReplacementTags...)}
			data := dst.ReplacementTemplateData
			if data == "" || strings.TrimSpace(data) == "{}" {
				data = in.DefaultTemplateData
			}
			err := renderOutgoing(&m, t.Template, data)
			status := BulkEmailDestinationStatus{Status: "Success"}
			if err == nil {
				status.MessageId, err = s.send(d, m, "ConfigurationSetDoesNotExist")
			}
			if err != nil {
				var pe *protocol.Error
				if !errors.As(err, &pe) {
					return err
				}
				status.Status, status.Error = pe.Code, pe.Message
				if status.Status == "MissingRenderingAttributeException" {
					status.Status = "InvalidParameterValue"
				}
			}
			out.Status = append(out.Status, status)
		}
		return nil
	})
	if err == nil {
		s.deliverEvents(ctx, protocol.CallerFrom(ctx).Account)
	}
	return out, err
}

const eventSchema = `CREATE TABLE ses_events (
	id INTEGER PRIMARY KEY AUTOINCREMENT, arn TEXT NOT NULL, body BLOB NOT NULL,
	source TEXT NOT NULL, attempts INTEGER NOT NULL DEFAULT 0, due INTEGER NOT NULL
)`

func (s *Service) enqueueEvents(d dataStore, cfg configuration, m outgoing, id string, now time.Time) error {
	tags := map[string][]string{}
	for _, t := range m.tags {
		tags[t.Name] = []string{t.Value}
	}
	if cfg.Name != "" {
		tags["ses:configuration-set"] = []string{cfg.Name}
	}
	stamp := now.Format(time.RFC3339Nano)
	sender, err := mail.ParseAddress(m.source)
	if err != nil {
		return err
	}
	source := awslocal.MakeARN("ses", d.caller.Region, d.caller.Account, "identity/"+sender.Address)
	mail := document{"timestamp": stamp, "source": m.source, "sourceArn": source, "sendingAccountId": d.caller.Account,
		"messageId": id, "destination": m.to, "headersTruncated": false,
		"headers":       []document{{"name": "From", "value": m.source}, {"name": "To", "value": strings.Join(m.to, ", ")}, {"name": "Subject", "value": m.subject}},
		"commonHeaders": document{"from": []string{m.source}, "to": m.to, "subject": m.subject, "messageId": id}, "tags": tags}
	for _, kind := range []string{"Send", "Delivery"} {
		detail := document{"eventType": kind, "mail": mail}
		detailType := "Email Sent"
		if kind == "Delivery" {
			detailType = "Email Delivered"
			detail["delivery"] = document{"timestamp": stamp, "processingTimeMillis": 0, "recipients": m.to, "smtpResponse": "250 OK"}
		} else {
			detail["send"] = document{}
		}
		for _, dest := range cfg.Destinations {
			if !truthy(dest.Options["Enabled"]) || !dest.matches(kind) {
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
						"account": d.caller.Account, "region": d.caller.Region, "time": stamp, "resources": []string{source}}
				}
				body, err := json.Marshal(payload)
				if err != nil {
					return err
				}
				if _, err := d.tx.ExecContext(d.ctx, `INSERT INTO ses_events(arn,body,source,due) VALUES (?,?,?,?)`, arn, body, source, now.UnixMilli()); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (s *Service) Tick(ctx context.Context) {
	accounts, err := awslocal.ListAccounts(s.stateDir)
	if err != nil {
		return
	}
	for _, account := range accounts {
		s.deliverEvents(ctx, account)
	}
}

func (s *Service) deliverEvents(ctx context.Context, account string) {
	if s.targets == nil || !s.eventMu.TryLock() {
		return
	}
	defer s.eventMu.Unlock()
	db, err := s.dbs.For(account)
	if err != nil {
		return
	}
	now := s.now().UnixMilli()
	for {
		var id int64
		var attempts int
		var arn string
		var m awslocal.Message
		err := db.QueryRowContext(ctx, `SELECT id,arn,body,source,attempts FROM ses_events WHERE due <= ? ORDER BY id LIMIT 1`, now).Scan(&id, &arn, &m.Body, &m.Source, &attempts)
		if err != nil {
			return
		}
		err = s.targets.Send(ctx, arn, m)
		if err == nil || attempts >= 3 {
			_, err = db.ExecContext(ctx, `DELETE FROM ses_events WHERE id = ?`, id)
		} else {
			_, err = db.ExecContext(ctx, `UPDATE ses_events SET attempts=attempts+1,due=? WHERE id=?`, now+(1000<<attempts), id)
		}
		if err != nil {
			return
		}
	}
}
