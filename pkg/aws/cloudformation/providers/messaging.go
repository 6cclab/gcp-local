package providers

import (
	"context"
	"maps"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/cloudformation/template"
)

const queueAttributes = "ContentBasedDeduplication DeduplicationScope DelaySeconds FifoQueue FifoThroughputLimit KmsDataKeyReusePeriodSeconds KmsMasterKeyId MaximumMessageSize MessageRetentionPeriod ReceiveMessageWaitTimeSeconds RedriveAllowPolicy RedrivePolicy SqsManagedSseEnabled VisibilityTimeout"

func queue() Provider {
	return Provider{
		NameProperty: "QueueName", ReplaceOn: []string{"QueueName", "FifoQueue"},
		Create: func(ctx context.Context, c Client, name string, p Object) (State, error) {
			if p["QueueName"] == nil && template.String(p["FifoQueue"]) == "true" {
				name += ".fifo"
			}
			out, err := c.Call(ctx, "sqs", "CreateQueue", Object{"QueueName": name, "Attributes": attributes(p, queueAttributes), "tags": tags(p["Tags"])})
			if err != nil {
				return State{}, err
			}
			url := str(out, "QueueUrl")
			return state(name, url, Object{"Arn": arn(ctx, "sqs", name), "QueueName": name, "QueueUrl": url}), nil
		},
		Read: func(ctx context.Context, c Client, s State, p Object) (Object, error) {
			out, err := c.Call(ctx, "sqs", "GetQueueAttributes", Object{"QueueUrl": s.Ref, "AttributeNames": []string{"All"}})
			attrs, _ := out["Attributes"].(Object)
			return attrs, err
		},
		Update: func(ctx context.Context, c Client, s State, old, p Object) (State, error) {
			attrs := attributes(p, queueAttributes)
			delete(attrs, "FifoQueue")
			defaults := map[string]string{"DelaySeconds": "0", "MaximumMessageSize": "1048576", "MessageRetentionPeriod": "345600", "ReceiveMessageWaitTimeSeconds": "0", "VisibilityTimeout": "30", "ContentBasedDeduplication": "false", "KmsMasterKeyId": "", "RedrivePolicy": "", "RedriveAllowPolicy": ""}
			for k := range attributes(old, queueAttributes) {
				if _, exists := p[k]; !exists {
					if v, ok := defaults[k]; ok {
						attrs[k] = v
					}
				}
			}
			if len(attrs) > 0 {
				if _, err := c.Call(ctx, "sqs", "SetQueueAttributes", Object{"QueueUrl": s.Ref, "Attributes": attrs}); err != nil {
					return s, err
				}
			}
			return s, syncTags(ctx, c, "sqs", "TagQueue", "UntagQueue", Object{"QueueUrl": s.Ref}, old, p, false)
		},
		Delete: func(ctx context.Context, c Client, s State, _ Object) error {
			_, err := c.Call(ctx, "sqs", "DeleteQueue", Object{"QueueUrl": s.Ref})
			return err
		},
	}
}

const topicAttributes = "ArchivePolicy ContentBasedDeduplication DisplayName FifoTopic FifoThroughputScope KmsMasterKeyId SignatureVersion TracingConfig"
const subAttributes = "DeliveryPolicy FilterPolicy FilterPolicyScope RawMessageDelivery RedrivePolicy ReplayPolicy SubscriptionRoleArn"

func topicSettings(props Object) map[string]string {
	result := attributes(props, topicAttributes)
	if configs, ok := props["DeliveryStatusLogging"].([]any); ok {
		for _, item := range configs {
			cfg, _ := item.(Object)
			prefix := strings.ToUpper(str(cfg, "Protocol"))
			switch prefix {
			case "LAMBDA":
				prefix = "Lambda"
			case "FIREHOSE":
				prefix = "Firehose"
			case "APPLICATION":
				prefix = "Application"
			}
			for key, value := range attributes(cfg, "FailureFeedbackRoleArn SuccessFeedbackRoleArn SuccessFeedbackSampleRate") {
				result[prefix+key] = value
			}
		}
	}
	return result
}

func topic() Provider {
	p := operation{
		service: "sns", create: "CreateTopic", read: "GetTopicAttributes", remove: "DeleteTopic", name: "TopicName",
		build: func(_ context.Context, name string, p Object) Object {
			if p["TopicName"] == nil && str(p, "FifoTopic") == "true" {
				name += ".fifo"
			}
			in := Object{"Name": name, "Attributes": topicSettings(p), "Tags": p["Tags"]}
			if v, ok := p["DataProtectionPolicy"]; ok {
				in["DataProtectionPolicy"] = jsonText(v)
			}
			return in
		},
		target: func(s State, _ Object) Object { return Object{"TopicArn": s.Ref} },
		result: func(_ context.Context, name string, _ Object, out Object) State {
			ref := str(out, "TopicArn")
			parts := strings.Split(ref, ":")
			return state(name, ref, Object{"TopicArn": ref, "TopicName": parts[len(parts)-1]})
		},
		readResult: func(out, _ Object) Object { attrs, _ := out["Attributes"].(Object); return attrs },
	}.provider()
	setSubscriptions := func(ctx context.Context, c Client, s State, props Object) (State, error) {
		previous, _ := s.Extra["Subscriptions"].(Object)
		next := Object{}
		live := Object{}
		maps.Copy(live, previous)
		s.Extra = Object{"Subscriptions": live}
		if subscriptions, ok := props["Subscription"].([]any); ok {
			for _, item := range subscriptions {
				cfg, _ := item.(Object)
				in := pick(cfg, "Endpoint Protocol")
				key := jsonText(in)
				if ref, ok := previous[key]; ok {
					next[key] = ref
					continue
				}
				in["TopicArn"] = s.Ref
				in["ReturnSubscriptionArn"] = true
				out, err := c.Call(ctx, "sns", "Subscribe", in)
				if err != nil {
					return s, err
				}
				next[key] = out["SubscriptionArn"]
				live[key] = next[key]
			}
		}
		for key, ref := range previous {
			if _, exists := next[key]; !exists {
				if _, err := c.Call(ctx, "sns", "Unsubscribe", Object{"SubscriptionArn": ref}); err != nil {
					return s, err
				}
				delete(live, key)
			}
		}
		return s, nil
	}
	create := p.Create
	p.Create = func(ctx context.Context, c Client, name string, props Object) (State, error) {
		s, err := create(ctx, c, name, props)
		if err != nil {
			return State{}, err
		}
		return setSubscriptions(ctx, c, s, props)
	}
	p.ReplaceOn = []string{"TopicName", "FifoTopic"}
	p.Update = func(ctx context.Context, c Client, s State, old, props Object) (State, error) {
		deleteAttrs := topicSettings(old)
		for k, v := range topicSettings(props) {
			delete(deleteAttrs, k)
			if k == "FifoTopic" {
				continue
			}
			if _, err := c.Call(ctx, "sns", "SetTopicAttributes", Object{"TopicArn": s.Ref, "AttributeName": k, "AttributeValue": v}); err != nil {
				return s, err
			}
		}
		for k := range deleteAttrs {
			if _, err := c.Call(ctx, "sns", "SetTopicAttributes", Object{"TopicArn": s.Ref, "AttributeName": k, "AttributeValue": ""}); err != nil {
				return s, err
			}
		}
		if err := syncTags(ctx, c, "sns", "TagResource", "UntagResource", Object{"ResourceArn": s.Ref}, old, props, true); err != nil {
			return s, err
		}
		return setSubscriptions(ctx, c, s, props)
	}
	return p
}

func subscription() Provider {
	p := operation{
		service: "sns", create: "Subscribe", read: "GetSubscriptionAttributes", remove: "Unsubscribe",
		build: func(_ context.Context, _ string, p Object) Object {
			in := pick(p, "TopicArn Endpoint Protocol")
			in["Attributes"] = attributes(p, subAttributes)
			in["ReturnSubscriptionArn"] = true
			return in
		},
		target: func(s State, _ Object) Object { return Object{"SubscriptionArn": s.Ref} },
		result: func(_ context.Context, name string, _ Object, out Object) State {
			ref := str(out, "SubscriptionArn")
			return state(name, ref, Object{"Arn": ref, "SubscriptionArn": ref})
		},
		readResult: func(out, _ Object) Object { attrs, _ := out["Attributes"].(Object); return attrs },
	}.provider()
	p.ReplaceOn = []string{"TopicArn", "Endpoint", "Protocol", "Region"}
	p.Update = func(ctx context.Context, c Client, s State, _, props Object) (State, error) {
		for k, v := range attributes(props, subAttributes) {
			if _, err := c.Call(ctx, "sns", "SetSubscriptionAttributes", Object{"SubscriptionArn": s.Ref, "AttributeName": k, "AttributeValue": v}); err != nil {
				return s, err
			}
		}
		return s, nil
	}
	return p
}

func messagingPolicy(service, key string) Provider {
	set := func(ctx context.Context, c Client, s State, p Object, policy string) error {
		items, _ := p[key].([]any)
		for _, item := range items {
			in, action := Object{"QueueUrl": item, "Attributes": Object{"Policy": policy}}, "SetQueueAttributes"
			if service == "sns" {
				in, action = Object{"TopicArn": item, "AttributeName": "Policy", "AttributeValue": policy}, "SetTopicAttributes"
			}
			if _, err := c.Call(ctx, service, action, in); err != nil {
				return err
			}
		}
		return nil
	}
	return Provider{
		Create: func(ctx context.Context, c Client, name string, p Object) (State, error) {
			s := state(name, name, Object{"Id": name})
			return s, set(ctx, c, s, p, jsonText(p["PolicyDocument"]))
		},
		Read: func(ctx context.Context, c Client, _ State, p Object) (Object, error) {
			list, _ := p[key].([]any)
			if len(list) == 0 {
				return nil, nil
			}
			in, op := Object{"QueueUrl": list[0], "AttributeNames": []string{"Policy"}}, "GetQueueAttributes"
			if service == "sns" {
				in, op = Object{"TopicArn": list[0]}, "GetTopicAttributes"
			}
			out, err := c.Call(ctx, service, op, in)
			if err != nil {
				return nil, err
			}
			return Object{"PolicyDocument": nested(out, "Attributes.Policy")}, nil
		},
		Update: func(ctx context.Context, c Client, s State, old, p Object) (State, error) {
			if err := set(ctx, c, s, old, ""); err != nil {
				return s, err
			}
			return s, set(ctx, c, s, p, jsonText(p["PolicyDocument"]))
		},
		Delete: func(ctx context.Context, c Client, s State, p Object) error { return set(ctx, c, s, p, "") },
	}
}
