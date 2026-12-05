package providers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"strconv"
	"strings"
)

func lowerFields(v any) any {
	switch v := v.(type) {
	case Object:
		out := Object{}
		for key, value := range v {
			if key == "" {
				continue
			}
			out[strings.ToLower(key[:1])+key[1:]] = lowerFields(value)
		}
		return out
	case []any:
		list := make([]any, len(v))
		for i, item := range v {
			list[i] = lowerFields(item)
		}
		return list
	default:
		return v
	}
}

func stateMachine() Provider {
	p := operation{service: "states", create: "CreateStateMachine", read: "DescribeStateMachine", update: "UpdateStateMachine", remove: "DeleteStateMachine", name: "StateMachineName",
		build: func(_ context.Context, name string, p Object) Object {
			in, _ := lowerFields(pick(p, "RoleArn LoggingConfiguration TracingConfiguration EncryptionConfiguration Tags")).(Object)
			in["name"] = name
			if v, ok := p["StateMachineType"]; ok {
				in["type"] = v
			}
			def := str(p, "DefinitionString")
			if v, ok := p["Definition"]; ok {
				def = jsonText(v)
			}
			if substitutions, ok := p["DefinitionSubstitutions"].(Object); ok {
				for k, v := range substitutions {
					replacement := jsonText(v)
					if value, ok := v.(string); ok {
						encoded, _ := json.Marshal(value)
						replacement = string(encoded[1 : len(encoded)-1])
					}
					def = strings.ReplaceAll(def, "${"+k+"}", replacement)
				}
			}
			in["definition"] = def
			return in
		},
		target: func(s State, _ Object) Object { return Object{"stateMachineArn": s.Ref} },
		result: func(_ context.Context, name string, _ Object, out Object) State {
			ref := str(out, "stateMachineArn")
			return state(name, ref, Object{"Arn": ref, "Name": name})
		},
	}.provider()
	p.ReplaceOn = []string{"StateMachineName", "StateMachineType"}
	load := func(ctx context.Context, c Client, props Object) (Object, error) {
		loc, ok := props["DefinitionS3Location"].(Object)
		if !ok {
			return props, nil
		}
		out, err := c.Call(ctx, "s3", "GetObject", Object{"Bucket": loc["Bucket"], "Key": loc["Key"], "VersionId": loc["Version"]})
		if err != nil {
			return nil, err
		}
		body, err := base64.StdEncoding.DecodeString(str(out, "Body"))
		if err != nil {
			return nil, err
		}
		result := maps.Clone(props)
		result["DefinitionString"] = string(body)
		return result, nil
	}
	revision := func(ctx context.Context, c Client, s State) (State, error) {
		raw, err := c.Call(ctx, "states", "DescribeStateMachine", Object{"stateMachineArn": s.Ref})
		if err != nil {
			return s, err
		}
		s.Attributes = maps.Clone(s.Attributes)
		s.Attributes["StateMachineRevisionId"] = raw["revisionId"]
		return s, nil
	}
	create, update := p.Create, p.Update
	p.Create = func(ctx context.Context, c Client, name string, props Object) (State, error) {
		resolved, err := load(ctx, c, props)
		if err != nil {
			return State{}, err
		}
		s, err := create(ctx, c, name, resolved)
		if err != nil {
			return s, err
		}
		return revision(ctx, c, s)
	}
	p.Update = func(ctx context.Context, c Client, s State, old, props Object) (State, error) {
		resolved, err := load(ctx, c, props)
		if err != nil {
			return s, err
		}
		s, err = update(ctx, c, s, old, resolved)
		if err != nil {
			return s, err
		}
		return revision(ctx, c, s)
	}
	return p
}

func activity() Provider {
	return operation{service: "states", create: "CreateActivity", read: "DescribeActivity", remove: "DeleteActivity", name: "Name",
		build: func(_ context.Context, name string, p Object) Object {
			in, _ := lowerFields(pick(p, "Tags EncryptionConfiguration")).(Object)
			in["name"] = name
			return in
		},
		target: func(s State, _ Object) Object { return Object{"activityArn": s.Ref} },
		result: func(_ context.Context, name string, _ Object, out Object) State {
			ref := str(out, "activityArn")
			return state(name, ref, Object{"Arn": ref, "Name": name})
		},
	}.provider()
}

func stream() Provider {
	p := operation{service: "kinesis", create: "CreateStream", read: "DescribeStreamSummary", remove: "DeleteStream", name: "Name",
		build: func(_ context.Context, name string, p Object) Object {
			in := pick(p, "ShardCount StreamModeDetails")
			in["StreamName"] = name
			in["Tags"] = tags(p["Tags"])
			return in
		},
		target: func(s State, _ Object) Object { return Object{"StreamName": s.Name} },
		result: func(ctx context.Context, name string, _, _ Object) State {
			return state(name, name, Object{"Arn": arn(ctx, "kinesis", "stream/"+name)})
		},
		readResult: func(out, _ Object) Object { attrs, _ := out["StreamDescriptionSummary"].(Object); return attrs },
	}.provider()
	configure := func(ctx context.Context, c Client, s State, old, props Object) error {
		in := Object{"StreamName": s.Name}
		if v, ok := props["RetentionPeriodHours"]; ok && !equal(old["RetentionPeriodHours"], v) {
			op := "IncreaseStreamRetentionPeriod"
			if before, ok := old["RetentionPeriodHours"].(float64); ok {
				if after, ok := v.(float64); ok && after < before {
					op = "DecreaseStreamRetentionPeriod"
				}
			}
			in["RetentionPeriodHours"] = v
			if _, err := c.Call(ctx, "kinesis", op, in); err != nil {
				return err
			}
			delete(in, "RetentionPeriodHours")
		}
		if v, ok := props["StreamEncryption"].(Object); ok && !equal(old["StreamEncryption"], v) {
			for key, value := range v {
				in[key] = value
			}
			if _, err := c.Call(ctx, "kinesis", "StartStreamEncryption", in); err != nil {
				return err
			}
		} else if v, ok := old["StreamEncryption"].(Object); ok && props["StreamEncryption"] == nil {
			for key, value := range v {
				in[key] = value
			}
			if _, err := c.Call(ctx, "kinesis", "StopStreamEncryption", in); err != nil {
				return err
			}
		}
		return nil
	}
	create := p.Create
	p.Create = func(ctx context.Context, c Client, name string, props Object) (State, error) {
		s, err := create(ctx, c, name, props)
		if err != nil {
			return s, err
		}
		return s, configure(ctx, c, s, nil, props)
	}
	p.ReplaceOn = []string{"Name"}
	p.Update = func(ctx context.Context, c Client, s State, old, props Object) (State, error) {
		if v, ok := props["StreamModeDetails"]; ok && !equal(old["StreamModeDetails"], v) {
			if _, err := c.Call(ctx, "kinesis", "UpdateStreamMode", Object{"StreamARN": s.Attributes["Arn"], "StreamModeDetails": v}); err != nil {
				return s, err
			}
		}
		if v, ok := props["ShardCount"]; ok && !equal(old["ShardCount"], v) {
			if _, err := c.Call(ctx, "kinesis", "UpdateShardCount", Object{"StreamName": s.Name, "TargetShardCount": v, "ScalingType": "UNIFORM_SCALING"}); err != nil {
				return s, err
			}
		}
		return s, configure(ctx, c, s, old, props)
	}
	return p
}

func deliveryStream() Provider {
	const fields = "DeliveryStreamType KinesisStreamSourceConfiguration DeliveryStreamEncryptionConfigurationInput ExtendedS3DestinationConfiguration S3DestinationConfiguration HttpEndpointDestinationConfiguration AmazonopensearchserviceDestinationConfiguration AmazonOpenSearchServerlessDestinationConfiguration ElasticsearchDestinationConfiguration RedshiftDestinationConfiguration SplunkDestinationConfiguration SnowflakeDestinationConfiguration Tags"
	p := operation{service: "firehose", create: "CreateDeliveryStream", read: "DescribeDeliveryStream", remove: "DeleteDeliveryStream", name: "DeliveryStreamName", fields: fields,
		result: func(_ context.Context, name string, _ Object, out Object) State {
			return state(name, name, Object{"Arn": out["DeliveryStreamARN"]})
		},
		readResult: func(out, _ Object) Object { attrs, _ := out["DeliveryStreamDescription"].(Object); return attrs },
	}.provider()
	p.ReplaceOn = []string{"DeliveryStreamName", "DeliveryStreamType", "KinesisStreamSourceConfiguration"}
	p.Update = func(ctx context.Context, c Client, s State, old, props Object) (State, error) {
		out, err := c.Call(ctx, "firehose", "DescribeDeliveryStream", Object{"DeliveryStreamName": s.Name})
		if err != nil {
			return s, err
		}
		in := Object{"DeliveryStreamName": s.Name, "CurrentDeliveryStreamVersionId": nested(out, "DeliveryStreamDescription.VersionId"), "DestinationId": nested(out, "DeliveryStreamDescription.Destinations.0.DestinationId")}
		for k, v := range pick(props, fields) {
			if strings.HasSuffix(k, "DestinationConfiguration") && !equal(old[k], v) {
				in[strings.TrimSuffix(k, "Configuration")+"Update"] = v
			}
		}
		if len(in) == 3 {
			return s, nil
		}
		_, err = c.Call(ctx, "firehose", "UpdateDestination", in)
		return s, err
	}
	return p
}

func repository() Provider {
	p := operation{service: "ecr", create: "CreateRepository", read: "DescribeRepositories", remove: "DeleteRepository", name: "RepositoryName",
		build: func(_ context.Context, name string, p Object) Object {
			in, _ := lowerFields(pick(p, "EncryptionConfiguration ImageScanningConfiguration ImageTagMutability ImageTagMutabilityExclusionFilters")).(Object)
			in["repositoryName"] = name
			if list, ok := p["Tags"].([]any); ok {
				in["tags"] = lowerFields(list)
			}
			return in
		},
		target: func(s State, _ Object) Object { return Object{"repositoryNames": []string{s.Name}} },
		result: func(_ context.Context, name string, _ Object, out Object) State {
			return state(name, name, Object{"Arn": nested(out, "repository.repositoryArn"), "RepositoryUri": nested(out, "repository.repositoryUri")})
		},
		readResult: func(out, _ Object) Object { v, _ := nested(out, "repositories.0").(Object); return v },
	}.provider()
	config := func(ctx context.Context, c Client, s State, p Object) error {
		if v, ok := p["RepositoryPolicyText"]; ok {
			if _, err := c.Call(ctx, "ecr", "SetRepositoryPolicy", Object{"repositoryName": s.Name, "policyText": jsonText(v)}); err != nil {
				return err
			}
		}
		if v, ok := p["LifecyclePolicy"].(Object); ok {
			if _, err := c.Call(ctx, "ecr", "PutLifecyclePolicy", Object{"repositoryName": s.Name, "lifecyclePolicyText": jsonText(v["LifecyclePolicyText"])}); err != nil {
				return err
			}
		}
		return nil
	}
	create := p.Create
	p.Create = func(ctx context.Context, c Client, name string, props Object) (State, error) {
		s, err := create(ctx, c, name, props)
		if err != nil {
			return s, err
		}
		return s, config(ctx, c, s, props)
	}
	p.ReplaceOn = []string{"RepositoryName", "EncryptionConfiguration"}
	p.Update = func(ctx context.Context, c Client, s State, old, props Object) (State, error) {
		if v, ok := props["ImageTagMutability"]; ok && !equal(old["ImageTagMutability"], v) {
			if _, err := c.Call(ctx, "ecr", "PutImageTagMutability", Object{"repositoryName": s.Name, "imageTagMutability": v, "imageTagMutabilityExclusionFilters": lowerFields(props["ImageTagMutabilityExclusionFilters"])}); err != nil {
				return s, err
			}
		}
		if v, ok := props["ImageScanningConfiguration"]; ok && !equal(old["ImageScanningConfiguration"], v) {
			if _, err := c.Call(ctx, "ecr", "PutImageScanningConfiguration", Object{"repositoryName": s.Name, "imageScanningConfiguration": lowerFields(v)}); err != nil {
				return s, err
			}
		}
		return s, config(ctx, c, s, props)
	}
	p.Delete = func(ctx context.Context, c Client, s State, props Object) error {
		_, err := c.Call(ctx, "ecr", "DeleteRepository", Object{"repositoryName": s.Name, "force": props["EmptyOnDelete"]})
		return err
	}
	return p
}

func sesIdentity() Provider {
	p := operation{service: "ses", create: "CreateEmailIdentity", read: "GetEmailIdentity", remove: "DeleteEmailIdentity", name: "EmailIdentity",
		build: func(_ context.Context, name string, p Object) Object {
			in := pick(p, "Tags DkimSigningAttributes")
			in["EmailIdentity"] = name
			if v, ok := p["ConfigurationSetAttributes"].(Object); ok {
				in["ConfigurationSetName"] = v["ConfigurationSetName"]
			}
			return in
		},
		result: func(_ context.Context, name string, _ Object, out Object) State {
			attrs := Object{}
			if tokens, ok := nested(out, "DkimAttributes.Tokens").([]any); ok {
				for i, token := range tokens {
					if i == 3 {
						break
					}
					suffix := strconv.Itoa(i + 1)
					attrs["DkimDNSTokenName"+suffix] = jsonText(token) + "._domainkey." + name
					attrs["DkimDNSTokenValue"+suffix] = jsonText(token) + ".dkim.amazonses.com"
				}
			}
			return state(name, name, attrs)
		},
	}.provider()
	p.ReplaceOn = []string{"EmailIdentity"}
	p.Update = func(ctx context.Context, c Client, s State, old, props Object) (State, error) {
		for key, op := range map[string]string{"ConfigurationSetAttributes": "PutEmailIdentityConfigurationSetAttributes", "DkimAttributes": "PutEmailIdentityDkimAttributes", "FeedbackAttributes": "PutEmailIdentityFeedbackAttributes", "MailFromAttributes": "PutEmailIdentityMailFromAttributes"} {
			if v, ok := props[key].(Object); ok && !equal(old[key], v) {
				in := pick(v, "ConfigurationSetName SigningEnabled EmailForwardingEnabled MailFromDomain BehaviorOnMxFailure")
				in["EmailIdentity"] = s.Name
				if _, err := c.Call(ctx, "ses", op, in); err != nil {
					return s, err
				}
			}
		}
		return s, nil
	}
	create := p.Create
	p.Create = func(ctx context.Context, c Client, name string, pv Object) (State, error) {
		s, err := create(ctx, c, name, pv)
		if err != nil {
			return s, err
		}
		return p.Update(ctx, c, s, nil, pv)
	}
	return p
}

func sesConfiguration() Provider {
	const fields = "DeliveryOptions ReputationOptions SendingOptions SuppressionOptions TrackingOptions VdmOptions ArchivingOptions Tags"
	p := operation{service: "ses", create: "CreateConfigurationSet", read: "GetConfigurationSet", remove: "DeleteConfigurationSet", name: "Name",
		build: func(_ context.Context, name string, p Object) Object {
			in := pick(p, fields)
			in["ConfigurationSetName"] = name
			return in
		},
		key: "ConfigurationSetName",
	}.provider()
	p.ReplaceOn = []string{"Name"}
	p.Update = func(ctx context.Context, c Client, s State, old, props Object) (State, error) {
		for key, v := range pick(props, fields) {
			if key == "Tags" || equal(old[key], v) {
				continue
			}
			if _, err := c.Call(ctx, "ses", "PutConfigurationSet"+key, Object{"ConfigurationSetName": s.Name, key: v}); err != nil {
				return s, err
			}
		}
		return s, nil
	}
	return p
}

func sesTemplate() Provider {
	p := operation{service: "ses", create: "CreateEmailTemplate", read: "GetEmailTemplate", update: "UpdateEmailTemplate", remove: "DeleteEmailTemplate",
		build: func(_ context.Context, name string, p Object) Object {
			content, _ := p["Template"].(Object)
			if v, ok := content["TemplateName"].(string); ok {
				name = v
			}
			return Object{"TemplateName": name, "Tags": p["Tags"], "TemplateContent": Object{"Subject": content["SubjectPart"], "Html": content["HtmlPart"], "Text": content["TextPart"]}}
		},
		target: func(s State, _ Object) Object { return Object{"TemplateName": s.Ref} },
		result: func(_ context.Context, name string, p, _ Object) State {
			if v := str(p, "Template.TemplateName"); v != "" {
				name = v
			}
			return state(name, name, Object{"Id": name})
		},
	}.provider()
	return p
}
