package stack

import (
	"context"
	"fmt"
	"strings"

	"gcp-local/pkg/aws/awslocal"
	"gcp-local/pkg/aws/iam"
	"gcp-local/pkg/aws/kms"
	"gcp-local/pkg/aws/protocol"
	"gcp-local/pkg/aws/ssm"
)

func init() {
	register("ssm", 42, func(s *Stack) error {
		svc, err := ssm.Open(s.StateDir(), s.Targets, s.Clock(), Get[*kms.Service](s, "kms"))
		if err != nil {
			return err
		}
		svc.SetAutomationInvoker(func(ctx context.Context, role, source, service, op string, input []byte) error {
			service = strings.TrimPrefix(service, "aws:")
			if service == "cloudwatch" {
				service = "monitoring"
			}
			table := s.Tables[service]
			if table == nil {
				return fmt.Errorf("service %s is unavailable", service)
			}
			if s.cfg.IAMEnforcement == "enforce" || s.cfg.IAMEnforcement == "log" {
				a := iamAuthorization{stack: s, iam: Get[*iam.Service](s, "iam"), mode: s.cfg.IAMEnforcement}
				c := protocol.CallerFrom(ctx)
				if role != "" {
					if c.Arn != "cloudwatch.amazonaws.com" {
						principal, err := a.principal(ctx, c)
						if err != nil {
							return err
						}
						scope := contextKeys(c, principal, s.Now())
						scope["iam:PassedToService"] = []string{"ssm.amazonaws.com"}
						if err := a.check(ctx, "ssm", makeRequest(c, principal, "iam:PassRole", role, scope), principal.Policies); err != nil {
							return err
						}
					}
					roleARN, err := awslocal.ParseARN(role)
					if err != nil || roleARN.Service != "iam" || roleARN.Account != c.Account {
						return fmt.Errorf("Automation assumeRole must be a role in account %s", c.Account)
					}

					ctx, err = a.serviceRoleContext(ctx, role, serviceCall{source, c.Account, "ssm.amazonaws.com"}, c.Region)
					if err != nil {
						return err
					}
				} else if c.Arn == "cloudwatch.amazonaws.com" {
					return fmt.Errorf("alarm-triggered Automation requires an assumeRole")
				}
				ctx = protocol.WithAuthorizer(ctx, a.serviceAuthorizer(ctx, service))
			}
			if service == "ssm" && op == "StartAutomationExecution" {
				return fmt.Errorf("nested Automation executions are unsupported")
			}
			_, err := table.CallJSON(ctx, op, input)
			return err
		})
		s.OnClose(svc.Close)
		s.Targets.Register("ssm", svc)
		s.Targets.Register("ssm-incidents", svc)
		s.Add("ssm", svc.Table(), svc.Handler(), ssm.TargetPrefix)
		s.Provide("ssm", svc)
		return nil
	})
}
