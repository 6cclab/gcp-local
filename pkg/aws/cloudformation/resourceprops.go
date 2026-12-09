package cloudformation

import (
	"maps"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/cloudformation/providers"
	"github.com/6cclab/stackyard/pkg/aws/cloudformation/template"
)

func withStackTags(kind string, props providers.Object, inherited []tag) providers.Object {
	if len(inherited) == 0 {
		return props
	}
	switch kind {
	case "AWS::IAM::Role", "AWS::IAM::User", "AWS::IAM::InstanceProfile",
		"AWS::S3::Bucket", "AWS::SQS::Queue", "AWS::SNS::Topic", "AWS::DynamoDB::Table",
		"AWS::Lambda::Function", "AWS::Logs::LogGroup", "AWS::Events::EventBus", "AWS::KMS::Key",
		"AWS::SecretsManager::Secret", "AWS::SSM::Parameter", "AWS::Kinesis::Stream",
		"AWS::KinesisFirehose::DeliveryStream", "AWS::StepFunctions::Activity", "AWS::StepFunctions::StateMachine",
		"AWS::ECR::Repository", "AWS::CloudWatch::Alarm", "AWS::CloudWatch::CompositeAlarm",
		"AWS::SES::EmailIdentity", "AWS::SES::ConfigurationSet":
	default:
		return props
	}
	values := providers.Object{}
	for _, item := range inherited {
		values[item.Key] = item.Value
	}
	if explicit, ok := props["Tags"].(providers.Object); ok {
		maps.Copy(values, explicit)
	}
	if explicit, ok := props["Tags"].([]any); ok {
		for _, v := range explicit {
			if item, ok := v.(providers.Object); ok {
				values[template.String(item["Key"])] = item["Value"]
			}
		}
	}
	result := maps.Clone(props)
	if result == nil {
		result = providers.Object{}
	}
	if kind == "AWS::SSM::Parameter" {
		result["Tags"] = values
	} else {
		list := make([]any, 0, len(values))
		for _, key := range template.Keys(values) {
			list = append(list, providers.Object{"Key": key, "Value": values[key]})
		}
		result["Tags"] = list
	}
	return result
}

func generatedName(kind, prefix, suffix string) string {
	limit := 128
	switch kind {
	case "AWS::IAM::Role", "AWS::IAM::User", "AWS::Lambda::Function", "AWS::Events::Rule",
		"AWS::KinesisFirehose::DeliveryStream", "AWS::StepFunctions::StateMachine", "AWS::StepFunctions::Activity":
		limit = 64
	case "AWS::SQS::Queue":
		limit = 75 // Leave space for the optional .fifo suffix.
	case "AWS::S3::Bucket":
		limit = 63
	case "AWS::SNS::Topic":
		limit = 251 // Leave space for the optional .fifo suffix.
	}
	if maxPrefix := limit - len(suffix) - 1; len(prefix) > maxPrefix {
		prefix = prefix[:maxPrefix]
	}
	name := prefix + "-" + suffix
	switch kind {
	case "AWS::S3::Bucket", "AWS::ECR::Repository":
		return strings.ToLower(name)
	}
	return name
}
