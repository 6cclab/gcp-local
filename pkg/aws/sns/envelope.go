package sns

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// MessageAttr is a message attribute on Publish.
type MessageAttr struct {
	DataType    string `json:"DataType"`
	StringValue string `json:"StringValue,omitempty"`
	BinaryValue []byte `json:"BinaryValue,omitempty"`
}

const maxMessageBytes = 262144

var attrNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,256}$`)

// validateAttrs applies SNS's limits to message attributes: ten at most,
// named with letters, numerals, underscore, hyphen and period (not starting
// or ending with a period, or starting with AWS. or Amazon.), of type
// String, String.Array, Number or Binary, with a value.
func validateAttrs(attrs map[string]MessageAttr) error {
	if len(attrs) > 10 {
		return errInvalid("MessageAttributes: a message can have at most 10 attributes")
	}
	for name, a := range attrs {
		lower := strings.ToLower(name)
		if !attrNamePattern.MatchString(name) || strings.HasPrefix(lower, "aws.") || strings.HasPrefix(lower, "amazon.") ||
			strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") || strings.Contains(name, "..") {
			return errInvalid("MessageAttributes: attribute name %q isn't valid: use letters, numerals, underscores, hyphens and periods, and don't start with AWS. or Amazon.", name)
		}
		base, _, _ := strings.Cut(a.DataType, ".")
		switch base {
		case "String":
			if a.StringValue == "" {
				return errInvalid("MessageAttributes: attribute %q of type String needs a non-empty value", name)
			}
			if a.DataType == "String.Array" {
				var list []any
				if err := json.Unmarshal([]byte(a.StringValue), &list); err != nil {
					return errInvalid("MessageAttributes: attribute %q of type String.Array needs a JSON array", name)
				}
			}
		case "Number":
			if _, err := strconv.ParseFloat(a.StringValue, 64); err != nil {
				return errInvalid("MessageAttributes: attribute %q of type Number needs a number", name)
			}
		case "Binary":
			if len(a.BinaryValue) == 0 {
				return errInvalid("MessageAttributes: attribute %q of type Binary needs a non-empty value", name)
			}
		default:
			return errInvalid("MessageAttributes: attribute %q has the type %q, which isn't String, String.Array, Number or Binary", name, a.DataType)
		}
	}
	return nil
}

// validateSubject allows up to 100 printable ASCII characters, with no
// leading or trailing space or control characters.
func validateSubject(s string) error {
	if len(s) > 100 {
		return errInvalid("Subject: Subject must be less than 100 characters")
	}
	for _, r := range s {
		if r < 0x20 || r > 0x7e {
			return errInvalid("Subject: Subject must be ASCII text that begins with a letter, number, or punctuation mark; must not include line breaks or control characters; and must be less than 100 characters long")
		}
	}
	if strings.HasPrefix(s, " ") {
		return errInvalid("Subject: Subject must begin with a letter, number, or punctuation mark")
	}
	return nil
}

// messageForProtocol picks the text one subscription gets. With
// MessageStructure json the message is an object keyed by protocol, with a
// required "default" for the rest.
func messageForProtocol(message, structure, protocol string) (string, error) {
	if structure != "json" {
		return message, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(message), &m); err != nil {
		return "", errInvalid("Message Structure - JSON message body failed to parse")
	}
	pick := func(k string) (string, bool) {
		s, ok := m[k].(string)
		return s, ok
	}
	if s, ok := pick(protocol); ok {
		return s, nil
	}
	if s, ok := pick("default"); ok {
		return s, nil
	}
	return "", errInvalid("Message Structure - No default entry in JSON message body")
}

func validateStructure(message, structure string) error {
	if structure == "" {
		return nil
	}
	if structure != "json" {
		return errInvalid("MessageStructure")
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(message), &m); err != nil {
		return errInvalid("Message Structure - JSON message body failed to parse")
	}
	if _, ok := m["default"].(string); !ok {
		return errInvalid("Message Structure - No default entry in JSON message body")
	}
	for k, v := range m {
		if _, ok := v.(string); !ok {
			return errInvalid("Message Structure - the %q entry must be a string", k)
		}
	}
	return nil
}

func filterAttrs(attrs map[string]MessageAttr) map[string]Attribute {
	out := make(map[string]Attribute, len(attrs))
	for k, a := range attrs {
		v := a.StringValue
		if strings.HasPrefix(a.DataType, "Binary") {
			v = base64.StdEncoding.EncodeToString(a.BinaryValue)
		}
		out[k] = Attribute{Type: a.DataType, Value: v}
	}
	return out
}

type envelopeAttr struct {
	Type  string
	Value string
}

func envelopeAttrs(attrs map[string]MessageAttr) map[string]envelopeAttr {
	if len(attrs) == 0 {
		return nil
	}
	out := make(map[string]envelopeAttr, len(attrs))
	for k, a := range attrs {
		v := a.StringValue
		if strings.HasPrefix(a.DataType, "Binary") {
			v = base64.StdEncoding.EncodeToString(a.BinaryValue)
		}
		out[k] = envelopeAttr{a.DataType, v}
	}
	return out
}

func timestamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// fakeSignature is a stand-in for SNS's RSA signature: aws-local has no
// signing certificate to publish, so receivers that verify signatures can't
// verify these. The value is stable per message.
func fakeSignature(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func signingCertURL(region string) string {
	return "https://sns." + region + ".amazonaws.com/SimpleNotificationService-0000000000000000000000.pem"
}

// notification is what a subscription's delivery is made from.
type notification struct {
	MessageID string
	TopicARN  string
	Subject   string
	Message   string
	Timestamp time.Time
	Attrs     map[string]MessageAttr
}

// notificationEnvelope is the JSON SNS sends for a Notification, in AWS's
// field order.
func notificationEnvelope(n notification, region, subARN, base string) []byte {
	type envelope struct {
		Type              string
		MessageId         string
		TopicArn          string
		Subject           string `json:",omitempty"`
		Message           string
		Timestamp         string
		SignatureVersion  string
		Signature         string
		SigningCertURL    string
		UnsubscribeURL    string
		MessageAttributes map[string]envelopeAttr `json:",omitempty"`
	}
	e := envelope{
		Type: "Notification", MessageId: n.MessageID, TopicArn: n.TopicARN, Subject: n.Subject, Message: n.Message,
		Timestamp: timestamp(n.Timestamp), SignatureVersion: "1", Signature: fakeSignature(n.MessageID, n.Message),
		SigningCertURL: signingCertURL(region), UnsubscribeURL: base + "/?Action=Unsubscribe&SubscriptionArn=" + url.QueryEscape(subARN),
		MessageAttributes: envelopeAttrs(n.Attrs),
	}
	b, _ := json.MarshalIndent(e, "", "  ")
	return b
}

// lambdaEvent is the event Lambda gets for an SNS invocation.
func lambdaEvent(n notification, region, subARN, base string) []byte {
	type record struct {
		EventSource          string
		EventVersion         string
		EventSubscriptionArn string
		Sns                  struct {
			Type              string
			MessageId         string
			TopicArn          string
			Subject           *string
			Message           string
			Timestamp         string
			SignatureVersion  string
			Signature         string
			SigningCertUrl    string
			UnsubscribeUrl    string
			MessageAttributes map[string]envelopeAttr
		}
	}
	r := record{EventSource: "aws:sns", EventVersion: "1.0", EventSubscriptionArn: subARN}
	r.Sns.Type, r.Sns.MessageId, r.Sns.TopicArn, r.Sns.Message = "Notification", n.MessageID, n.TopicARN, n.Message
	if n.Subject != "" {
		r.Sns.Subject = &n.Subject
	}
	r.Sns.Timestamp, r.Sns.SignatureVersion, r.Sns.Signature = timestamp(n.Timestamp), "1", fakeSignature(n.MessageID, n.Message)
	r.Sns.SigningCertUrl = signingCertURL(region)
	r.Sns.UnsubscribeUrl = base + "/?Action=Unsubscribe&SubscriptionArn=" + url.QueryEscape(subARN)
	r.Sns.MessageAttributes = envelopeAttrs(n.Attrs)
	if r.Sns.MessageAttributes == nil {
		r.Sns.MessageAttributes = map[string]envelopeAttr{}
	}
	b, _ := json.Marshal(map[string]any{"Records": []record{r}})
	return b
}

func confirmationURL(base, topicARN, token string) string {
	return base + "/?Action=ConfirmSubscription&TopicArn=" + url.QueryEscape(topicARN) + "&Token=" + token
}

// confirmationEnvelope is the message an endpoint gets to confirm a subscription.
func confirmationEnvelope(messageID, token, topicARN, region, base string, at time.Time) []byte {
	subscribeURL := confirmationURL(base, topicARN, token)
	msg := "You have chosen to subscribe to the topic " + topicARN + ".\nTo confirm the subscription, visit the SubscribeURL included in this message."
	b, _ := json.MarshalIndent(struct {
		Type             string
		MessageId        string
		Token            string
		TopicArn         string
		Message          string
		SubscribeURL     string
		Timestamp        string
		SignatureVersion string
		Signature        string
		SigningCertURL   string
	}{"SubscriptionConfirmation", messageID, token, topicARN, msg, subscribeURL, timestamp(at), "1", fakeSignature(messageID, msg), signingCertURL(region)}, "", "  ")
	return b
}

// rawAttrs are a message's attributes as plain strings, for raw delivery to
// a queue, which has no way to carry their types.
func rawAttrs(attrs map[string]MessageAttr) map[string]string {
	out := map[string]string{}
	names := make([]string, 0, len(attrs))
	for k := range attrs {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		a := attrs[k]
		if strings.HasPrefix(a.DataType, "Binary") {
			out[k] = base64.StdEncoding.EncodeToString(a.BinaryValue)
		} else {
			out[k] = a.StringValue
		}
	}
	return out
}

// contentDedup is the deduplication id of a message on a topic with
// content-based deduplication: the SHA-256 of the message.
func contentDedup(message string) string {
	sum := sha256.Sum256([]byte(message))
	return hex.EncodeToString(sum[:])
}

func fmtSeq(n int64) string { return fmt.Sprintf("%018d", 10000000000000000+n) }
