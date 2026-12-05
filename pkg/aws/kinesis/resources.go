package kinesis

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"gcp-local/pkg/aws/protocol"
)

type registerConsumerInput struct {
	streamRef
	ConsumerName string
	Tags         map[string]string
}

type consumerInput struct {
	StreamARN, ConsumerARN, ConsumerName string
}

type listConsumersInput struct {
	streamRef
	NextToken               string
	MaxResults              *int
	StreamCreationTimestamp *protocol.Time
}

type streamTagsInput struct {
	streamRef
	Tags                 map[string]string
	TagKeys              []string
	ExclusiveStartTagKey string
	Limit                *int
}

type resourceInput struct {
	ResourceARN string
	Tags        map[string]string
	TagKeys     []string
	Policy      string
}

func (s *Service) registerResources() {
	streamOp(s, "RegisterStreamConsumer", refOf[*registerConsumerInput], true, s.registerConsumer)
	protocol.Register(s.table, "DescribeStreamConsumer", s.consumerOp(false))
	protocol.Register(s.table, "DeregisterStreamConsumer", s.consumerOp(true))
	protocol.Register(s.table, "ListStreamConsumers", s.listConsumers)
	streamOp(s, "AddTagsToStream", refOf[*streamTagsInput], true, addStreamTags)
	streamOp(s, "RemoveTagsFromStream", refOf[*streamTagsInput], true, removeStreamTags)
	streamOp(s, "ListTagsForStream", refOf[*streamTagsInput], false, listStreamTags)
	protocol.Register(s.table, "TagResource", s.resourceOp(true, tagResource))
	protocol.Register(s.table, "UntagResource", s.resourceOp(true, untagResource))
	protocol.Register(s.table, "ListTagsForResource", s.resourceOp(false, listResourceTags))
	protocol.Register(s.table, "PutResourcePolicy", s.resourceOp(true, putPolicy))
	protocol.Register(s.table, "GetResourcePolicy", s.resourceOp(false, getPolicy))
	protocol.Register(s.table, "DeleteResourcePolicy", s.resourceOp(true, deletePolicy))
}

func (c *consumer) arn(l location) string {
	return l.arn() + "/consumer/" + c.Name + ":" + strconv.FormatInt(c.Created/1000, 10)
}

func (c *consumer) wire(l location) object {
	return object{"ConsumerName": c.Name, "ConsumerARN": c.arn(l), "ConsumerStatus": "ACTIVE",
		"ConsumerCreationTimestamp": protocol.At(time.UnixMilli(c.Created))}
}

func (s *Service) registerConsumer(_ context.Context, _ *sql.Tx, l location, st *stream, in *registerConsumerInput) (*object, error) {
	if !resourceName.MatchString(in.ConsumerName) {
		return nil, invalid("Invalid consumer name: %s", in.ConsumerName)
	}
	if st.Consumers[in.ConsumerName] != nil {
		return nil, apiError("ResourceInUseException", "Consumer %s already exists.", in.ConsumerName)
	}
	if len(st.Consumers) >= 20 {
		return nil, limitExceeded("The stream has reached the maximum number of registered consumers.")
	}
	if err := validateTags(nil, in.Tags); err != nil {
		return nil, err
	}
	c := &consumer{Name: in.ConsumerName, Created: s.now().UnixMilli(), Tags: in.Tags}
	if st.Consumers == nil {
		st.Consumers = make(map[string]*consumer)
	}
	st.Consumers[c.Name] = c
	return result(object{"Consumer": c.wire(l)}), nil
}

func resolveResource(ctx context.Context, arn string) (location, string, error) {
	l, suffix, err := arnLocation(arn)
	if err != nil {
		return l, suffix, err
	}
	caller := callerLocation(ctx)
	if l.Account != caller.Account || l.Region != caller.Region {
		return l, suffix, missing(l)
	}
	if suffix != "" && !strings.HasPrefix(suffix, "consumer/") {
		return l, suffix, invalid("Invalid resource ARN: %s", arn)
	}
	return l, suffix, nil
}

func findConsumer(l location, st *stream, name, arn string) (*consumer, error) {
	if arn != "" {
		name, _, _ = strings.Cut(strings.TrimPrefix(arn, l.arn()+"/consumer/"), ":")
	}
	c := st.Consumers[name]
	if c == nil || (arn != "" && c.arn(l) != arn) {
		return nil, apiError("ResourceNotFoundException", "Consumer %s not found.", name)
	}
	return c, nil
}

func (s *Service) consumerOp(remove bool) func(context.Context, *consumerInput) (*object, error) {
	return func(ctx context.Context, in *consumerInput) (*object, error) {
		var l location
		var err error
		if in.ConsumerARN != "" {
			var suffix string
			l, suffix, err = resolveResource(ctx, in.ConsumerARN)
			if err == nil && suffix == "" {
				err = invalid("Invalid consumer ARN: %s", in.ConsumerARN)
			}
		} else {
			l, err = (streamRef{StreamARN: in.StreamARN}).resolve(ctx)
			if err == nil && in.ConsumerName == "" {
				err = invalid("ConsumerName or ConsumerARN must be specified.")
			}
		}
		if err != nil {
			return nil, err
		}
		out := object{}
		err = s.transaction(ctx, l.Account, func(tx *sql.Tx) error {
			st, err := load(ctx, tx, l)
			if err != nil {
				return err
			}
			c, err := findConsumer(l, st, in.ConsumerName, in.ConsumerARN)
			if err != nil {
				return err
			}
			if remove {
				delete(st.Consumers, c.Name)
				return save(ctx, tx, l, st)
			}
			info := c.wire(l)
			info["StreamARN"] = l.arn()
			out["ConsumerDescription"] = info
			return nil
		})
		if err == nil && remove {
			s.wakeSubscriptions()
		}
		return &out, err
	}
}

func (s *Service) listConsumers(ctx context.Context, in *listConsumersInput) (*object, error) {
	limit, err := pageLimit(in.MaxResults, 100, 10000)
	if err != nil {
		return nil, err
	}
	c := cursor{Kind: "ListStreamConsumers"}
	if in.NextToken != "" {
		c, err = s.cursor(ctx, in.NextToken, c.Kind)
	} else {
		c.Location, err = in.streamRef.resolve(ctx)
	}
	if err != nil {
		return nil, err
	}
	l := c.Location
	var out object
	err = s.transaction(ctx, l.Account, func(tx *sql.Tx) error {
		st, err := load(ctx, tx, l)
		if err != nil {
			return err
		}
		if (c.StreamID != "" && c.StreamID != st.ID) ||
			(in.StreamCreationTimestamp != nil && in.StreamCreationTimestamp.UnixMilli() != st.Created) {
			return missing(l)
		}
		c.StreamID = st.ID
		names := slices.Sorted(maps.Keys(st.Consumers))
		consumers := []object{}
		out = object{}
		for _, name := range names {
			if name <= c.After {
				continue
			}
			if len(consumers) == limit {
				out["NextToken"] = s.next(c, pageLifetime)
				break
			}
			consumers = append(consumers, st.Consumers[name].wire(l))
			c.After = name
		}
		out["Consumers"] = consumers
		return nil
	})
	return &out, err
}

func validateTags(existing, tags map[string]string) error {
	count := len(existing)
	for key, value := range tags {
		if n := utf8.RuneCountInString(key); n < 1 || n > 128 ||
			utf8.RuneCountInString(value) > 256 || strings.HasPrefix(strings.ToLower(key), "aws:") {
			return invalid("Invalid tag key or value for %q.", key)
		}
		if _, ok := existing[key]; !ok {
			count++
		}
	}
	if count > 50 {
		return limitExceeded("The number of tags on the resource exceeds the limit of 50.")
	}
	return nil
}

func addTags(existing *map[string]string, tags map[string]string) error {
	if len(tags) == 0 {
		return invalid("At least one tag must be specified.")
	}
	if err := validateTags(*existing, tags); err != nil {
		return err
	}
	if *existing == nil {
		*existing = make(map[string]string)
	}
	maps.Copy(*existing, tags)
	return nil
}

func removeTags(existing map[string]string, keys []string) error {
	if len(keys) == 0 {
		return invalid("At least one tag key must be specified.")
	}
	for _, key := range keys {
		delete(existing, key)
	}
	return nil
}

func tagPage(tags map[string]string, after string, limit int) ([]object, bool) {
	page := []object{}
	for _, key := range slices.Sorted(maps.Keys(tags)) {
		if key > after {
			if len(page) == limit {
				return page, true
			}
			page = append(page, object{"Key": key, "Value": tags[key]})
		}
	}
	return page, false
}

func addStreamTags(_ context.Context, _ *sql.Tx, _ location, st *stream, in *streamTagsInput) (*object, error) {
	return nil, addTags(&st.Tags, in.Tags)
}

func removeStreamTags(_ context.Context, _ *sql.Tx, _ location, st *stream, in *streamTagsInput) (*object, error) {
	return nil, removeTags(st.Tags, in.TagKeys)
}

func listStreamTags(_ context.Context, _ *sql.Tx, _ location, st *stream, in *streamTagsInput) (*object, error) {
	limit, err := pageLimit(in.Limit, 10, 50)
	if err != nil {
		return nil, err
	}
	tags, more := tagPage(st.Tags, in.ExclusiveStartTagKey, limit)
	return result(object{"Tags": tags, "HasMoreTags": more}), nil
}

type resourceAction func(*map[string]string, *string, *resourceInput) (object, error)

func (s *Service) resourceOp(write bool, fn resourceAction) func(context.Context, *resourceInput) (*object, error) {
	return func(ctx context.Context, in *resourceInput) (*object, error) {
		l, suffix, err := resolveResource(ctx, in.ResourceARN)
		if err != nil {
			return nil, err
		}
		var out object
		err = s.transaction(ctx, l.Account, func(tx *sql.Tx) error {
			st, err := load(ctx, tx, l)
			if err != nil {
				return err
			}
			tags, policy := &st.Tags, &st.Policy
			if suffix != "" {
				c, err := findConsumer(l, st, "", in.ResourceARN)
				if err != nil {
					return err
				}
				tags, policy = &c.Tags, &c.Policy
			}
			out, err = fn(tags, policy, in)
			if err != nil {
				return err
			}
			if write {
				return save(ctx, tx, l, st)
			}
			return nil
		})
		if out == nil {
			out = object{}
		}
		return &out, err
	}
}

func tagResource(tags *map[string]string, _ *string, in *resourceInput) (object, error) {
	return nil, addTags(tags, in.Tags)
}

func untagResource(tags *map[string]string, _ *string, in *resourceInput) (object, error) {
	return nil, removeTags(*tags, in.TagKeys)
}

func listResourceTags(tags *map[string]string, _ *string, _ *resourceInput) (object, error) {
	page, _ := tagPage(*tags, "", 50)
	return object{"Tags": page}, nil
}

func putPolicy(_ *map[string]string, policy *string, in *resourceInput) (object, error) {
	var doc map[string]json.RawMessage
	if len(in.Policy) > 20<<10 || json.Unmarshal([]byte(in.Policy), &doc) != nil || doc == nil {
		return nil, invalid("The resource policy is invalid.")
	}
	*policy = in.Policy
	return nil, nil
}

func getPolicy(_ *map[string]string, policy *string, in *resourceInput) (object, error) {
	if *policy == "" {
		return nil, apiError("ResourceNotFoundException", "Resource policy for %s not found.", in.ResourceARN)
	}
	return object{"Policy": *policy}, nil
}

func deletePolicy(_ *map[string]string, policy *string, _ *resourceInput) (object, error) {
	*policy = ""
	return nil, nil
}
