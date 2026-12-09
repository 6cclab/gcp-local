package sqs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// awsQuery member names differ from the JSON ones in a few shapes: maps are
// flattened lists of Name/Value pairs, tags are Key/Value pairs.
type (
	createQueueIn struct {
		QueueName  string            `json:"QueueName"`
		Attributes map[string]string `json:"Attributes" query:"Attribute,flat,key=Name,value=Value"`
		Tags       map[string]string `json:"tags" query:"Tag,flat,key=Key,value=Value"`
	}
	queueURLOut struct {
		QueueUrl string `json:"QueueUrl"`
	}
	getQueueURLIn struct {
		QueueName              string `json:"QueueName"`
		QueueOwnerAWSAccountId string `json:"QueueOwnerAWSAccountId"`
	}
	listQueuesIn struct {
		QueueNamePrefix string `json:"QueueNamePrefix"`
		NextToken       string `json:"NextToken"`
		MaxResults      *int   `json:"MaxResults"`
	}
	listQueuesOut struct {
		QueueUrls []string `json:"QueueUrls,omitempty" query:"QueueUrl,flat"`
		NextToken string   `json:"NextToken,omitempty"`
	}
	queueIn struct {
		QueueUrl string `json:"QueueUrl"`
	}
	getAttrsIn struct {
		QueueUrl       string   `json:"QueueUrl"`
		AttributeNames []string `json:"AttributeNames" query:"AttributeName,flat"`
	}
	getAttrsOut struct {
		Attributes map[string]string `json:"Attributes,omitempty" query:"Attribute,flat,key=Name,value=Value"`
	}
	setAttrsIn struct {
		QueueUrl   string            `json:"QueueUrl"`
		Attributes map[string]string `json:"Attributes" query:"Attribute,flat,key=Name,value=Value"`
	}
	tagQueueIn struct {
		QueueUrl string            `json:"QueueUrl"`
		Tags     map[string]string `json:"Tags" query:"Tag,flat,key=Key,value=Value"`
	}
	untagQueueIn struct {
		QueueUrl string   `json:"QueueUrl"`
		TagKeys  []string `json:"TagKeys" query:"TagKey,flat"`
	}
	listTagsOut struct {
		Tags map[string]string `json:"Tags,omitempty" query:"Tag,flat,key=Key,value=Value"`
	}
	listDLQIn struct {
		QueueUrl   string `json:"QueueUrl"`
		NextToken  string `json:"NextToken"`
		MaxResults *int   `json:"MaxResults"`
	}
	listDLQOut struct {
		QueueUrls []string `json:"queueUrls,omitempty" query:"QueueUrl,flat"`
		NextToken string   `json:"NextToken,omitempty"`
	}
	addPermissionIn struct {
		QueueUrl      string   `json:"QueueUrl"`
		Label         string   `json:"Label"`
		AWSAccountIds []string `json:"AWSAccountIds" query:"AWSAccountId,flat"`
		Actions       []string `json:"Actions" query:"ActionName,flat"`
	}
	removePermissionIn struct {
		QueueUrl string `json:"QueueUrl"`
		Label    string `json:"Label"`
	}
)

func (s *Service) registerQueues() {
	t := s.table
	protocol.Register(t, "CreateQueue", s.createQueue)
	protocol.Register(t, "GetQueueUrl", s.getQueueURL)
	protocol.Register(t, "ListQueues", s.listQueues)
	protocol.Register(t, "DeleteQueue", s.deleteQueue)
	protocol.Register(t, "GetQueueAttributes", s.getQueueAttributes)
	protocol.Register(t, "SetQueueAttributes", s.setQueueAttributes)
	protocol.Register(t, "TagQueue", s.tagQueue)
	protocol.Register(t, "UntagQueue", s.untagQueue)
	protocol.Register(t, "ListQueueTags", s.listQueueTags)
	protocol.Register(t, "ListDeadLetterSourceQueues", s.listDeadLetterSourceQueues)
	protocol.Register(t, "AddPermission", s.addPermission)
	protocol.Register(t, "RemovePermission", s.removePermission)
}

func validateTags(tags map[string]string) error {
	for k, v := range tags {
		if k == "" || len(k) > 128 || len(v) > 256 || strings.HasPrefix(strings.ToLower(k), "aws:") {
			return errInvalidParam("Tag %q is invalid: keys are 1 to 128 characters and can't start with aws:, values up to 256 characters.", k)
		}
	}
	return nil
}

func (s *Service) createQueue(ctx context.Context, in *createQueueIn) (*queueURLOut, error) {
	if in.QueueName == "" {
		return nil, errMissing("QueueName")
	}
	c := protocol.CallerFrom(ctx)
	ref := queueRef{c.Account, c.Region, in.QueueName}
	fifo := strings.HasSuffix(in.QueueName, ".fifo")
	if err := validQueueName(in.QueueName, fifo); err != nil {
		return nil, err
	}
	if fifo && strings.ToLower(in.Attributes["FifoQueue"]) != "true" {
		return nil, errInvalidParam("The name of a FIFO queue can only include alphanumeric characters, hyphens, or underscores, must end with .fifo suffix and be 1 to 80 in length. A queue with the .fifo suffix needs the FifoQueue attribute set to true.")
	}
	if err := validateQueueAttrs(in.Attributes, fifo); err != nil {
		return nil, err
	}
	if len(in.Tags) > 50 {
		return nil, errInvalidParam("Too many tags: a queue can have at most 50.")
	}
	if err := validateTags(in.Tags); err != nil {
		return nil, err
	}
	now := s.now().Unix()
	err := s.inTx(ctx, c.Account, func(tx *sql.Tx) error {
		if existing, err := loadQueue(ctx, tx, ref); err == nil {
			if diff := attrDiff(existing.attrs, in.Attributes, fifo); diff != "" {
				return qerr("QueueNameExists", "QueueAlreadyExists", "A queue already exists with the same name and a different value for attribute %s", diff)
			}
			return nil
		} else if !isNoQueue(err) {
			return err
		}
		if err := s.checkRedrive(ctx, tx, ref, in.Attributes["RedrivePolicy"]); err != nil {
			return err
		}
		attrs := map[string]string{}
		for k, v := range in.Attributes {
			if v != "" {
				attrs[k] = v
			}
		}
		tags := in.Tags
		if tags == nil {
			tags = map[string]string{}
		}
		a, _ := json.Marshal(attrs)
		tg, _ := json.Marshal(tags)
		_, err := tx.ExecContext(ctx, `INSERT INTO sqs_queues (region, name, attrs, tags, created, modified) VALUES (?, ?, ?, ?, ?, ?)`,
			ref.region, ref.name, string(a), string(tg), now, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &queueURLOut{s.queueURL(ctx, ref)}, nil
}

func isNoQueue(err error) bool {
	var e *protocol.Error
	return errors.As(err, &e) && e.Code == "QueueDoesNotExist"
}

// checkRedrive requires a RedrivePolicy's dead-letter queue to exist and be
// of the same type as the source, as SQS does.
func (s *Service) checkRedrive(ctx context.Context, tx *sql.Tx, src queueRef, policy string) error {
	if policy == "" {
		return nil
	}
	arn, _, _ := ParseRedrivePolicy(policy)
	dlq, err := refFromARN(arn)
	if err != nil {
		return err
	}
	reason := ""
	switch {
	case dlq.account != src.account:
		return nil // another account's database isn't part of this transaction
	case strings.HasSuffix(dlq.name, ".fifo") != strings.HasSuffix(src.name, ".fifo"):
		reason = "Dead-letter queue must be the same type of queue as the source"
	default:
		if _, err := loadQueue(ctx, tx, dlq); err != nil {
			reason = "Dead letter target does not exist"
		}
	}
	if reason != "" {
		return errInvalidParam("Value %s for parameter RedrivePolicy is invalid. Reason: %s.", policy, reason)
	}
	return nil
}

func (s *Service) getQueueURL(ctx context.Context, in *getQueueURLIn) (*queueURLOut, error) {
	if in.QueueName == "" {
		return nil, errMissing("QueueName")
	}
	c := protocol.CallerFrom(ctx)
	account := c.Account
	if in.QueueOwnerAWSAccountId != "" {
		account = in.QueueOwnerAWSAccountId
	}
	if !awslocal.ValidAccount(account) {
		return nil, errInvalidParam("Value %s for parameter QueueOwnerAWSAccountId is invalid. Reason: Must be a 12-digit account ID.", account)
	}
	ref := queueRef{account, c.Region, in.QueueName}
	if err := s.inQueue(ctx, ref, func(*sql.Tx, *queue) error { return nil }); err != nil {
		return nil, err
	}
	return &queueURLOut{s.queueURL(ctx, ref)}, nil
}

// page applies MaxResults and an offset NextToken to a sorted list.
func page[T any](items []T, token string, max *int, def int) ([]T, string, error) {
	start := 0
	if token != "" {
		n, err := strconv.Atoi(token)
		if err != nil || n < 0 {
			return nil, "", errInvalidParam("NextToken %q isn't valid.", token)
		}
		start = n
	}
	size := def
	if max != nil {
		if *max < 1 || *max > 1000 {
			return nil, "", errInvalidParam("Value %d for parameter MaxResults is invalid. Reason: Must be between 1 and 1000.", *max)
		}
		size = *max
	}
	if start > len(items) {
		start = len(items)
	}
	end := start + size
	if end >= len(items) {
		return items[start:], "", nil
	}
	return items[start:end], strconv.Itoa(end), nil
}

func (s *Service) queueNames(ctx context.Context, c protocol.Caller, prefix string) ([]string, error) {
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqs_queues WHERE region = ? ORDER BY name`, c.Region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		if strings.HasPrefix(n, prefix) {
			names = append(names, n)
		}
	}
	return names, rows.Err()
}

func (s *Service) listQueues(ctx context.Context, in *listQueuesIn) (*listQueuesOut, error) {
	c := protocol.CallerFrom(ctx)
	names, err := s.queueNames(ctx, c, in.QueueNamePrefix)
	if err != nil {
		return nil, err
	}
	// Without MaxResults SQS returns up to 1000 queues and no token.
	names, next, err := page(names, in.NextToken, in.MaxResults, 1000)
	if err != nil {
		return nil, err
	}
	out := &listQueuesOut{NextToken: next}
	for _, n := range names {
		out.QueueUrls = append(out.QueueUrls, s.queueURL(ctx, queueRef{c.Account, c.Region, n}))
	}
	return out, nil
}

func (s *Service) deleteQueue(ctx context.Context, in *queueIn) (*struct{}, error) {
	ref, err := refFromURL(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	return nil, s.inQueue(ctx, ref, func(tx *sql.Tx, q *queue) error {
		for _, table := range []string{"sqs_messages", "sqs_dedup", "sqs_attempts"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE region = ? AND queue = ?`, ref.region, ref.name); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM sqs_queues WHERE region = ? AND name = ?`, ref.region, ref.name)
		return err
	})
}

func (s *Service) getQueueAttributes(ctx context.Context, in *getAttrsIn) (*getAttrsOut, error) {
	ref, err := refFromURL(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	for _, n := range in.AttributeNames {
		_, settable := queueAttrSpecs[n]
		if n != "All" && !settable && !slices.Contains(computedAttrs, n) {
			return nil, qerr("InvalidAttributeName", "", "Unknown Attribute %s.", n)
		}
	}
	out := &getAttrsOut{Attributes: map[string]string{}}
	err = s.inQueue(ctx, ref, func(tx *sql.Tx, q *queue) error {
		if err := s.sweep(ctx, tx, q, s.nowMs()); err != nil {
			return err
		}
		all := q.eff()
		now := s.nowMs()
		all["QueueArn"] = ref.arn()
		all["CreatedTimestamp"] = strconv.FormatInt(q.created, 10)
		all["LastModifiedTimestamp"] = strconv.FormatInt(q.modified, 10)
		count := func(where string) string {
			var n int
			tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqs_messages WHERE region = ? AND queue = ? AND `+where, ref.region, ref.name, now).Scan(&n)
			return strconv.Itoa(n)
		}
		all["ApproximateNumberOfMessages"] = count(`visible_at <= ?`)
		all["ApproximateNumberOfMessagesNotVisible"] = count(`visible_at > ? AND receive_count > 0`)
		all["ApproximateNumberOfMessagesDelayed"] = count(`visible_at > ? AND receive_count = 0`)
		for _, n := range in.AttributeNames {
			if n == "All" {
				out.Attributes = all
				return nil
			}
			if v, ok := all[n]; ok {
				out.Attributes[n] = v
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Service) setQueueAttributes(ctx context.Context, in *setAttrsIn) (*struct{}, error) {
	ref, err := refFromURL(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	return nil, s.inQueue(ctx, ref, func(tx *sql.Tx, q *queue) error {
		if err := validateQueueAttrs(in.Attributes, q.fifo()); err != nil {
			return err
		}
		if _, ok := in.Attributes["FifoQueue"]; ok {
			return qerr("InvalidAttributeName", "", "Invalid attribute name: FifoQueue can't be changed after the queue is created.")
		}
		if err := s.checkRedrive(ctx, tx, ref, in.Attributes["RedrivePolicy"]); err != nil {
			return err
		}
		for k, v := range in.Attributes {
			if v == "" {
				delete(q.attrs, k)
			} else {
				q.attrs[k] = v
			}
		}
		q.modified = s.now().Unix()
		return q.save(ctx, tx)
	})
}

func (s *Service) tagQueue(ctx context.Context, in *tagQueueIn) (*struct{}, error) {
	ref, err := refFromURL(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	if len(in.Tags) == 0 {
		return nil, errMissing("Tag")
	}
	if err := validateTags(in.Tags); err != nil {
		return nil, err
	}
	return nil, s.inQueue(ctx, ref, func(tx *sql.Tx, q *queue) error {
		for k, v := range in.Tags {
			q.tags[k] = v
		}
		if len(q.tags) > 50 {
			return errInvalidParam("Too many tags: a queue can have at most 50.")
		}
		return q.save(ctx, tx)
	})
}

func (s *Service) untagQueue(ctx context.Context, in *untagQueueIn) (*struct{}, error) {
	ref, err := refFromURL(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	if len(in.TagKeys) == 0 {
		return nil, errMissing("TagKey")
	}
	return nil, s.inQueue(ctx, ref, func(tx *sql.Tx, q *queue) error {
		for _, k := range in.TagKeys {
			delete(q.tags, k)
		}
		return q.save(ctx, tx)
	})
}

func (s *Service) listQueueTags(ctx context.Context, in *queueIn) (*listTagsOut, error) {
	ref, err := refFromURL(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	out := &listTagsOut{}
	err = s.inQueue(ctx, ref, func(tx *sql.Tx, q *queue) error {
		out.Tags = q.tags
		return nil
	})
	return out, err
}

func (s *Service) listDeadLetterSourceQueues(ctx context.Context, in *listDLQIn) (*listDLQOut, error) {
	ref, err := refFromURL(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	var sources []string
	err = s.inQueue(ctx, ref, func(tx *sql.Tx, q *queue) error {
		var err error
		sources, err = deadLetterSources(ctx, tx, ref)
		return err
	})
	if err != nil {
		return nil, err
	}
	sources, next, err := page(sources, in.NextToken, in.MaxResults, 1000)
	if err != nil {
		return nil, err
	}
	out := &listDLQOut{NextToken: next}
	for _, n := range sources {
		out.QueueUrls = append(out.QueueUrls, s.queueURL(ctx, queueRef{ref.account, ref.region, n}))
	}
	return out, nil
}

func deadLetterSources(ctx context.Context, tx *sql.Tx, ref queueRef) ([]string, error) {
	var sources []string
	rows, err := tx.QueryContext(ctx, `SELECT name, attrs FROM sqs_queues WHERE region = ? ORDER BY name`, ref.region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name, raw string
		if err := rows.Scan(&name, &raw); err != nil {
			return nil, err
		}
		var attrs map[string]string
		json.Unmarshal([]byte(raw), &attrs)
		if target, _, err := ParseRedrivePolicy(attrs["RedrivePolicy"]); err == nil && target == ref.arn() {
			sources = append(sources, name)
		}
	}
	return sources, rows.Err()
}

type policyDoc struct {
	Version   string           `json:"Version"`
	Id        string           `json:"Id,omitempty"`
	Statement []map[string]any `json:"Statement"`
}

func (s *Service) addPermission(ctx context.Context, in *addPermissionIn) (*struct{}, error) {
	ref, err := refFromURL(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	if in.Label == "" {
		return nil, errMissing("Label")
	}
	if len(in.AWSAccountIds) == 0 || len(in.Actions) == 0 {
		return nil, errMissing("AWSAccountId.1 and ActionName.1")
	}
	return nil, s.inQueue(ctx, ref, func(tx *sql.Tx, q *queue) error {
		doc := policyDoc{Version: "2012-10-17", Id: ref.arn() + "/SQSDefaultPolicy"}
		if raw := q.attrs["Policy"]; raw != "" {
			json.Unmarshal([]byte(raw), &doc)
		}
		for _, st := range doc.Statement {
			if st["Sid"] == in.Label {
				return errInvalidParam("Value %s for parameter Label is invalid. Reason: Already exists.", in.Label)
			}
		}
		var principals, actions []string
		for _, a := range in.AWSAccountIds {
			principals = append(principals, "arn:aws:iam::"+a+":root")
		}
		for _, a := range in.Actions {
			if a != "*" {
				a = "SQS:" + a
			}
			actions = append(actions, a)
		}
		doc.Statement = append(doc.Statement, map[string]any{
			"Sid": in.Label, "Effect": "Allow", "Principal": map[string]any{"AWS": principals},
			"Action": actions, "Resource": ref.arn(),
		})
		raw, _ := json.Marshal(doc)
		q.attrs["Policy"] = string(raw)
		q.modified = s.now().Unix()
		return q.save(ctx, tx)
	})
}

func (s *Service) removePermission(ctx context.Context, in *removePermissionIn) (*struct{}, error) {
	ref, err := refFromURL(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	return nil, s.inQueue(ctx, ref, func(tx *sql.Tx, q *queue) error {
		var doc policyDoc
		json.Unmarshal([]byte(q.attrs["Policy"]), &doc)
		before := len(doc.Statement)
		doc.Statement = slices.DeleteFunc(doc.Statement, func(st map[string]any) bool { return st["Sid"] == in.Label })
		if len(doc.Statement) == before {
			return errInvalidParam("Value %s for parameter Label is invalid. Reason: can't find the label.", in.Label)
		}
		if len(doc.Statement) == 0 {
			delete(q.attrs, "Policy")
		} else {
			raw, _ := json.Marshal(doc)
			q.attrs["Policy"] = string(raw)
		}
		q.modified = s.now().Unix()
		return q.save(ctx, tx)
	})
}
