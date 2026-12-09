package ses

import (
	"context"
	"errors"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func queryOp[I, O any](s *Service, name string, f func(dataStore, *I, *O) error) {
	protocol.Register(s.query, name, func(ctx context.Context, in *I) (*O, error) {
		out := new(O)
		err := s.inStore(ctx, func(d dataStore) error { return f(d, in, out) })
		var awsErr *protocol.Error
		if errors.As(err, &awsErr) && awsErr.Code == "MissingRenderingAttributeException" {
			wireErr := *awsErr
			wireErr.QueryCode = "MissingRenderingAttribute"
			return nil, &wireErr
		}
		return out, err
	})
}

func (s *Service) registerQuery() {
	queryOp(s, "VerifyEmailIdentity", func(d dataStore, in *VerifyEmailIdentityRequest, _ *VerifyEmailIdentityResponse) error {
		_, err := verifyIdentity(d, in.EmailAddress, false)
		return err
	})
	queryOp(s, "VerifyEmailAddress", func(d dataStore, in *VerifyEmailAddressRequest, _ *struct{}) error {
		_, err := verifyIdentity(d, in.EmailAddress, false)
		return err
	})
	queryOp(s, "VerifyDomainIdentity", func(d dataStore, in *VerifyDomainIdentityRequest, out *VerifyDomainIdentityResponse) error {
		i, err := verifyIdentity(d, in.Domain, true)
		out.VerificationToken = i.Token
		return err
	})
	queryOp(s, "VerifyDomainDkim", func(d dataStore, in *VerifyDomainDkimRequest, out *VerifyDomainDkimResponse) error {
		i, err := verifyIdentity(d, in.Domain, true)
		out.DkimTokens = i.Dkim.DkimTokens
		return err
	})
	queryOp(s, "ListIdentities", func(d dataStore, in *ListIdentitiesRequest, out *ListIdentitiesResponse) error {
		ids, err := list[identity](d, "identity")
		if err != nil {
			return err
		}
		var names []string
		for _, id := range ids {
			if in.IdentityType == "" || in.IdentityType == "EmailAddress" && id.Type == "EMAIL_ADDRESS" || in.IdentityType == "Domain" && id.Type == "DOMAIN" {
				names = append(names, id.Name)
			}
		}
		out.Identities, out.NextToken, err = page(names, in.NextToken, in.MaxItems)
		return err
	})
	queryOp(s, "DeleteIdentity", func(d dataStore, in *DeleteIdentityRequest, _ *DeleteIdentityResponse) error {
		return d.delete("identity", identityKey(in.Identity))
	})
	queryOp(s, "GetIdentityVerificationAttributes", func(d dataStore, in *GetIdentityVerificationAttributesRequest, out *GetIdentityVerificationAttributesResponse) error {
		var err error
		out.VerificationAttributes, err = identityAttributes(d, in.Identities, func(i identity) (IdentityVerificationAttributes, bool) {
			return IdentityVerificationAttributes{"Success", i.Token}, true
		})
		return err
	})
	queryOp(s, "GetIdentityDkimAttributes", func(d dataStore, in *GetIdentityDkimAttributesRequest, out *GetIdentityDkimAttributesResponse) error {
		var err error
		out.DkimAttributes, err = identityAttributes(d, in.Identities, func(i identity) (IdentityDkimAttributes, bool) {
			dkim := i.Dkim
			if dkim.DkimVerificationStatus == "" {
				dkim.DkimVerificationStatus = "NotStarted"
			}
			return dkim, true
		})
		return err
	})
	queryOp(s, "GetIdentityNotificationAttributes", func(d dataStore, in *GetIdentityNotificationAttributesRequest, out *GetIdentityNotificationAttributesResponse) error {
		var err error
		out.NotificationAttributes, err = identityAttributes(d, in.Identities, func(i identity) (IdentityNotificationAttributes, bool) {
			return i.Notification, true
		})
		return err
	})
	queryOp(s, "GetIdentityMailFromDomainAttributes", func(d dataStore, in *GetIdentityMailFromDomainAttributesRequest, out *GetIdentityMailFromDomainAttributesResponse) error {
		var err error
		out.MailFromDomainAttributes, err = identityAttributes(d, in.Identities, func(i identity) (IdentityMailFromDomainAttributes, bool) {
			return i.MailFrom, i.MailFrom.MailFromDomain != ""
		})
		return err
	})
	queryOp(s, "SetIdentityFeedbackForwardingEnabled", func(d dataStore, in *SetIdentityFeedbackForwardingEnabledRequest, _ *SetIdentityFeedbackForwardingEnabledResponse) error {
		return updateIdentity(d, in.Identity, "InvalidParameterValue", func(i *identity) { i.Notification.ForwardingEnabled = in.ForwardingEnabled })
	})
	queryOp(s, "SetIdentityNotificationTopic", func(d dataStore, in *SetIdentityNotificationTopicRequest, _ *SetIdentityNotificationTopicResponse) error {
		kind := strings.ToLower(in.NotificationType)
		if kind != "bounce" && kind != "complaint" && kind != "delivery" {
			return protocol.Invalid("Invalid notification type: %s", in.NotificationType)
		}
		return updateIdentity(d, in.Identity, "InvalidParameterValue", func(i *identity) {
			switch kind {
			case "bounce":
				i.Notification.BounceTopic = in.SnsTopic
			case "complaint":
				i.Notification.ComplaintTopic = in.SnsTopic
			case "delivery":
				i.Notification.DeliveryTopic = in.SnsTopic
			}
		})
	})
	queryOp(s, "SetIdentityHeadersInNotificationsEnabled", func(d dataStore, in *SetIdentityHeadersInNotificationsEnabledRequest, _ *SetIdentityHeadersInNotificationsEnabledResponse) error {
		kind := strings.ToLower(in.NotificationType)
		if kind != "bounce" && kind != "complaint" && kind != "delivery" {
			return protocol.Invalid("Invalid notification type: %s", in.NotificationType)
		}
		return updateIdentity(d, in.Identity, "InvalidParameterValue", func(i *identity) {
			switch kind {
			case "bounce":
				i.Notification.HeadersInBounceNotificationsEnabled = in.Enabled
			case "complaint":
				i.Notification.HeadersInComplaintNotificationsEnabled = in.Enabled
			case "delivery":
				i.Notification.HeadersInDeliveryNotificationsEnabled = in.Enabled
			}
		})
	})
	queryOp(s, "SetIdentityMailFromDomain", func(d dataStore, in *SetIdentityMailFromDomainRequest, _ *SetIdentityMailFromDomainResponse) error {
		return updateIdentity(d, in.Identity, "InvalidParameterValue", func(i *identity) { setMailFrom(i, in.MailFromDomain, in.BehaviorOnMXFailure) })
	})
	s.registerQueryTemplates()
	s.registerQuerySend()
	s.registerQueryConfigurations()
	s.registerReceiptRules()
}
