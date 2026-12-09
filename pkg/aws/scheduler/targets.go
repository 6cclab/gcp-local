package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func universalTarget(resource string) (service, operation string, ok bool) {
	name, ok := strings.CutPrefix(resource, "aws-sdk:")
	if !ok {
		return "", "", false
	}
	service, operation, ok = strings.Cut(name, ":")
	if !ok || service == "" || operation == "" || strings.Contains(operation, ":") {
		return "", "", false
	}
	return service, strings.ToUpper(operation[:1]) + operation[1:], true
}

func (s *Service) deliver(ctx context.Context, t target, message awslocal.Message, id string) error {
	a, err := awslocal.ParseARN(t.Arn)
	if err != nil {
		return err
	}
	switch a.Service {
	case "scheduler":
		service, operation, _ := universalTarget(a.Resource)
		_, err := s.call(ctx, message, service, operation, message.Body)
		return err
	case "ecs":
		return s.runTask(ctx, t, message, id)
	case "sqs":
		if t.SqsParameters != nil {
			message.GroupID = t.SqsParameters.MessageGroupId
		}
	case "kinesis":
		if t.KinesisParameters != nil {
			message.GroupID = t.KinesisParameters.PartitionKey
		}
	case "events":
		if t.EventBridgeParameters == nil {
			return invalid("EventBridgeParameters is required.")
		}
		var detail json.RawMessage
		if err := json.Unmarshal(message.Body, &detail); err != nil {
			return invalid("EventBridge event detail must be valid JSON.")
		}
		message.Body, err = json.Marshal(map[string]any{
			"source":      t.EventBridgeParameters.Source,
			"detail-type": t.EventBridgeParameters.DetailType,
			"detail":      detail,
		})
		if err != nil {
			return err
		}
	}
	return s.opts.Targets.Send(ctx, t.Arn, message)
}

func (s *Service) call(ctx context.Context, message awslocal.Message, service, operation string, input []byte) ([]byte, error) {
	if s.opts.Call == nil {
		return nil, fmt.Errorf("aws-local cannot call %s:%s", service, operation)
	}
	return s.opts.Call(ctx, message, service, operation, input)
}

func (s *Service) callJSON(ctx context.Context, message awslocal.Message, service, operation string, params map[string]any) ([]byte, error) {
	data, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	return s.call(ctx, message, service, operation, data)
}

func (s *Service) runTask(ctx context.Context, t target, message awslocal.Message, id string) error {
	if t.EcsParameters == nil {
		return invalid("EcsParameters is required.")
	}
	params := map[string]any{"cluster": t.Arn, "clientToken": id}
	for key, value := range t.EcsParameters {
		switch key {
		case "":
			continue
		case "TaskDefinitionArn":
			params["taskDefinition"] = value
		case "TaskCount":
			params["count"] = value
		case "ReferenceId":
			params["referenceId"] = value
		default:
			params[strings.ToLower(key[:1])+key[1:]] = ecsFields(value)
		}
	}
	if len(message.Body) > 0 {
		var overrides map[string]any
		if err := json.Unmarshal(message.Body, &overrides); err != nil {
			return invalid("ECS task overrides must be valid JSON: %v", err)
		}
		params["overrides"] = ecsFields(overrides)
	}
	out, err := s.callJSON(ctx, message, "ecs", "RunTask", params)
	if err != nil {
		return err
	}
	var result struct {
		Failures []struct{ Reason, Detail string }
	}
	if err := json.Unmarshal(out, &result); err != nil {
		return err
	}
	if len(result.Failures) > 0 {
		failure := result.Failures[0]
		return protocol.Errorf(400, "RunTaskFailure", "%s %s", failure.Reason, failure.Detail)
	}
	return nil
}

// ecsFields converts Scheduler's modeled ECS fields into RunTask's wire names.
func ecsFields(value any) any {
	switch fields := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(fields))
		for key, child := range fields {
			if key != "" {
				out[strings.ToLower(key[:1])+key[1:]] = ecsFields(child)
			}
		}
		return out
	case []any:
		out := make([]any, len(fields))
		for i, child := range fields {
			out[i] = ecsFields(child)
		}
		return out
	default:
		return value
	}
}

func deadLetterTargetARN(raw string) string {
	arn, err := awslocal.ParseARN(raw)
	if err != nil {
		return raw
	}
	operation, ok := map[string]string{
		"lambda": "invoke", "sqs": "sendMessage", "sns": "publish", "states": "startExecution",
		"events": "putEvents", "kinesis": "putRecord", "firehose": "putRecord", "ecs": "runTask",
	}[arn.Service]
	if !ok {
		return raw
	}
	return "arn:" + arn.Partition + ":scheduler:::aws-sdk:" + arn.Service + ":" + operation
}
