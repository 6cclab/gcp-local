package providers

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"

	"github.com/6cclab/stackyard/pkg/aws/cloudformation/template"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type bucketConfig struct{ op, root string }

var bucketConfigs = map[string]bucketConfig{
	"BucketEncryption":               {"Encryption", "ServerSideEncryptionConfiguration"},
	"CorsConfiguration":              {"Cors", "CORSConfiguration"},
	"LifecycleConfiguration":         {"LifecycleConfiguration", "LifecycleConfiguration"},
	"NotificationConfiguration":      {"NotificationConfiguration", "NotificationConfiguration"},
	"OwnershipControls":              {"OwnershipControls", "OwnershipControls"},
	"PublicAccessBlockConfiguration": {"PublicAccessBlock", "PublicAccessBlockConfiguration"},
	"WebsiteConfiguration":           {"Website", "WebsiteConfiguration"},
	"ObjectLockConfiguration":        {"ObjectLockConfiguration", "ObjectLockConfiguration"},
	"ReplicationConfiguration":       {"Replication", "ReplicationConfiguration"},
	"LoggingConfiguration":           {"Logging", "BucketLoggingStatus"},
	"AccelerateConfiguration":        {"AccelerateConfiguration", "AccelerateConfiguration"},
	"Tags":                           {"Tagging", "Tagging"},
}

var xmlMembers = map[string]string{
	"Rules": "Rule", "ServerSideEncryptionConfiguration": "Rule", "CorsRules": "CORSRule",
	"AllowedHeaders": "AllowedHeader", "AllowedMethods": "AllowedMethod", "AllowedOrigins": "AllowedOrigin",
	"ExposedHeaders": "ExposeHeader", "TopicConfigurations": "TopicConfiguration", "QueueConfigurations": "QueueConfiguration",
	"LambdaConfigurations": "CloudFunctionConfiguration", "Transitions": "Transition",
	"NoncurrentVersionTransitions": "NoncurrentVersionTransition", "FilterRules": "FilterRule", "TagFilters": "Tag",
}

func bucketXML(field string, value any) (string, error) {
	cfg := bucketConfigs[field]
	config, _ := value.(Object)
	switch field {
	case "BucketEncryption":
		var rules []any
		if items, ok := config["ServerSideEncryptionConfiguration"].([]any); ok {
			for _, item := range items {
				rule, _ := item.(Object)
				out := pick(rule, "BucketKeyEnabled")
				if algo, ok := rule["ServerSideEncryptionByDefault"]; ok {
					out["ApplyServerSideEncryptionByDefault"] = algo
				}
				rules = append(rules, out)
			}
		}
		value = Object{"Rules": rules}
	case "Tags":
		value = Object{"TagSet": Object{"Tag": value}}
	case "LoggingConfiguration":
		log := pick(config, "TargetObjectKeyFormat")
		if v, ok := config["DestinationBucketName"]; ok {
			log["TargetBucket"] = v
		}
		if v, ok := config["LogFilePrefix"]; ok {
			log["TargetPrefix"] = v
		}
		value = Object{"LoggingEnabled": log}
	case "WebsiteConfiguration":
		value = pick(config, "RedirectAllRequestsTo")
		root := value.(Object)
		if v, ok := config["IndexDocument"]; ok {
			root["IndexDocument"] = Object{"Suffix": v}
		}
		if v, ok := config["ErrorDocument"]; ok {
			root["ErrorDocument"] = Object{"Key": v}
		}
		if v, ok := config["RoutingRules"]; ok {
			root["RoutingRules"] = Object{"RoutingRule": v}
		}
	case "NotificationConfiguration":
		out := Object{}
		if event, ok := config["EventBridgeConfiguration"].(Object); ok && str(event, "EventBridgeEnabled") == "true" {
			out["EventBridgeConfiguration"] = Object{}
		}
		for _, group := range []string{"LambdaConfigurations", "QueueConfigurations", "TopicConfigurations"} {
			items, _ := config[group].([]any)
			var converted []any
			for _, v := range items {
				item, _ := v.(Object)
				in := pick(item, "Id Event Queue Topic")
				if fn, ok := item["Function"]; ok {
					in["CloudFunction"] = fn
				}
				if filter, ok := item["Filter"].(Object); ok {
					if key, ok := filter["S3Key"].(Object); ok {
						in["Filter"] = Object{"S3Key": Object{"FilterRules": key["Rules"]}}
					}
				}
				converted = append(converted, in)
			}
			if len(converted) > 0 {
				out[group] = converted
			}
		}
		value = out
	case "LifecycleConfiguration":
		rules, _ := config["Rules"].([]any)
		var converted []any
		for _, v := range rules {
			rule, _ := v.(Object)
			in := pick(rule, "Status Prefix AbortIncompleteMultipartUpload NoncurrentVersionExpiration")
			filter := pick(rule, "Prefix ObjectSizeGreaterThan ObjectSizeLessThan TagFilters")
			if tagFilters, ok := filter["TagFilters"].([]any); ok {
				delete(filter, "TagFilters")
				filter["Tag"] = tagFilters
			}
			if len(filter) > 1 {
				delete(in, "Prefix")
				in["Filter"] = Object{"And": filter}
			} else if len(filter) == 1 && rule["Prefix"] == nil {
				in["Filter"] = filter
			}
			in["Transitions"] = lifecycleTransitions(rule, "Transition", "Transitions", "TransitionInDays", "Days")
			in["NoncurrentVersionTransitions"] = lifecycleTransitions(rule, "NoncurrentVersionTransition", "NoncurrentVersionTransitions", "TransitionInDays", "NoncurrentDays")
			for _, pair := range [][2]string{{"Id", "ID"}, {"ExpirationInDays", "Days"}, {"ExpirationDate", "Date"}, {"ExpiredObjectDeleteMarker", "ExpiredObjectDeleteMarker"}, {"NoncurrentVersionExpirationInDays", "NoncurrentDays"}} {
				if v, ok := rule[pair[0]]; ok {
					switch pair[1] {
					case "Days", "Date", "ExpiredObjectDeleteMarker":
						m, _ := in["Expiration"].(Object)
						if m == nil {
							m = Object{}
							in["Expiration"] = m
						}
						m[pair[1]] = v
					case "NoncurrentDays":
						in["NoncurrentVersionExpiration"] = Object{"NoncurrentDays": v}
					default:
						in[pair[1]] = v
					}
				}
			}
			converted = append(converted, in)
		}
		value = Object{"Rules": converted}
	}
	var b bytes.Buffer
	e := xml.NewEncoder(&b)
	if err := writeElement(e, cfg.root, value); err != nil {
		return "", err
	}
	err := e.Flush()
	return b.String(), err
}

func lifecycleTransitions(rule Object, single, plural, source, days string) []any {
	list, _ := rule[plural].([]any)
	if one, ok := rule[single].(Object); ok {
		list = append([]any{one}, list...)
	}
	result := make([]any, 0, len(list))
	for _, v := range list {
		item, _ := v.(Object)
		out := pick(item, "StorageClass NewerNoncurrentVersions NoncurrentDays")
		if value, ok := item[source]; ok {
			out[days] = value
		}
		if value, ok := item["TransitionDate"]; ok {
			out["Date"] = value
		}
		result = append(result, out)
	}
	return result
}

func writeElement(e *xml.Encoder, name string, value any) error {
	if list, ok := value.([]any); ok {
		if member := xmlMembers[name]; member != "" {
			name = member
		}
		for _, v := range list {
			if err := writeElement(e, name, v); err != nil {
				return err
			}
		}
		return nil
	}
	start := xml.StartElement{Name: xml.Name{Local: name}}
	if err := e.EncodeToken(start); err != nil {
		return err
	}
	if obj, ok := value.(Object); ok {
		for _, key := range template.Keys(obj) {
			if err := writeElement(e, key, obj[key]); err != nil {
				return err
			}
		}
	} else if value != nil {
		if err := e.EncodeToken(xml.CharData(template.String(value))); err != nil {
			return err
		}
	}
	return e.EncodeToken(start.End())
}

func bucket() Provider {
	configure := func(ctx context.Context, c Client, name string, old, p Object) error {
		if acl := str(p, "AccessControl"); acl != "" && !equal(old["AccessControl"], acl) {
			known := map[string]string{"Private": "private", "PublicRead": "public-read", "PublicReadWrite": "public-read-write", "AuthenticatedRead": "authenticated-read", "BucketOwnerRead": "bucket-owner-read", "BucketOwnerFullControl": "bucket-owner-full-control", "LogDeliveryWrite": "log-delivery-write", "AwsExecRead": "aws-exec-read"}
			wire, ok := known[acl]
			if !ok {
				return fmt.Errorf("unknown bucket AccessControl %s", acl)
			}
			if _, err := c.Call(ctx, "s3", "PutBucketAcl", Object{"Bucket": name, "ACL": wire}); err != nil {
				return err
			}
		}
		for _, field := range template.Keys(bucketConfigs) {
			cfg := bucketConfigs[field]
			if value, ok := p[field]; ok {
				body, err := bucketXML(field, value)
				if err != nil {
					return err
				}
				in := Object{"Bucket": name, "Body": body}
				if field == "LifecycleConfiguration" {
					in["TransitionDefaultMinimumObjectSize"] = nested(p, "LifecycleConfiguration.TransitionDefaultMinimumObjectSize")
				}
				if _, err := c.Call(ctx, "s3", "PutBucket"+cfg.op, in); err != nil {
					return err
				}
			} else if _, ok := old[field]; ok {
				if _, err := c.Call(ctx, "s3", "DeleteBucket"+cfg.op, Object{"Bucket": name}); err != nil {
					return err
				}
			}
		}
		if v, ok := p["VersioningConfiguration"]; ok {
			_, err := c.Call(ctx, "s3", "PutBucketVersioning", Object{"Bucket": name, "VersioningConfiguration": v})
			return err
		}
		if _, ok := old["VersioningConfiguration"]; ok {
			_, err := c.Call(ctx, "s3", "PutBucketVersioning", Object{"Bucket": name, "VersioningConfiguration": Object{"Status": "Suspended"}})
			return err
		}
		return nil
	}
	return Provider{NameProperty: "BucketName", ReplaceOn: []string{"BucketName", "ObjectLockEnabled"},
		Create: func(ctx context.Context, c Client, name string, p Object) (State, error) {
			_, err := c.Call(ctx, "s3", "CreateBucket", Object{"Bucket": name, "ObjectLockEnabledForBucket": p["ObjectLockEnabled"]})
			if err != nil {
				return State{}, err
			}
			region := protocol.CallerFrom(ctx).Region
			s := state(name, name, Object{"Arn": arn(ctx, "s3", name), "DomainName": name + ".s3.amazonaws.com", "RegionalDomainName": name + ".s3." + region + ".amazonaws.com", "DualStackDomainName": name + ".s3.dualstack." + region + ".amazonaws.com", "WebsiteURL": fmt.Sprintf("http://%s.s3-website-%s.amazonaws.com", name, region)})
			return s, configure(ctx, c, name, nil, p)
		},
		Read: func(ctx context.Context, c Client, s State, p Object) (Object, error) {
			if _, err := c.Call(ctx, "s3", "HeadBucket", Object{"Bucket": s.Name}); err != nil {
				return nil, err
			}
			out := Object{"BucketName": s.Name}
			if _, ok := p["VersioningConfiguration"]; ok {
				v, err := c.Call(ctx, "s3", "GetBucketVersioning", Object{"Bucket": s.Name})
				if err != nil {
					return nil, err
				}
				out["VersioningConfiguration"] = v
			}
			return out, nil
		},
		Update: func(ctx context.Context, c Client, s State, old, p Object) (State, error) {
			return s, configure(ctx, c, s.Name, old, p)
		},
		Delete: func(ctx context.Context, c Client, s State, _ Object) error {
			_, err := c.Call(ctx, "s3", "DeleteBucket", Object{"Bucket": s.Name})
			return err
		},
	}
}

func bucketPolicy() Provider {
	p := operation{service: "s3", create: "PutBucketPolicy", read: "GetBucketPolicy", update: "PutBucketPolicy", remove: "DeleteBucketPolicy", name: "Bucket",
		build: func(_ context.Context, name string, p Object) Object {
			return Object{"Bucket": name, "Body": jsonText(p["PolicyDocument"])}
		},
	}.provider()
	return p
}
