package stack

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/cloudwatch"
	"github.com/6cclab/stackyard/pkg/aws/iam"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/aws/scheduler"
)

func init() {
	register("scheduler", 75, func(s *Stack) error {
		options := scheduler.Options{Targets: s.Targets, Call: s.schedulerCall, Random: s.opts.SchedulerRandom}
		if !slices.Contains(s.cfg.Disabled, "monitoring") {
			options.Metrics = Get[*cloudwatch.Service](s, "monitoring")
		}
		svc := scheduler.Open(s.StateDir(), s.Clock(), options)
		s.OnClose(svc.Close)
		s.Add("scheduler", svc.Table(), svc.Handler())
		s.Provide("scheduler", svc)
		if !slices.Contains(s.cfg.Disabled, "scheduler") {
			s.OnTick(svc)
		}
		return nil
	})
}

func (s *Stack) schedulerCall(ctx context.Context, message awslocal.Message, service, operation string, input []byte) ([]byte, error) {
	switch service {
	case "sfn", "stepfunctions":
		service = "states"
	case "eventbridge":
		service = "events"
	case "cloudwatch":
		service = "monitoring"
	case "cloudwatchlogs":
		service = "logs"
	}
	table := s.Tables[service]
	if table == nil || slices.Contains(s.cfg.Disabled, service) {
		return nil, fmt.Errorf("service %s is unavailable", service)
	}
	if s.cfg.IAMEnforcement == "log" || s.cfg.IAMEnforcement == "enforce" {
		c := protocol.CallerFrom(ctx)
		a := iamAuthorization{stack: s, iam: Get[*iam.Service](s, "iam"), mode: s.cfg.IAMEnforcement}
		call := serviceCall{message.Source, c.Account, "scheduler.amazonaws.com"}
		var err error
		ctx, err = a.serviceRoleContext(ctx, message.RoleARN, call, c.Region)
		if err != nil {
			return nil, err
		}
		ctx = protocol.WithAuthorizer(ctx, a.serviceAuthorizer(ctx, service))
	}
	// SDK integration inputs use model member names. These service tables
	// accept lower-camel wire names for their top-level request fields.
	if service == "states" || service == "ecs" {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(input, &fields); err != nil {
			return nil, protocol.Errorf(400, "SerializationException", "%v", err)
		}
		wire := make(map[string]json.RawMessage, len(fields))
		for name, value := range fields {
			if name != "" {
				wire[strings.ToLower(name[:1])+name[1:]] = value
			}
		}
		var err error
		input, err = json.Marshal(wire)
		if err != nil {
			return nil, err
		}
	}
	return table.CallJSON(ctx, operation, input)
}

// Scheduler assumes a role with the schedule group as aws:SourceArn.
func schedulerGroupSource(source string) string {
	arn, err := awslocal.ParseARN(source)
	if err != nil || arn.Service != "scheduler" {
		return source
	}
	path, ok := strings.CutPrefix(arn.Resource, "schedule/")
	group, _, hasSchedule := strings.Cut(path, "/")
	if !ok || !hasSchedule {
		return source
	}
	arn.Resource = "schedule-group/" + group
	return arn.String()
}
