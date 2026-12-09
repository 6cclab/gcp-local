package sns

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"reflect"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type (
	subscribeIn struct {
		TopicArn              string            `json:"TopicArn"`
		Protocol              string            `json:"Protocol"`
		Endpoint              string            `json:"Endpoint"`
		Attributes            map[string]string `json:"Attributes"`
		ReturnSubscriptionArn bool              `json:"ReturnSubscriptionArn"`
	}
	subscribeOut struct {
		SubscriptionArn string `json:"SubscriptionArn"`
	}
	confirmIn struct {
		TopicArn                  string `json:"TopicArn"`
		Token                     string `json:"Token"`
		AuthenticateOnUnsubscribe string `json:"AuthenticateOnUnsubscribe"`
	}
	subscriptionIn struct {
		SubscriptionArn string `json:"SubscriptionArn"`
	}
	subscription struct {
		SubscriptionArn string `json:"SubscriptionArn"`
		Owner           string `json:"Owner"`
		Protocol        string `json:"Protocol"`
		Endpoint        string `json:"Endpoint"`
		TopicArn        string `json:"TopicArn"`
	}
	listSubsIn struct {
		NextToken string `json:"NextToken"`
	}
	listSubsByTopicIn struct {
		TopicArn  string `json:"TopicArn"`
		NextToken string `json:"NextToken"`
	}
	listSubsOut struct {
		Subscriptions []subscription `json:"Subscriptions"`
		NextToken     string         `json:"NextToken,omitempty"`
	}
	setSubAttrIn struct {
		SubscriptionArn string `json:"SubscriptionArn"`
		AttributeName   string `json:"AttributeName"`
		AttributeValue  string `json:"AttributeValue"`
	}
)

func (s *Service) registerSubscriptions() {
	t := s.table
	protocol.Register(t, "Subscribe", s.subscribe)
	protocol.Register(t, "ConfirmSubscription", s.confirmSubscription)
	protocol.Register(t, "Unsubscribe", s.unsubscribe)
	protocol.Register(t, "ListSubscriptions", s.listSubscriptions)
	protocol.Register(t, "ListSubscriptionsByTopic", s.listSubscriptionsByTopic)
	protocol.Register(t, "GetSubscriptionAttributes", s.getSubscriptionAttributes)
	protocol.Register(t, "SetSubscriptionAttributes", s.setSubscriptionAttributes)
}

// sub is a subscription row.
type sub struct {
	arn, region, topic, protocol, endpoint, owner, token string
	confirmed                                            bool
	attrs                                                map[string]string
}

func (u *sub) topicARN(account string) string {
	return topicRef{account, u.region, u.topic}.arn()
}

const subCols = `arn, region, topic, protocol, endpoint, owner, confirmed, token, attrs`

func scanSubs(rows *sql.Rows) ([]*sub, error) {
	defer rows.Close()
	var out []*sub
	for rows.Next() {
		u := &sub{}
		var attrs string
		var confirmed int
		if err := rows.Scan(&u.arn, &u.region, &u.topic, &u.protocol, &u.endpoint, &u.owner, &confirmed, &u.token, &attrs); err != nil {
			return nil, err
		}
		u.confirmed = confirmed == 1
		if err := json.Unmarshal([]byte(attrs), &u.attrs); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// SubscriptionARN is the ARN of a topic's subscription for a protocol and
// endpoint. AWS picks a random id; aws-local derives it from the three, so a
// subscription keeps its ARN when it's recreated, and Terraform examples can
// import it by a known ARN.
func SubscriptionARN(topicARN, protocol, endpoint string) string {
	return topicARN + ":" + uuid.NewSHA1(uuid.NameSpaceURL, []byte(topicARN+"|"+protocol+"|"+endpoint)).String()
}

// parseSubARN returns the topic a subscription ARN belongs to.
func parseSubARN(arn string) (topicRef, error) {
	a, err := awslocal.ParseARN(arn)
	name, id, ok := strings.Cut(a.Resource, ":")
	if err != nil || a.Service != "sns" || !ok || id == "" || !awslocal.ValidAccount(a.Account) {
		return topicRef{}, errInvalid("SubscriptionArn")
	}
	return topicRef{a.Account, a.Region, name}, nil
}

func loadSub(ctx context.Context, db querier, arn string) (*sub, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+subCols+` FROM sns_subs WHERE arn = ?`, arn)
	if err != nil {
		return nil, err
	}
	subs, err := scanSubs(rows)
	if err != nil {
		return nil, err
	}
	if len(subs) == 0 {
		return nil, errNotFound("Subscription")
	}
	return subs[0], nil
}

// Protocols SNS accepts, and the ones that need the endpoint to confirm.
var (
	protocols       = []string{"http", "https", "email", "email-json", "sms", "sqs", "application", "lambda", "firehose"}
	needsConfirming = map[string]bool{"http": true, "https": true, "email": true, "email-json": true}
)

func validateEndpoint(proto, endpoint string) error {
	known := false
	for _, p := range protocols {
		known = known || p == proto
	}
	if !known {
		return errInvalid("Amazon SNS does not support this protocol string: %s", proto)
	}
	if endpoint == "" {
		return errInvalid("Endpoint")
	}
	switch proto {
	case "http", "https":
		u, err := url.Parse(endpoint)
		if err != nil || u.Scheme != proto || u.Host == "" {
			return errInvalid("Endpoint: Endpoint must match the specified protocol")
		}
	case "email", "email-json":
		if !strings.Contains(endpoint, "@") {
			return errInvalid("Email address")
		}
	case "sms":
		if !phonePattern.MatchString(endpoint) {
			return errInvalid("Invalid SMS endpoint: %s", endpoint)
		}
	case "application":
		_, err := mobileARN(endpoint, "endpoint")
		return err
	case "sqs", "lambda", "firehose":
		want := map[string]string{"sqs": "sqs", "lambda": "lambda", "firehose": "firehose"}[proto]
		if a, err := awslocal.ParseARN(endpoint); err != nil || a.Service != want {
			return errInvalid("Endpoint: Endpoint must be a valid %s ARN", strings.ToUpper(proto[:1])+proto[1:])
		}
	}
	return nil
}

var subAttrNames = []string{"RawMessageDelivery", "FilterPolicy", "FilterPolicyScope", "RedrivePolicy", "DeliveryPolicy", "SubscriptionRoleArn"}

// validateSubAttrs checks a subscription's complete attribute set.
func validateSubAttrs(attrs map[string]string) error {
	for name, v := range attrs {
		known := false
		for _, n := range subAttrNames {
			known = known || n == name
		}
		if !known {
			return errInvalid("AttributeName")
		}
		switch name {
		case "RawMessageDelivery":
			if v != "true" && v != "false" {
				return errInvalid("RawMessageDelivery: must be true or false")
			}
		case "FilterPolicyScope":
			if v != ScopeAttributes && v != ScopeBody {
				return errInvalid("FilterPolicyScope: Invalid value [%s]. Please use either MessageBody or MessageAttributes", v)
			}
		case "RedrivePolicy":
			if _, err := redriveTarget(v); err != nil {
				return errInvalid("RedrivePolicy: %v", err)
			}
		case "DeliveryPolicy":
			var m map[string]any
			if err := json.Unmarshal([]byte(v), &m); err != nil {
				return errInvalid("DeliveryPolicy: failed to parse JSON. %v", err)
			}
		}
	}
	if fp := attrs["FilterPolicy"]; fp != "" {
		scope := attrs["FilterPolicyScope"]
		if scope == "" {
			scope = ScopeAttributes
		}
		if err := ValidateFilterPolicy(fp, scope); err != nil {
			return errInvalid("%v", err)
		}
	}
	return nil
}

// redriveTarget reads the queue ARN of a subscription's RedrivePolicy.
func redriveTarget(policy string) (string, error) {
	var p struct {
		Target string `json:"deadLetterTargetArn"`
	}
	if err := json.Unmarshal([]byte(policy), &p); err != nil {
		return "", errors.New("failed to parse JSON")
	}
	if a, err := awslocal.ParseARN(p.Target); err != nil || a.Service != "sqs" {
		return "", errors.New("deadLetterTargetArn must be the ARN of an SQS queue")
	}
	return p.Target, nil
}

func (s *Service) subscribe(ctx context.Context, in *subscribeIn) (*subscribeOut, error) {
	ref, err := parseTopicARN(in.TopicArn)
	if err != nil {
		return nil, err
	}
	if err := validateEndpoint(in.Protocol, in.Endpoint); err != nil {
		return nil, err
	}
	attrs := map[string]string{}
	for k, v := range in.Attributes {
		if v != "" {
			attrs[k] = v
		}
	}
	if err := validateSubAttrs(attrs); err != nil {
		return nil, err
	}
	owner := protocol.CallerFrom(ctx).Account
	base := s.deliveryURL(ctx)
	var u *sub
	created := false
	err = s.inTopic(ctx, ref, func(tx *sql.Tx, t *topic) error {
		if in.Protocol == "sqs" {
			queue, _ := awslocal.ParseARN(in.Endpoint)
			if strings.HasSuffix(queue.Resource, ".fifo") != t.fifo() {
				if t.fifo() {
					return errInvalid("Endpoint Reason: Please use FIFO SQS queue")
				}
				return errInvalid("Endpoint Reason: FIFO SQS Queues can not be subscribed to standard SNS topics")
			}
		}
		rows, err := tx.QueryContext(ctx, `SELECT `+subCols+` FROM sns_subs WHERE region = ? AND topic = ? AND protocol = ? AND endpoint = ?`,
			ref.region, ref.name, in.Protocol, in.Endpoint)
		if err != nil {
			return err
		}
		existing, err := scanSubs(rows)
		if err != nil {
			return err
		}
		if len(existing) > 0 {
			u = existing[0]
			if !reflect.DeepEqual(nonEmpty(u.attrs), nonEmpty(attrs)) && len(attrs) > 0 {
				return errInvalid("Subscription already exists with different attributes")
			}
			return nil
		}
		u = &sub{arn: SubscriptionARN(ref.arn(), in.Protocol, in.Endpoint), region: ref.region, topic: ref.name, protocol: in.Protocol, endpoint: in.Endpoint,
			owner: owner, confirmed: !needsConfirming[in.Protocol], attrs: attrs}
		if !u.confirmed {
			u.token = newToken()
		}
		created = true
		raw, _ := json.Marshal(attrs)
		confirmed := 0
		if u.confirmed {
			confirmed = 1
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO sns_subs (`+subCols+`, created) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			u.arn, u.region, u.topic, u.protocol, u.endpoint, u.owner, confirmed, u.token, string(raw), s.now().Unix())
		if err != nil {
			return err
		}
		if u.protocol == "email" || u.protocol == "email-json" {
			return s.recordConfirmation(ctx, tx, u, ref, base)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if created && (u.protocol == "http" || u.protocol == "https") {
		id := newID()
		p := retryPayload{Kind: "SubscriptionConfirmation", TopicARN: ref.arn(), MessageID: id,
			Body: string(confirmationEnvelope(id, u.token, ref.arn(), ref.region, base, s.now()))}
		if err := s.deliver(ctx, u, p); err != nil {
			s.scheduleRetry(ctx, u, p)
		}
	}
	if !u.confirmed && !in.ReturnSubscriptionArn {
		return &subscribeOut{"pending confirmation"}, nil
	}
	return &subscribeOut{u.arn}, nil
}

// newToken is a confirmation token. It's hex, since it travels in the query
// string of the SubscribeURL.
func newToken() string {
	return strings.ReplaceAll(newID()+newID(), "-", "")
}

func nonEmpty(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		if v != "" {
			out[k] = v
		}
	}
	return out
}

func (s *Service) confirmSubscription(ctx context.Context, in *confirmIn) (*subscribeOut, error) {
	ref, err := parseTopicARN(in.TopicArn)
	if err != nil {
		return nil, err
	}
	if in.Token == "" {
		return nil, errInvalid("Token")
	}
	var arn string
	err = s.inTopic(ctx, ref, func(tx *sql.Tx, t *topic) error {
		rows, err := tx.QueryContext(ctx, `SELECT `+subCols+` FROM sns_subs WHERE region = ? AND topic = ? AND token = ?`, ref.region, ref.name, in.Token)
		if err != nil {
			return err
		}
		found, err := scanSubs(rows)
		if err != nil {
			return err
		}
		if len(found) == 0 {
			return errInvalid("Token")
		}
		arn = found[0].arn
		_, err = tx.ExecContext(ctx, `UPDATE sns_subs SET confirmed = 1 WHERE arn = ?`, arn)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &subscribeOut{arn}, nil
}

func (s *Service) unsubscribe(ctx context.Context, in *subscriptionIn) (*struct{}, error) {
	ref, err := parseSubARN(in.SubscriptionArn)
	if err != nil {
		return nil, err
	}
	return nil, s.inTx(ctx, ref.account, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM sns_subs WHERE arn = ?`, in.SubscriptionArn)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return errNotFound("Subscription")
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM sns_retries WHERE sub_arn = ?`, in.SubscriptionArn)
		return err
	})
}

func toSubscription(account string, u *sub) subscription {
	arn := u.arn
	if !u.confirmed {
		arn = "PendingConfirmation"
	}
	return subscription{SubscriptionArn: arn, Owner: u.owner, Protocol: u.protocol, Endpoint: u.endpoint, TopicArn: u.topicARN(account)}
}

func offset(token string) (int, error) {
	if token == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(token)
	if err != nil || n < 0 {
		return 0, errInvalid("NextToken")
	}
	return n, nil
}

func (s *Service) listSubs(ctx context.Context, account, where string, args []any, token string) (*listSubsOut, error) {
	start, err := offset(token)
	if err != nil {
		return nil, err
	}
	db, err := s.dbs.For(account)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT `+subCols+` FROM sns_subs WHERE `+where+` ORDER BY created, arn LIMIT ? OFFSET ?`,
		append(args, pageSize+1, start)...)
	if err != nil {
		return nil, err
	}
	subs, err := scanSubs(rows)
	if err != nil {
		return nil, err
	}
	out := &listSubsOut{Subscriptions: []subscription{}}
	if len(subs) > pageSize {
		subs = subs[:pageSize]
		out.NextToken = strconv.Itoa(start + pageSize)
	}
	for _, u := range subs {
		out.Subscriptions = append(out.Subscriptions, toSubscription(account, u))
	}
	return out, nil
}

func (s *Service) listSubscriptions(ctx context.Context, in *listSubsIn) (*listSubsOut, error) {
	c := protocol.CallerFrom(ctx)
	return s.listSubs(ctx, c.Account, `region = ?`, []any{c.Region}, in.NextToken)
}

func (s *Service) listSubscriptionsByTopic(ctx context.Context, in *listSubsByTopicIn) (*listSubsOut, error) {
	ref, err := parseTopicARN(in.TopicArn)
	if err != nil {
		return nil, err
	}
	db, err := s.dbs.For(ref.account)
	if err != nil {
		return nil, err
	}
	if _, err := loadTopic(ctx, db, ref); err != nil {
		return nil, err
	}
	return s.listSubs(ctx, ref.account, `region = ? AND topic = ?`, []any{ref.region, ref.name}, in.NextToken)
}

func (s *Service) getSubscriptionAttributes(ctx context.Context, in *subscriptionIn) (*attrsOut, error) {
	ref, err := parseSubARN(in.SubscriptionArn)
	if err != nil {
		return nil, err
	}
	db, err := s.dbs.For(ref.account)
	if err != nil {
		return nil, err
	}
	u, err := loadSub(ctx, db, in.SubscriptionArn)
	if err != nil {
		return nil, err
	}
	a := map[string]string{
		"SubscriptionArn": u.arn, "TopicArn": ref.arn(), "Owner": u.owner, "Protocol": u.protocol, "Endpoint": u.endpoint,
		"PendingConfirmation": strconv.FormatBool(!u.confirmed), "ConfirmationWasAuthenticated": "false",
		"RawMessageDelivery": "false",
	}
	for k, v := range u.attrs {
		a[k] = v
	}
	if a["FilterPolicy"] != "" && a["FilterPolicyScope"] == "" {
		a["FilterPolicyScope"] = ScopeAttributes
	}
	return &attrsOut{a}, nil
}

func (s *Service) setSubscriptionAttributes(ctx context.Context, in *setSubAttrIn) (*struct{}, error) {
	ref, err := parseSubARN(in.SubscriptionArn)
	if err != nil {
		return nil, err
	}
	if in.AttributeName == "" {
		return nil, errInvalid("AttributeName")
	}
	return nil, s.inTx(ctx, ref.account, func(tx *sql.Tx) error {
		u, err := loadSub(ctx, tx, in.SubscriptionArn)
		if err != nil {
			return err
		}
		if in.AttributeValue == "" {
			delete(u.attrs, in.AttributeName)
		} else {
			u.attrs[in.AttributeName] = in.AttributeValue
		}
		if err := validateSubAttrs(u.attrs); err != nil {
			return err
		}
		raw, _ := json.Marshal(u.attrs)
		_, err = tx.ExecContext(ctx, `UPDATE sns_subs SET attrs = ? WHERE arn = ?`, string(raw), u.arn)
		return err
	})
}
