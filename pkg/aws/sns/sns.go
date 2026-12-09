// Package sns emulates Amazon SNS (awsQuery): standard and FIFO topics,
// subscriptions with filter policies, and delivery to SQS queues, Lambda
// functions, Firehose streams and HTTP(S) endpoints.
//
// Topics and subscriptions are SQLite rows per account. Resources are
// addressed by ARN, and an ARN carries its account and region, so operations
// use those rather than the caller's: that's what lets an unsigned
// ConfirmSubscription or Unsubscribe link, which has no credentials, work.
//
// Publish delivers to every matching subscription before it answers. A
// delivery that fails is retried from Tick (three more attempts, 1, 2 and 4
// seconds apart on the injected clock), then goes to the subscription's
// RedrivePolicy queue if it has one.
package sns

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// XMLNS is SNS's awsQuery namespace.
const XMLNS = "http://sns.amazonaws.com/doc/2010-03-31/"

var steps = []string{
	`CREATE TABLE sns_topics (
		region TEXT NOT NULL,
		name TEXT NOT NULL,
		attrs TEXT NOT NULL,
		tags TEXT NOT NULL,
		created INTEGER NOT NULL,
		seq INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (region, name)
	)`,
	`CREATE TABLE sns_subs (
		arn TEXT PRIMARY KEY,
		region TEXT NOT NULL,
		topic TEXT NOT NULL,
		protocol TEXT NOT NULL,
		endpoint TEXT NOT NULL,
		owner TEXT NOT NULL,
		confirmed INTEGER NOT NULL,
		token TEXT NOT NULL DEFAULT '',
		attrs TEXT NOT NULL,
		created INTEGER NOT NULL
	)`,
	`CREATE INDEX sns_subs_topic ON sns_subs (region, topic)`,
	`CREATE TABLE sns_dedup (
		region TEXT NOT NULL,
		topic TEXT NOT NULL,
		key TEXT NOT NULL,
		message_id TEXT NOT NULL,
		seq TEXT NOT NULL,
		expires INTEGER NOT NULL,
		PRIMARY KEY (region, topic, key)
	)`,
	`CREATE TABLE sns_retries (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		sub_arn TEXT NOT NULL,
		payload TEXT NOT NULL,
		attempts INTEGER NOT NULL,
		next_at INTEGER NOT NULL
	)`,
	awslocal.OutboxSchema("sns"), mobileSchema, sandboxSchema,
}

// Service is SNS.
type Service struct {
	metricSink awslocal.MetricSink
	awslocal.OutboxStore
	endpoint func() string
	stateDir string
	dbs      *awslocal.DBs
	targets  *awslocal.Targets
	client   *http.Client
	now      func() time.Time
	table    *protocol.Table
	sandbox  bool
	random   io.Reader
}

// Open opens SNS's state. targets delivers to queues, functions and
// streams; client sends to HTTP(S) subscriptions (nil is a client with a
// 10 second timeout).
func Open(stateDir string, targets *awslocal.Targets, now func() time.Time, client *http.Client) *Service {
	if now == nil {
		now = time.Now
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	s := &Service{stateDir: stateDir, dbs: awslocal.NewDBs(stateDir, "sns", steps), targets: targets, client: client, now: now, table: protocol.NewTable("sns")}
	s.OutboxStore = awslocal.OutboxStore{DBs: s.dbs, Service: "sns"}
	s.registerMobile()
	s.registerTopics()
	s.registerSubscriptions()
	s.registerPublish()
	return s
}

// Close closes the databases.
func (s *Service) Close() error { return s.dbs.Close() }

// Table is SNS's operations.
func (s *Service) Table() *protocol.Table { return s.table }

type baseKey struct{}

// Handler serves SNS over awsQuery. Links in messages (UnsubscribeURL,
// SubscribeURL) use the Host the request came to.
func (s *Service) Handler() http.Handler {
	h := protocol.QueryHandler(s.table, XMLNS)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), baseKey{}, scheme+"://"+r.Host)))
	})
}

// SetEndpoint supplies the edge URL for operations called through the console.
func (s *Service) SetEndpoint(endpoint func() string) { s.endpoint = endpoint }

func (s *Service) deliveryURL(ctx context.Context) string {
	if b, _ := ctx.Value(baseKey{}).(string); b != "" {
		return b
	}
	if s.endpoint != nil {
		if b := s.endpoint(); b != "" {
			return b
		}
	}
	return "http://localhost:4566"
}

func (s *Service) nowMs() int64 { return s.now().UnixMilli() }

func errNotFound(what string) *protocol.Error {
	return protocol.Errorf(http.StatusNotFound, "NotFound", "%s does not exist", what)
}

func errInvalid(format string, args ...any) *protocol.Error {
	return protocol.Errorf(http.StatusBadRequest, "InvalidParameter", "Invalid parameter: "+format, args...)
}

// topicRef names a topic. Topics are per account and region.
type topicRef struct{ account, region, name string }

func (r topicRef) arn() string { return awslocal.MakeARN("sns", r.region, r.account, r.name) }

func parseTopicARN(arn string) (topicRef, error) {
	a, err := awslocal.ParseARN(arn)
	if err != nil || a.Service != "sns" || a.Resource == "" || strings.Contains(a.Resource, ":") || !awslocal.ValidAccount(a.Account) {
		return topicRef{}, errInvalid("TopicArn")
	}
	return topicRef{a.Account, a.Region, a.Resource}, nil
}

type topic struct {
	ref     topicRef
	attrs   map[string]string
	tags    map[string]string
	created int64
	seq     int64
}

func (t *topic) fifo() bool { return strings.HasSuffix(t.ref.name, ".fifo") }

type querier interface {
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
}

func loadTopic(ctx context.Context, db querier, ref topicRef) (*topic, error) {
	t := &topic{ref: ref}
	var attrs, tags string
	err := db.QueryRowContext(ctx, `SELECT attrs, tags, created, seq FROM sns_topics WHERE region = ? AND name = ?`, ref.region, ref.name).
		Scan(&attrs, &tags, &t.created, &t.seq)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound("Topic")
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(attrs), &t.attrs); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(tags), &t.tags); err != nil {
		return nil, err
	}
	return t, nil
}

func (t *topic) save(ctx context.Context, tx *sql.Tx) error {
	attrs, _ := json.Marshal(t.attrs)
	tags, _ := json.Marshal(t.tags)
	_, err := tx.ExecContext(ctx, `UPDATE sns_topics SET attrs = ?, tags = ?, seq = ? WHERE region = ? AND name = ?`,
		string(attrs), string(tags), t.seq, t.ref.region, t.ref.name)
	return err
}

func (s *Service) inTx(ctx context.Context, account string, f func(tx *sql.Tx) error) error {
	db, err := s.dbs.For(account)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := f(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Service) inTopic(ctx context.Context, ref topicRef, f func(tx *sql.Tx, t *topic) error) error {
	return s.inTx(ctx, ref.account, func(tx *sql.Tx) error {
		t, err := loadTopic(ctx, tx, ref)
		if err != nil {
			return err
		}
		return f(tx, t)
	})
}

// emptyResult is the output of TagResource and UntagResource. AWS answers
// them with an empty <...Result/> element, which the SDKs expect, and the
// codec writes a result element only for an output that has a member, so it
// has one that's never set.
type emptyResult struct {
	Unused string `json:"Unused,omitempty"`
}

type (
	// Tag is a resource tag.
	Tag struct {
		Key   string `json:"Key"`
		Value string `json:"Value"`
	}
	createTopicIn struct {
		Name                 string            `json:"Name"`
		Attributes           map[string]string `json:"Attributes"`
		Tags                 []Tag             `json:"Tags"`
		DataProtectionPolicy string            `json:"DataProtectionPolicy"`
	}
	topicOut struct {
		TopicArn string `json:"TopicArn"`
	}
	topicIn struct {
		TopicArn string `json:"TopicArn"`
	}
	listTopicsIn struct {
		NextToken string `json:"NextToken"`
	}
	listTopicsOut struct {
		Topics    []topicOut `json:"Topics"`
		NextToken string     `json:"NextToken,omitempty"`
	}
	attrsOut struct {
		Attributes map[string]string `json:"Attributes"`
	}
	setAttrIn struct {
		TopicArn       string `json:"TopicArn"`
		AttributeName  string `json:"AttributeName"`
		AttributeValue string `json:"AttributeValue"`
	}
	tagResourceIn struct {
		ResourceArn string `json:"ResourceArn"`
		Tags        []Tag  `json:"Tags"`
	}
	untagResourceIn struct {
		ResourceArn string   `json:"ResourceArn"`
		TagKeys     []string `json:"TagKeys"`
	}
	listTagsIn struct {
		ResourceArn string `json:"ResourceArn"`
	}
	listTagsOut struct {
		Tags []Tag `json:"Tags"`
	}
)

func (s *Service) registerTopics() {
	t := s.table
	protocol.Register(t, "CreateTopic", s.createTopic)
	protocol.Register(t, "DeleteTopic", s.deleteTopic)
	protocol.Register(t, "ListTopics", s.listTopics)
	protocol.Register(t, "GetTopicAttributes", s.getTopicAttributes)
	protocol.Register(t, "SetTopicAttributes", s.setTopicAttributes)
	protocol.Register(t, "AddPermission", s.addPermission)
	protocol.Register(t, "RemovePermission", s.removePermission)
	protocol.Register(t, "TagResource", s.tagResource)
	protocol.Register(t, "UntagResource", s.untagResource)
	protocol.Register(t, "ListTagsForResource", s.listTagsForResource)
}

var (
	standardTopic = regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)
	fifoTopic     = regexp.MustCompile(`^[A-Za-z0-9_-]{1,251}\.fifo$`)
	feedbackAttr  = regexp.MustCompile(`^(Lambda|SQS|HTTP|HTTPS|Firehose|Application)(Success|Failure)Feedback(RoleArn|SampleRate)$`)
)

// Topic attributes a caller can set, and whether the value must be JSON.
var topicAttrs = map[string]bool{
	"DisplayName": false, "Policy": true, "DeliveryPolicy": true, "KmsMasterKeyId": false,
	"SignatureVersion": false, "TracingConfig": false, "ContentBasedDeduplication": false,
	"FifoThroughputScope": false, "ArchivePolicy": true, "BeginningArchiveTime": false, "FifoTopic": false,
}

// validateTopicAttr checks one attribute a caller sets on a topic.
func validateTopicAttr(name, value string, fifo bool) error {
	isJSON, known := topicAttrs[name]
	if !known && !feedbackAttr.MatchString(name) {
		return errInvalid("AttributeName")
	}
	if isJSON && value != "" {
		var v any
		if err := json.Unmarshal([]byte(value), &v); err != nil {
			return errInvalid("%s: failed to parse JSON. %v", name, err)
		}
	}
	switch name {
	case "ContentBasedDeduplication", "FifoThroughputScope":
		if !fifo {
			return errInvalid("%s is only valid for FIFO topics", name)
		}
	case "FifoTopic":
		if fifo != (strings.ToLower(value) == "true") {
			return errInvalid("Topic names ending in .fifo need the FifoTopic attribute set to true, and other names can't set it")
		}
	}
	return nil
}

func (s *Service) createTopic(ctx context.Context, in *createTopicIn) (*topicOut, error) {
	if in.Name == "" {
		return nil, errInvalid("Topic Name")
	}
	c := protocol.CallerFrom(ctx)
	ref := topicRef{c.Account, c.Region, in.Name}
	fifo := strings.HasSuffix(in.Name, ".fifo")
	if (fifo && !fifoTopic.MatchString(in.Name)) || (!fifo && !standardTopic.MatchString(in.Name)) {
		return nil, errInvalid("Topic Name")
	}
	if fifo && strings.ToLower(in.Attributes["FifoTopic"]) != "true" {
		return nil, errInvalid("Topic names ending in .fifo need the FifoTopic attribute set to true, and other names can't set it")
	}
	attrs := map[string]string{}
	for k, v := range in.Attributes {
		if err := validateTopicAttr(k, v, fifo); err != nil {
			return nil, err
		}
		if v != "" {
			attrs[k] = v
		}
	}
	tags, err := tagMap(in.Tags)
	if err != nil {
		return nil, err
	}
	err = s.inTx(ctx, c.Account, func(tx *sql.Tx) error {
		if existing, err := loadTopic(ctx, tx, ref); err == nil {
			for k, v := range attrs {
				if existing.attrs[k] != v {
					return errInvalid("Attributes: Topic already exists with different attributes")
				}
			}
			return nil
		}
		a, _ := json.Marshal(attrs)
		tg, _ := json.Marshal(tags)
		_, err := tx.ExecContext(ctx, `INSERT INTO sns_topics (region, name, attrs, tags, created) VALUES (?, ?, ?, ?, ?)`,
			ref.region, ref.name, string(a), string(tg), s.now().Unix())
		return err
	})
	if err != nil {
		return nil, err
	}
	return &topicOut{ref.arn()}, nil
}

func tagMap(tags []Tag) (map[string]string, error) {
	m := map[string]string{}
	for _, t := range tags {
		if t.Key == "" || len(t.Key) > 128 || len(t.Value) > 256 || strings.HasPrefix(strings.ToLower(t.Key), "aws:") {
			return nil, errInvalid("Tags: %q isn't a valid tag: keys are 1 to 128 characters and can't start with aws:, values up to 256 characters", t.Key)
		}
		m[t.Key] = t.Value
	}
	if len(m) > 50 {
		return nil, protocol.Errorf(http.StatusBadRequest, "TagLimitExceeded", "Could not complete request: tag quota of per resource exceeded")
	}
	return m, nil
}

func sortedTags(m map[string]string) []Tag {
	out := make([]Tag, 0, len(m))
	for k, v := range m {
		out = append(out, Tag{k, v})
	}
	slices.SortFunc(out, func(a, b Tag) int { return strings.Compare(a.Key, b.Key) })
	return out
}

func (s *Service) deleteTopic(ctx context.Context, in *topicIn) (*struct{}, error) {
	ref, err := parseTopicARN(in.TopicArn)
	if err != nil {
		return nil, err
	}
	// Deleting a topic that's already gone succeeds, as in AWS.
	return nil, s.inTx(ctx, ref.account, func(tx *sql.Tx) error {
		for _, q := range []string{
			`DELETE FROM sns_subs WHERE region = ? AND topic = ?`,
			`DELETE FROM sns_dedup WHERE region = ? AND topic = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, ref.region, ref.name); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM sns_topics WHERE region = ? AND name = ?`, ref.region, ref.name)
		return err
	})
}

const pageSize = 100

func (s *Service) listTopics(ctx context.Context, in *listTopicsIn) (*listTopicsOut, error) {
	c := protocol.CallerFrom(ctx)
	start := 0
	if in.NextToken != "" {
		n, err := strconv.Atoi(in.NextToken)
		if err != nil || n < 0 {
			return nil, errInvalid("NextToken")
		}
		start = n
	}
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT name FROM sns_topics WHERE region = ? ORDER BY name LIMIT ? OFFSET ?`, c.Region, pageSize+1, start)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &listTopicsOut{Topics: []topicOut{}}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		if len(out.Topics) == pageSize {
			out.NextToken = strconv.Itoa(start + pageSize)
			break
		}
		out.Topics = append(out.Topics, topicOut{topicRef{c.Account, c.Region, name}.arn()})
	}
	return out, rows.Err()
}

const defaultDeliveryPolicy = `{"http":{"defaultHealthyRetryPolicy":{"minDelayTarget":20,"maxDelayTarget":20,"numRetries":3,"numMaxDelayRetries":0,"numNoDelayRetries":0,"numMinDelayRetries":0,"backoffFunction":"linear"},"disableSubscriptionOverrides":false,"defaultRequestPolicy":{"headerContentType":"text/plain; charset=UTF-8"}}}`

func defaultTopicPolicy(arn, account string) string {
	doc := map[string]any{
		"Version": "2008-10-17", "Id": "__default_policy_ID",
		"Statement": []any{map[string]any{
			"Sid": "__default_statement_ID", "Effect": "Allow", "Principal": map[string]any{"AWS": "*"},
			"Action": []string{"SNS:GetTopicAttributes", "SNS:SetTopicAttributes", "SNS:AddPermission", "SNS:RemovePermission",
				"SNS:DeleteTopic", "SNS:Subscribe", "SNS:ListSubscriptionsByTopic", "SNS:Publish"},
			"Resource":  arn,
			"Condition": map[string]any{"StringEquals": map[string]string{"AWS:SourceOwner": account}},
		}},
	}
	b, _ := json.Marshal(doc)
	return string(b)
}

func (s *Service) getTopicAttributes(ctx context.Context, in *topicIn) (*attrsOut, error) {
	ref, err := parseTopicARN(in.TopicArn)
	if err != nil {
		return nil, err
	}
	out := &attrsOut{Attributes: map[string]string{}}
	err = s.inTopic(ctx, ref, func(tx *sql.Tx, t *topic) error {
		a := out.Attributes
		a["TopicArn"] = ref.arn()
		a["Owner"] = ref.account
		a["Policy"] = defaultTopicPolicy(ref.arn(), ref.account)
		a["EffectiveDeliveryPolicy"] = defaultDeliveryPolicy
		a["SignatureVersion"] = "1"
		a["TracingConfig"] = "PassThrough"
		if t.fifo() {
			a["FifoTopic"] = "true"
			a["ContentBasedDeduplication"] = "false"
		}
		for k, v := range t.attrs {
			a[k] = v
		}
		count := func(where string) string {
			var n int
			tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sns_subs WHERE region = ? AND topic = ? AND `+where, ref.region, ref.name).Scan(&n)
			return strconv.Itoa(n)
		}
		a["SubscriptionsConfirmed"] = count("confirmed = 1")
		a["SubscriptionsPending"] = count("confirmed = 0")
		a["SubscriptionsDeleted"] = "0"
		return nil
	})
	return out, err
}

func (s *Service) setTopicAttributes(ctx context.Context, in *setAttrIn) (*struct{}, error) {
	ref, err := parseTopicARN(in.TopicArn)
	if err != nil {
		return nil, err
	}
	if in.AttributeName == "" {
		return nil, errInvalid("AttributeName")
	}
	return nil, s.inTopic(ctx, ref, func(tx *sql.Tx, t *topic) error {
		if in.AttributeName == "FifoTopic" {
			return errInvalid("AttributeName: FifoTopic can't be changed after the topic is created")
		}
		if err := validateTopicAttr(in.AttributeName, in.AttributeValue, t.fifo()); err != nil {
			return err
		}
		if in.AttributeValue == "" {
			delete(t.attrs, in.AttributeName)
		} else {
			t.attrs[in.AttributeName] = in.AttributeValue
		}
		return t.save(ctx, tx)
	})
}

// resourceTopic resolves a TagResource ARN: only topics are taggable here.
func resourceTopic(arn string) (topicRef, error) {
	ref, err := parseTopicARN(arn)
	if err != nil {
		return topicRef{}, protocol.Errorf(http.StatusNotFound, "ResourceNotFound", "Resource does not exist")
	}
	return ref, nil
}

func asResourceNotFound(err error) error {
	var pe *protocol.Error
	if errors.As(err, &pe) && pe.Code == "NotFound" {
		return protocol.Errorf(http.StatusNotFound, "ResourceNotFound", "Resource does not exist")
	}
	return err
}

func (s *Service) tagResource(ctx context.Context, in *tagResourceIn) (*emptyResult, error) {
	ref, err := resourceTopic(in.ResourceArn)
	if err != nil {
		return nil, err
	}
	add, err := tagMap(in.Tags)
	if err != nil {
		return nil, err
	}
	if len(add) == 0 {
		return nil, errInvalid("Tags")
	}
	return nil, asResourceNotFound(s.inTopic(ctx, ref, func(tx *sql.Tx, t *topic) error {
		for k, v := range add {
			t.tags[k] = v
		}
		if len(t.tags) > 50 {
			return protocol.Errorf(http.StatusBadRequest, "TagLimitExceeded", "Could not complete request: tag quota of per resource exceeded")
		}
		return t.save(ctx, tx)
	}))
}

func (s *Service) untagResource(ctx context.Context, in *untagResourceIn) (*emptyResult, error) {
	ref, err := resourceTopic(in.ResourceArn)
	if err != nil {
		return nil, err
	}
	return nil, asResourceNotFound(s.inTopic(ctx, ref, func(tx *sql.Tx, t *topic) error {
		for _, k := range in.TagKeys {
			delete(t.tags, k)
		}
		return t.save(ctx, tx)
	}))
}

func (s *Service) listTagsForResource(ctx context.Context, in *listTagsIn) (*listTagsOut, error) {
	ref, err := resourceTopic(in.ResourceArn)
	if err != nil {
		return nil, err
	}
	out := &listTagsOut{Tags: []Tag{}}
	err = asResourceNotFound(s.inTopic(ctx, ref, func(tx *sql.Tx, t *topic) error {
		out.Tags = sortedTags(t.tags)
		return nil
	}))
	return out, err
}

func newID() string { return uuid.NewString() }

func (s *Service) SetMetricSink(sink awslocal.MetricSink) { s.metricSink = sink }
