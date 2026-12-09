package ses

import (
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const missingREST = "NotFoundException"
const duplicateREST = "AlreadyExistsException"

func dkimREST(i identity) document {
	status := "NOT_STARTED"
	if i.Dkim.DkimVerificationStatus == "Success" {
		status = "SUCCESS"
	}
	out := document{"SigningEnabled": i.Dkim.DkimEnabled, "Status": status}
	if len(i.Dkim.DkimTokens) > 0 {
		out["Tokens"] = i.Dkim.DkimTokens
		out["SigningHostedZone"] = "dkim.amazonses.com"
		out["SigningAttributesOrigin"] = "AWS_SES"
		out["CurrentSigningKeyLength"] = "RSA_2048_BIT"
		out["NextSigningKeyLength"] = "RSA_2048_BIT"
	}
	if origin := stringField(i.DkimSigning, "SigningAttributesOrigin"); origin != "" {
		out["SigningAttributesOrigin"] = origin
	}
	if attrs := object(i.DkimSigning["SigningAttributes"]); attrs != nil {
		if length := stringField(attrs, "NextSigningKeyLength"); length != "" {
			out["NextSigningKeyLength"] = length
			out["CurrentSigningKeyLength"] = length
		}
	}
	return out
}

func (s *Service) registerRESTIdentities() {
	restOp(s, "CreateEmailIdentity", func(d dataStore, in, out document) error {
		name := identityKey(stringField(in, "EmailIdentity"))
		i := newIdentity(d, name)
		i.ConfigurationSetName = stringField(in, "ConfigurationSetName")
		if err := convert(in["Tags"], &i.Tags); err != nil {
			return err
		}
		if signing := object(in["DkimSigningAttributes"]); signing != nil {
			i.DkimSigning = document{"SigningAttributes": signing}
			if stringField(signing, "DomainSigningSelector") != "" {
				i.DkimSigning["SigningAttributesOrigin"] = "EXTERNAL"
			}
		}
		out["IdentityType"], out["VerifiedForSendingStatus"], out["DkimAttributes"] = i.Type, true, dkimREST(i)
		return create(d, "identity", name, i, duplicateREST)
	})
	restOp(s, "GetEmailIdentity", func(d dataStore, in, out document) error {
		var i identity
		if err := require(d, "identity", identityKey(stringField(in, "EmailIdentity")), &i, missingREST); err != nil {
			return err
		}
		out["IdentityType"], out["DkimAttributes"], out["Tags"] = i.Type, dkimREST(i), append([]resourceTag{}, i.Tags...)
		out["VerifiedForSendingStatus"], out["VerificationStatus"] = true, "SUCCESS"
		out["FeedbackForwardingStatus"] = i.Notification.ForwardingEnabled
		if i.ConfigurationSetName != "" {
			out["ConfigurationSetName"] = i.ConfigurationSetName
		}
		if i.MailFrom.MailFromDomain != "" {
			behavior := "USE_DEFAULT_VALUE"
			if i.MailFrom.BehaviorOnMXFailure == "RejectMessage" {
				behavior = "REJECT_MESSAGE"
			}
			out["MailFromAttributes"] = document{"MailFromDomain": i.MailFrom.MailFromDomain,
				"MailFromDomainStatus": "SUCCESS", "BehaviorOnMxFailure": behavior}
		}
		return nil
	})
	restOp(s, "DeleteEmailIdentity", func(d dataStore, in, _ document) error {
		return d.delete("identity", identityKey(stringField(in, "EmailIdentity")))
	})
	restOp(s, "ListEmailIdentities", func(d dataStore, in, out document) error {
		ids, err := list[identity](d, "identity")
		if err != nil {
			return err
		}
		items := make([]document, 0, len(ids))
		for _, i := range ids {
			items = append(items, document{"IdentityName": i.Name, "IdentityType": i.Type, "SendingEnabled": true, "VerificationStatus": "SUCCESS"})
		}
		return paginateREST(items, in, out, "EmailIdentities")
	})
	for op, change := range map[string]func(*identity, document, document){
		"PutEmailIdentityConfigurationSetAttributes": func(i *identity, in, _ document) {
			i.ConfigurationSetName = stringField(in, "ConfigurationSetName")
		},
		"PutEmailIdentityDkimAttributes": func(i *identity, in, _ document) {
			i.Dkim.DkimEnabled, _ = in["SigningEnabled"].(bool)
		},
		"PutEmailIdentityDkimSigningAttributes": func(i *identity, in, out document) {
			i.DkimSigning = document{"SigningAttributesOrigin": in["SigningAttributesOrigin"], "SigningAttributes": in["SigningAttributes"]}
			dkim := dkimREST(*i)
			out["DkimStatus"] = dkim["Status"]
			if tokens, ok := dkim["Tokens"]; ok {
				out["DkimTokens"], out["SigningHostedZone"] = tokens, dkim["SigningHostedZone"]
			}
		},
		"PutEmailIdentityFeedbackAttributes": func(i *identity, in, _ document) {
			i.Notification.ForwardingEnabled, _ = in["EmailForwardingEnabled"].(bool)
		},
		"PutEmailIdentityMailFromAttributes": func(i *identity, in, _ document) {
			behavior := "UseDefaultValue"
			if stringField(in, "BehaviorOnMxFailure") == "REJECT_MESSAGE" {
				behavior = "RejectMessage"
			}
			setMailFrom(i, stringField(in, "MailFromDomain"), behavior)
		},
	} {
		restOp(s, op, func(d dataStore, in, out document) error {
			return updateIdentity(d, stringField(in, "EmailIdentity"), missingREST, func(i *identity) { change(i, in, out) })
		})
	}
}

func templateFromREST(in document) Template {
	content := object(in["TemplateContent"])
	return Template{TemplateName: stringField(in, "TemplateName"), SubjectPart: stringField(content, "Subject"),
		TextPart: stringField(content, "Text"), HtmlPart: stringField(content, "Html")}
}

func (s *Service) registerRESTTemplates() {
	restOp(s, "CreateEmailTemplate", func(d dataStore, in, _ document) error {
		t := storedTemplate{Template: templateFromREST(in), Created: protocol.At(s.now())}
		if err := convert(in["Tags"], &t.Tags); err != nil {
			return err
		}
		return create(d, "template", t.TemplateName, t, duplicateREST)
	})
	restOp(s, "GetEmailTemplate", func(d dataStore, in, out document) error {
		t, err := getTemplate(d, stringField(in, "TemplateName"), missingREST)
		if err != nil {
			return err
		}
		out["TemplateName"], out["Tags"] = t.TemplateName, append([]resourceTag{}, t.Tags...)
		out["TemplateContent"] = document{"Subject": t.SubjectPart, "Text": t.TextPart, "Html": t.HtmlPart}
		return nil
	})
	restOp(s, "UpdateEmailTemplate", func(d dataStore, in, _ document) error {
		return updateTemplate(d, templateFromREST(in), missingREST)
	})
	restOp(s, "DeleteEmailTemplate", func(d dataStore, in, _ document) error {
		return d.delete("template", stringField(in, "TemplateName"))
	})
	restOp(s, "ListEmailTemplates", func(d dataStore, in, out document) error {
		items, err := list[storedTemplate](d, "template")
		if err != nil {
			return err
		}
		metadata := make([]document, 0, len(items))
		for _, item := range items {
			metadata = append(metadata, document{"TemplateName": item.TemplateName, "CreatedTimestamp": item.Created})
		}
		return paginateREST(metadata, in, out, "TemplatesMetadata")
	})
	restOp(s, "TestRenderEmailTemplate", func(d dataStore, in, out document) error {
		value, err := testRender(d, stringField(in, "TemplateName"), stringField(in, "TemplateData"), missingREST)
		out["RenderedTemplate"] = value
		return err
	})
}

func (s *Service) registerRESTConfigurations() {
	restOp(s, "CreateConfigurationSet", func(d dataStore, in, _ document) error {
		name := stringField(in, "ConfigurationSetName")
		c := configuration{Name: name, Options: in}
		if err := convert(in["Tags"], &c.Tags); err != nil {
			return err
		}
		delete(in, "ConfigurationSetName")
		delete(in, "Tags")
		if options := object(in["SendingOptions"]); options != nil {
			// A false SendingEnabled arrives as an empty object. See setConfigurationOptions.
			options["SendingEnabled"] = options["SendingEnabled"] == true
		}
		return create(d, "configuration set", name, c, duplicateREST)
	})
	restOp(s, "GetConfigurationSet", func(d dataStore, in, out document) error {
		c, err := getConfiguration(d, stringField(in, "ConfigurationSetName"), missingREST)
		if err != nil {
			return err
		}
		maps.Copy(out, c.Options)
		out["ConfigurationSetName"], out["Tags"] = c.Name, append([]resourceTag{}, c.Tags...)
		return nil
	})
	restOp(s, "ListConfigurationSets", func(d dataStore, in, out document) error {
		sets, err := list[configuration](d, "configuration set")
		if err != nil {
			return err
		}
		names := make([]string, 0, len(sets))
		for _, c := range sets {
			names = append(names, c.Name)
		}
		return paginateREST(names, in, out, "ConfigurationSets")
	})
	restOp(s, "DeleteConfigurationSet", func(d dataStore, in, _ document) error {
		return d.delete("configuration set", stringField(in, "ConfigurationSetName"))
	})
	restOp(s, "GetConfigurationSetEventDestinations", func(d dataStore, in, out document) error {
		c, err := getConfiguration(d, stringField(in, "ConfigurationSetName"), missingREST)
		if err != nil {
			return err
		}
		items := make([]document, 0, len(c.Destinations))
		for _, dest := range c.Destinations {
			item := maps.Clone(dest.Options)
			item["Name"] = dest.Name
			var eventTypes []string
			if err := convert(item["MatchingEventTypes"], &eventTypes); err != nil {
				return err
			}
			for i, event := range eventTypes {
				if strings.EqualFold(event, "renderingFailure") {
					eventTypes[i] = "RENDERING_FAILURE"
				} else {
					eventTypes[i] = strings.ToUpper(event)
				}
			}
			item["MatchingEventTypes"] = eventTypes
			items = append(items, item)
		}
		out["EventDestinations"] = items
		return nil
	})
	for action, op := range map[string]string{"create": "Create", "update": "Update", "delete": "Delete"} {
		restOp(s, op+"ConfigurationSetEventDestination", func(d dataStore, in, _ document) error {
			options := object(in["EventDestination"])
			if action != "delete" && options == nil {
				return protocol.Errorf(400, "BadRequestException", "EventDestination is required.")
			}
			return changeDestination(d, action, stringField(in, "ConfigurationSetName"), stringField(in, "EventDestinationName"),
				options, missingREST, missingREST, duplicateREST)
		})
	}
	for op, key := range map[string]string{"Delivery": "DeliveryOptions", "Reputation": "ReputationOptions", "Sending": "SendingOptions",
		"Suppression": "SuppressionOptions", "Tracking": "TrackingOptions", "Vdm": "VdmOptions", "Archiving": "ArchivingOptions"} {
		restOp(s, "PutConfigurationSet"+op+"Options", func(d dataStore, in, _ document) error {
			return setConfigurationOptions(d, in, key)
		})
	}
	restOp(s, "UpdateConfigurationSet", func(d dataStore, in, _ document) error {
		return setConfigurationOptions(d, in, "MessageSecurityOptions")
	})
}

func setConfigurationOptions(d dataStore, in document, key string) error {
	c, err := getConfiguration(d, stringField(in, "ConfigurationSetName"), missingREST)
	if err != nil {
		return err
	}
	if c.Options == nil {
		c.Options = document{}
	}
	delete(in, "ConfigurationSetName")
	if key == "SendingOptions" {
		// The AWS SDKs leave a false boolean out of the body, so no field means disabled.
		c.Options[key] = document{"SendingEnabled": in["SendingEnabled"] == true}
		return d.put("configuration set", c.Name, c)
	}
	value := any(in)
	if v, ok := in[key]; ok {
		value = v
	}
	if len(in) == 0 {
		delete(c.Options, key)
	} else {
		c.Options[key] = value
	}
	return d.put("configuration set", c.Name, c)
}

func (s *Service) registerRESTAccount() {
	restOp(s, "GetAccount", func(d dataStore, _, out document) error {
		details := document{}
		err := d.get("account", "details", &details)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		account, err := s.accountSettings(d)
		if err != nil {
			return err
		}
		delete(details, "ProductionAccessEnabled")
		out["ProductionAccessEnabled"], out["SendingEnabled"], out["EnforcementStatus"] = account.production, true, "HEALTHY"
		out["DedicatedIpAutoWarmupEnabled"], out["Details"] = false, details
		out["SuppressionAttributes"] = document{"SuppressedReasons": account.reasons}
		sent, err := s.sentLast24(d)
		daily, rate := s.sendLimits(account.production)
		out["SendQuota"] = GetSendQuotaResponse{daily, rate, float64(sent)}
		return err
	})
	restOp(s, "PutAccountDetails", func(d dataStore, in, _ document) error {
		details := document{}
		err := d.get("account", "details", &details)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		maps.Copy(details, in)
		return d.put("account", "details", details)
	})
}

func (s *Service) registerRESTTags() {
	for _, op := range []string{"TagResource", "UntagResource", "ListTagsForResource"} {
		restOp(s, op, func(d dataStore, in, out document) error {
			arn := stringField(in, "ResourceArn")
			a, err := awslocal.ParseARN(arn)
			if err != nil || a.Service != "ses" || a.Account != d.caller.Account || a.Region != d.caller.Region {
				return resourceMissing(missingREST, "resource", arn)
			}
			kind, name, _ := strings.Cut(a.Resource, "/")
			switch kind {
			case "identity":
				name = identityKey(name)
				var resource identity
				if err := require(d, kind, name, &resource, missingREST); err != nil {
					return err
				}
				return updateTags(d, kind, name, &resource.Tags, &resource, op, in, out)
			case "template":
				var resource storedTemplate
				if err := require(d, kind, name, &resource, missingREST); err != nil {
					return err
				}
				return updateTags(d, kind, name, &resource.Tags, &resource, op, in, out)
			case "configuration-set":
				kind = "configuration set"
				var resource configuration
				if err := require(d, kind, name, &resource, missingREST); err != nil {
					return err
				}
				return updateTags(d, kind, name, &resource.Tags, &resource, op, in, out)
			default:
				return resourceMissing(missingREST, "resource", arn)
			}
		})
	}
}

func updateTags(d dataStore, kind, name string, tags *[]resourceTag, resource any, op string, in, out document) error {
	if op == "ListTagsForResource" {
		out["Tags"] = append([]resourceTag{}, (*tags)...)
		return nil
	}
	values := map[string]string{}
	for _, tag := range *tags {
		values[tag.Key] = tag.Value
	}
	if op == "TagResource" {
		var added []resourceTag
		if err := convert(in["Tags"], &added); err != nil {
			return err
		}
		for _, tag := range added {
			values[tag.Key] = tag.Value
		}
	} else {
		var removed []string
		if err := convert(in["TagKeys"], &removed); err != nil {
			return err
		}
		for _, key := range removed {
			delete(values, key)
		}
	}
	*tags = make([]resourceTag, 0, len(values))
	for _, key := range slices.Sorted(maps.Keys(values)) {
		*tags = append(*tags, resourceTag{key, values[key]})
	}
	return d.put(kind, name, resource)
}
