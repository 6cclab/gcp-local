package stack

import (
	"context"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/cloudformation"
	"github.com/6cclab/stackyard/pkg/aws/iam"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/containers"
)

func init() {
	register("cloudformation", 1000, func(s *Stack) error {
		_, docker := s.Runtime().(*containers.Docker)
		svc := cloudformation.Open(s.StateDir(), s.Clock(), cloudformation.Options{
			Tables: s.Tables, Endpoint: s.Endpoint, Random: s.opts.CloudFormationRandom, ContainerCallbacks: docker, Authorization: s.cloudFormationAuthorization(),
		})
		s.OnClose(svc.Close)
		s.OnTick(svc)
		s.Add("cloudformation", svc.Table(), svc.Handler())
		s.Provide("cloudformation", svc)
		return nil
	})
}

func (s *Stack) cloudFormationAuthorization() *cloudformation.Authorization {
	if s.cfg.IAMEnforcement != "log" && s.cfg.IAMEnforcement != "enforce" {
		return nil
	}
	a := iamAuthorization{stack: s, iam: Get[*iam.Service](s, "iam"), mode: s.cfg.IAMEnforcement}
	return &cloudformation.Authorization{
		Capture: func(ctx context.Context, role string) cloudformation.OperationIdentity {
			caller := protocol.CallerFrom(ctx)
			if role != "" {
				return cloudformation.OperationIdentity{RoleARN: role}
			}
			session, _ := a.session(ctx, caller.AccessKey)
			return cloudformation.OperationIdentity{PrincipalARN: caller.Arn, UserID: caller.UserID,
				Authenticated: caller.AccessKey != "", Session: session}
		},
		AssumeRole: func(ctx context.Context, role, source string) (context.Context, error) {
			arn, err := awslocal.ParseARN(source)
			if err != nil {
				return ctx, err
			}
			roleARN, err := awslocal.ParseARN(role)
			if err != nil || roleARN.Account != arn.Account {
				return ctx, protocol.Invalid("Cross-account pass role is not allowed.")
			}
			return a.serviceRoleContext(ctx, role, serviceCall{source, arn.Account, "cloudformation.amazonaws.com"}, arn.Region)
		},
		Authorizer: a.serviceAuthorizer,
	}
}
