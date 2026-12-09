package stack

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/ec2"
	"github.com/6cclab/stackyard/pkg/aws/iam"
	"github.com/6cclab/stackyard/pkg/aws/kms"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/aws/s3"
	"github.com/6cclab/stackyard/pkg/aws/ssm"
)

func init() {
	register("ssm", 42, func(s *Stack) error {
		svc, err := ssm.Open(s.StateDir(), s.Targets, s.Clock(), Get[*kms.Service](s, "kms"))
		if err != nil {
			return err
		}
		s.OnClose(svc.Close)
		s.Add("ssm", svc.Table(), svc.Handler(), ssm.TargetPrefix)
		s.Provide("ssm", svc)
		// CloudWatch alarm actions: OpsItems, Automation runs and
		// Incident Manager records in the outbox.
		s.Targets.Register("ssm", svc)
		s.Targets.Register("ssm-incidents", svc)
		return nil
	})
}

// alarmCaller is the caller of Systems Manager calls a CloudWatch alarm
// action makes (pkg/aws/ssm Receive).
const alarmCaller = "cloudwatch.amazonaws.com"

func (s *Stack) wireSSM() {
	if !s.cfg.Enabled("ssm") {
		return
	}
	svc := Get[*ssm.Service](s, "ssm")
	s.OnTick(svc)
	svc.SetSessionEndpoint(s.Endpoint)
	var allowed func(context.Context, ec2.ManagedGuest) bool
	auth := iamAuthorization{stack: s, iam: Get[*iam.Service](s, "iam"), mode: s.cfg.IAMEnforcement}
	if s.cfg.IAMEnforcement == "enforce" {
		allowed = func(ctx context.Context, g ec2.ManagedGuest) bool {
			if g.RoleARN == "" {
				return false
			}
			c := protocol.CallerFrom(ctx)
			c.Arn, c.AccessKey, c.UserID = g.RoleARN, "", g.RoleName
			principal, err := auth.principal(ctx, c)
			if err != nil {
				return false
			}
			resource := awslocal.MakeARN("ec2", c.Region, c.Account, "instance/"+g.ID)
			req := makeRequest(c, principal, "ssm:UpdateInstanceInformation", resource, contextKeys(c, principal, s.Now()))
			return auth.check(ctx, "ssm", req, principal.Policies) == nil
		}
	}
	svc.SetAutomationCaller(func(ctx context.Context, role, source, service, action string, params map[string]any) ([]byte, error) {
		service = strings.ToLower(service)
		if service == "cloudwatch" {
			service = "monitoring"
		}
		table := s.Tables[service]
		if table == nil || !s.cfg.Enabled(service) {
			return nil, fmt.Errorf("aws-local does not run %s", service)
		}
		c := protocol.CallerFrom(ctx)
		if role != "" {
			var err error
			ctx, err = auth.serviceRoleContext(ctx, role, serviceCall{source, c.Account, "ssm.amazonaws.com"}, c.Region)
			if err != nil {
				return nil, err
			}
		} else if c.Arn == alarmCaller && (auth.mode == "enforce" || auth.mode == "log") {
			// An alarm has no identity of its own to run steps as.
			return nil, fmt.Errorf("an Automation run started by a CloudWatch alarm needs an assumeRole")
		}
		if auth.mode == "enforce" || auth.mode == "log" {
			ctx = protocol.WithAuthorizer(ctx, auth.serviceAuthorizer(ctx, service))
		}
		body, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		return table.CallJSON(ctx, action, body)
	}, func(ctx context.Context, role string) error {
		c := protocol.CallerFrom(ctx)
		arn, err := awslocal.ParseARN(role)
		if err != nil || arn.Service != "iam" || !strings.HasPrefix(arn.Resource, "role/") || arn.Account != c.Account {
			return protocol.Errorf(400, "InvalidAutomationExecutionParametersException", "The service role must be an IAM role ARN in this account.")
		}
		// An alarm action passes no role of its own: the alarm's creator
		// named the runbook, whose assumeRole is checked when its steps run.
		if auth.mode != "enforce" && auth.mode != "log" || c.Arn == alarmCaller {
			return nil
		}
		principal, err := auth.principal(ctx, c)
		if err != nil {
			return auth.failure("ssm", "aws-local couldn't evaluate the caller's IAM policies.")
		}
		keys := contextKeys(c, principal, s.Now())
		keys["iam:PassedToService"] = []string{"ssm.amazonaws.com"}
		return auth.check(ctx, "ssm", makeRequest(c, principal, "iam:PassRole", role, keys), principal.Policies)
	})
	if s.cfg.Enabled("ec2") {
		svc.SetManagedInstances(Get[*ec2.Service](s, "ec2"), allowed)
	}
	var logs *protocol.Table
	if s.cfg.Enabled("logs") {
		logs = s.Tables["logs"]
	}
	if s.cfg.Enabled("s3") {
		svc.SetCommandOutput(Get[*s3.Service](s, "s3"), logs)
	} else {
		svc.SetCommandOutput(nil, logs)
	}
	s.Edge.HandlePathPrefix(ssm.SessionPath, svc.SessionHandler())
}

func (s *Stack) ssmResourceFields(ctx context.Context, operation string, fields map[string]any) error {
	switch operation {
	case "SendCommand", "CreateAssociation", "UpdateAssociation":
		if fields["InstanceIds"] != nil || fields["InstanceId"] != nil || fields["Targets"] == nil {
			return nil
		}
		raw, err := json.Marshal(fields["Targets"])
		if err != nil {
			return err
		}
		var targets []ssm.Target
		if err := json.Unmarshal(raw, &targets); err != nil {
			return err
		}
		ids, err := Get[*ssm.Service](s, "ssm").AuthorizationTargets(ctx, targets)
		if err != nil {
			return err
		}
		fields["InstanceIds"] = ids
	}
	return nil
}
