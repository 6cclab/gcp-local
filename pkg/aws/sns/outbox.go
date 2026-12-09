package sns

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func (s *Service) recordConfirmation(ctx context.Context, tx *sql.Tx, u *sub, ref topicRef, base string) error {
	id, at, arn := newID(), s.now().UTC(), ref.arn()
	return s.Record(ctx, tx, ref.region, awslocal.OutboxMessage{
		Kind: "email", ID: id, Time: at, Source: arn, Destination: u.endpoint,
		Subject:    "AWS Notification - Subscription Confirmation",
		Body:       string(confirmationEnvelope(id, u.token, arn, ref.region, base, at)),
		Attributes: map[string]string{"Type": "SubscriptionConfirmation", "Token": u.token, "SubscribeURL": confirmationURL(base, arn, u.token)},
	})
}

func (s *Service) deliverOutbox(ctx context.Context, u *sub, p retryPayload) error {
	m := awslocal.OutboxMessage{Kind: "email", ID: p.MessageID, Source: p.TopicARN,
		Destination: u.endpoint, Subject: p.Subject, Body: p.Body, Attributes: p.Attrs}
	switch u.protocol {
	case "application":
		return s.push(ctx, u.endpoint, m)
	case "sms":
		m.Kind = "sms"
	}
	ref, err := parseSubARN(u.arn)
	if err != nil {
		return err
	}
	return s.recordDelivery(ctx, ref.account, ref.region, m)
}

func (s *Service) recordDelivery(ctx context.Context, account, region string, m awslocal.OutboxMessage) error {
	m.Time = s.now().UTC()
	return s.inTx(ctx, account, func(tx *sql.Tx) error {
		if m.Kind == "sms" {
			var optedOut bool
			phone := "+" + strings.TrimPrefix(m.Destination, "+")
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sns_opted_out WHERE region = ? AND phone = ?)`, region, phone).Scan(&optedOut)
			if err != nil || optedOut {
				return err
			}
			// Outside the sandbox and under the spend limit, every number is allowed.
			// Otherwise the delivery fails, as it does in AWS: nothing reaches the phone.
			allowed, err := s.sandboxAllows(ctx, tx, region, phone)
			if err != nil || !allowed {
				return err
			}
			if allowed, err = s.withinSpendLimit(ctx, tx, region); err != nil || !allowed {
				return err
			}
		}
		return s.Record(ctx, tx, region, m)
	})
}

func endpointPlatform(a awslocal.ARN) string {
	_, resource, _ := strings.Cut(a.Resource, "/")
	platform, _, _ := strings.Cut(resource, "/")
	return platform
}

func (s *Service) push(ctx context.Context, arn string, m awslocal.OutboxMessage) error {
	a, err := mobileARN(arn, "endpoint")
	if err != nil {
		return err
	}
	return s.inTx(ctx, a.Account, func(tx *sql.Tx) error {
		attrs, err := loadMobile(ctx, tx, arn)
		if errors.Is(err, sql.ErrNoRows) {
			return errNotFound("Endpoint")
		}
		if err != nil {
			return err
		}
		if strings.EqualFold(attrs["Enabled"], "false") {
			return protocol.Errorf(http.StatusBadRequest, "EndpointDisabled", "Endpoint is disabled")
		}
		m.Kind, m.Destination, m.Time = "push", arn, s.now().UTC()
		return s.Record(ctx, tx, a.Region, m)
	})
}
