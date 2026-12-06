package template

import (
	"strings"
)

func pick(from Object, names ...string) Object {
	out := Object{}
	for _, name := range names {
		if v, ok := from[name]; ok {
			out[name] = v
		}
	}
	return out
}

func merge(dst Object, from Object) Object {
	for k, v := range from {
		dst[k] = v
	}
	return dst
}

// permission is the Lambda permission SAM adds for an event source.
func (s *sam) permission(f *fnContext, id string, principal string, extra Object) error {
	props := Object{"Action": "lambda:InvokeFunction", "FunctionName": f.name, "Principal": principal}
	return s.add(id, "AWS::Lambda::Permission", merge(props, extra), f.attrs)
}

func (s *sam) event(f *fnContext, name, kind string, p Object) error {
	if p == nil {
		p = Object{}
	}
	id := f.id + name
	switch kind {
	case "Api":
		return s.apiEvent(f, name, p, false)
	case "HttpApi":
		return s.apiEvent(f, name, p, true)
	case "SQS", "Kinesis", "DynamoDB":
		return s.pullEvent(f, name, kind, p)
	case "SNS":
		topic := p["Topic"]
		if topic == nil {
			return eventError(f.id, name, "Missing required property 'Topic'.")
		}
		if p["SqsSubscription"] != nil {
			return eventError(f.id, name, "aws-local doesn't support SqsSubscription.")
		}
		if err := s.permission(f, id+"Permission", "sns.amazonaws.com", Object{"SourceArn": topic}); err != nil {
			return err
		}
		sub := Object{"Endpoint": f.arn, "Protocol": "lambda", "TopicArn": topic}
		for _, key := range []string{"Region", "FilterPolicy", "FilterPolicyScope", "RedrivePolicy"} {
			if v := p[key]; v != nil {
				sub[key] = v
			}
		}
		return s.add(id, "AWS::SNS::Subscription", sub, f.attrs)
	case "S3":
		return s.s3Event(f, name, p)
	case "Schedule":
		if p["Schedule"] == nil {
			return eventError(f.id, name, "Missing required property 'Schedule'.")
		}
		if p["DeadLetterConfig"] != nil {
			return eventError(f.id, name, "aws-local doesn't support DeadLetterConfig.")
		}
		rule := Object{"ScheduleExpression": p["Schedule"]}
		if err := ruleState(f.id, name, p, rule); err != nil {
			return err
		}
		for key, to := range map[string]string{"Name": "Name", "Description": "Description"} {
			if v := p[key]; v != nil {
				rule[to] = v
			}
		}
		rule["Targets"] = []any{eventTarget(id, f.arn, p, "Input", "RetryPolicy")}
		return s.ruleWithPermission(f, id, rule)
	case "EventBridgeRule", "CloudWatchEvent":
		if p["Pattern"] == nil {
			return eventError(f.id, name, "Missing required property 'Pattern'.")
		}
		if p["DeadLetterConfig"] != nil {
			return eventError(f.id, name, "aws-local doesn't support DeadLetterConfig.")
		}
		rule := Object{"EventPattern": p["Pattern"]}
		if err := ruleState(f.id, name, p, rule); err != nil {
			return err
		}
		if v := p["EventBusName"]; v != nil {
			rule["EventBusName"] = v
		}
		if v := p["RuleName"]; v != nil {
			rule["Name"] = v
		}
		target := eventTarget(id, f.arn, p, "Input", "InputPath", "RetryPolicy", "InputTransformer")
		if t := obj(p["Target"]); t != nil && t["Id"] != nil {
			target["Id"] = t["Id"]
		}
		rule["Targets"] = []any{target}
		return s.ruleWithPermission(f, id, rule)
	case "CloudWatchLogs":
		if p["LogGroupName"] == nil || p["FilterPattern"] == nil {
			return eventError(f.id, name, "Missing required property 'LogGroupName' or 'FilterPattern'.")
		}
		source := subWith("arn:${AWS::Partition}:logs:${AWS::Region}:${AWS::AccountId}:log-group:${__LogGroupName__}:*", Object{"__LogGroupName__": p["LogGroupName"]})
		if err := s.permission(f, id+"Permission", "logs.amazonaws.com", Object{"SourceArn": source}); err != nil {
			return err
		}
		return s.add(id, "AWS::Logs::SubscriptionFilter", Object{"LogGroupName": p["LogGroupName"], "FilterPattern": p["FilterPattern"], "DestinationArn": f.arn},
			f.attrs, Object{"DependsOn": []any{id + "Permission"}})
	case "ScheduleV2":
		return s.scheduleV2(f, name, p)
	}
	return eventError(f.id, name, "aws-local doesn't support %s events.", kind)
}

func ruleState(fn, event string, p, rule Object) error {
	if p["State"] != nil && p["Enabled"] != nil {
		return eventError(fn, event, "State and Enabled Properties cannot both be specified.")
	}
	if v := p["State"]; v != nil {
		rule["State"] = v
	}
	if enabled, ok := p["Enabled"].(bool); ok {
		rule["State"] = map[bool]string{true: "ENABLED", false: "DISABLED"}[enabled]
	}
	return nil
}

func eventTarget(id string, arn any, p Object, copy ...string) Object {
	suffix := "LambdaTarget"
	targetID := id + suffix
	if len(targetID) > 64 {
		targetID = id[:64-len(suffix)-10] + digest10(id) + suffix
	}
	return merge(Object{"Arn": arn, "Id": targetID}, pick(p, copy...))
}

func (s *sam) ruleWithPermission(f *fnContext, id string, rule Object) error {
	if err := s.add(id, "AWS::Events::Rule", rule, f.attrs); err != nil {
		return err
	}
	return s.permission(f, id+"Permission", "events.amazonaws.com", Object{"SourceArn": attr(id, "Arn")})
}

func (s *sam) scheduleV2(f *fnContext, name string, p Object) error {
	id := f.id + name
	if p["ScheduleExpression"] == nil {
		return eventError(f.id, name, "Missing required property 'ScheduleExpression'.")
	}
	target := merge(Object{"Arn": f.arn}, pick(p, "Input", "RetryPolicy", "RoleArn"))
	statements := []any{Object{"Action": "lambda:InvokeFunction", "Effect": "Allow", "Resource": f.arn}}
	if raw := p["DeadLetterConfig"]; raw != nil {
		config := obj(raw)
		arn, kind := config["Arn"], config["Type"]
		switch {
		case arn != nil && kind == nil:
		case arn == nil && kind == "SQS":
			queueID := id + "Queue"
			if value := config["QueueLogicalId"]; value != nil {
				custom, ok := value.(string)
				if !ok || custom == "" {
					return eventError(f.id, name, "QueueLogicalId must be a string")
				}
				queueID = custom
			}
			if err := s.add(queueID, "AWS::SQS::Queue", Object{}, f.attrs); err != nil {
				return err
			}
			arn = attr(queueID, "Arn")
		default:
			return eventError(f.id, name, "DeadLetterConfig must specify either Arn or Type: SQS.")
		}
		target["DeadLetterConfig"] = Object{"Arn": arn}
		statements = append(statements, Object{"Action": "sqs:SendMessage", "Effect": "Allow", "Resource": arn})
	}

	schedule := merge(
		Object{"Target": target, "FlexibleTimeWindow": Object{"Mode": "OFF"}},
		pick(p, "ScheduleExpression", "FlexibleTimeWindow", "Description", "State", "ScheduleExpressionTimezone", "StartDate", "EndDate", "GroupName", "KmsKeyArn"),
	)
	if omit, _ := p["OmitName"].(bool); omit {
		if p["Name"] != nil {
			return eventError(f.id, name, "Name cannot be set when OmitName is True")
		}
	} else if p["Name"] != nil {
		schedule["Name"] = p["Name"]
	} else {
		schedule["Name"] = id
	}

	if target["RoleArn"] == nil {
		roleID := id + "Role"
		role := merge(Object{
			"AssumeRolePolicyDocument": lambdaTrust("scheduler.amazonaws.com"),
			"Policies": []any{Object{
				"PolicyName":     "SchedulerRolePolicy",
				"PolicyDocument": Object{"Version": "2012-10-17", "Statement": statements},
			}},
		}, pick(p, "PermissionsBoundary"))
		if err := s.add(roleID, "AWS::IAM::Role", role, f.attrs); err != nil {
			return err
		}
		target["RoleArn"] = attr(roleID, "Arn")
	}
	return s.add(id, "AWS::Scheduler::Schedule", schedule, f.attrs)
}

var pullPolicies = map[string]string{
	"SQS": "AWSLambdaSQSQueueExecutionRole", "Kinesis": "AWSLambdaKinesisExecutionRole", "DynamoDB": "AWSLambdaDynamoDBExecutionRole",
}

func (s *sam) pullEvent(f *fnContext, name, kind string, p Object) error {
	source, required := map[string]string{"SQS": "Queue", "Kinesis": "Stream", "DynamoDB": "Stream"}[kind], ""
	if p[source] == nil {
		return eventError(f.id, name, "Missing required property '%s'.", source)
	}
	if kind != "SQS" && p["StartingPosition"] == nil {
		required = "StartingPosition"
		return eventError(f.id, name, "Missing required property '%s'.", required)
	}
	mapping := Object{"FunctionName": f.name, "EventSourceArn": p[source]}
	copy := strings.Fields("BatchSize Enabled MaximumBatchingWindowInSeconds FunctionResponseTypes FilterCriteria ScalingConfig")
	if kind != "SQS" {
		copy = append(copy, strings.Fields("StartingPosition StartingPositionTimestamp ParallelizationFactor MaximumRetryAttempts BisectBatchOnFunctionError MaximumRecordAgeInSeconds TumblingWindowInSeconds")...)
	}
	for _, key := range copy {
		if v := p[key]; v != nil {
			mapping[key] = v
		}
	}
	if destination := obj(p["DestinationConfig"]); destination != nil {
		failure := obj(destination["OnFailure"])
		if failure != nil {
			failure = merge(Object{}, failure)
			// Type only tells SAM which policy to add to the role.
			delete(failure, "Type")
			destination = Object{"OnFailure": failure}
		}
		mapping["DestinationConfig"] = destination
	}
	f.managed = append(f.managed, awsManagedPolicy+"service-role/"+pullPolicies[kind])
	return s.add(f.id+name, "AWS::Lambda::EventSourceMapping", mapping, f.attrs)
}

func (s *sam) s3Event(f *fnContext, name string, p Object) error {
	id := f.id + name
	bucketRef := obj(p["Bucket"])
	bucketID, _ := bucketRef["Ref"].(string)
	if bucketID == "" || len(bucketRef) != 1 {
		return eventError(f.id, name, "S3 events must reference an S3 bucket in the same template.")
	}
	bucket := obj(s.out[bucketID])
	if bucket == nil || bucket["Type"] != "AWS::S3::Bucket" {
		return eventError(f.id, name, "S3 events must reference an S3 bucket in the same template.")
	}
	if p["Events"] == nil {
		return eventError(f.id, name, "Missing required property 'Events'.")
	}
	if err := s.permission(f, id+"Permission", "s3.amazonaws.com", Object{"SourceAccount": ref("AWS::AccountId")}); err != nil {
		return err
	}
	// The bucket checks the permission when it saves the notification.
	depends := list(bucket["DependsOn"])
	bucket["DependsOn"] = append(depends, id+"Permission")
	props := obj(bucket["Properties"])
	if props == nil {
		props = Object{}
		bucket["Properties"] = props
	}
	notification := obj(props["NotificationConfiguration"])
	if notification == nil {
		notification = Object{}
		props["NotificationConfiguration"] = notification
	}
	configs := list(notification["LambdaConfigurations"])
	for _, event := range list(p["Events"]) {
		config := Object{"Event": event, "Function": f.arn}
		if filter := p["Filter"]; filter != nil {
			config["Filter"] = filter
		}
		configs = append(configs, config)
	}
	notification["LambdaConfigurations"] = configs
	return nil
}
