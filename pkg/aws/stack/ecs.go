package stack

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/ecs"
	"github.com/6cclab/stackyard/pkg/aws/iam"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/aws/sts"
)

func init() {
	register("ecs", 64, func(s *Stack) error {
		stsService := Get[*sts.Service](s, "sts")
		opts := ecs.Options{
			RegisterTargets: s.registerTargets,
			TargetHealth:    s.targetHealth,
			Runtime:         s.Runtime(), Endpoint: s.Endpoint,
			IssueRole: func(ctx context.Context, c protocol.Caller, role, source string) (ecs.RoleCredentials, error) {
				creds, err := stsService.IssueServiceRoleCredentials(ctx, role, "ecs-tasks.amazonaws.com", source, c.Account)
				return ecs.RoleCredentials{AccessKeyID: creds.AccessKeyId, SecretAccessKey: creds.SecretAccessKey,
					Token: creds.SessionToken, Expiration: creds.Expiration.Time}, err
			},
			Call: func(ctx context.Context, c protocol.Caller, service, action string, body []byte) ([]byte, error) {
				table := s.Tables[service]
				if table == nil || slices.Contains(s.cfg.Disabled, service) {
					return nil, fmt.Errorf("%s is unavailable", service)
				}
				c = s.ecsCaller(c)
				ctx = protocol.WithCaller(ctx, c)
				if a, ok := s.ecsAuthorization(); ok {
					ctx = protocol.WithAuthorizer(ctx, a.serviceAuthorizer(ctx, service))
				}
				return table.CallJSON(ctx, action, body)
			},
			Authorize: func(ctx context.Context, c protocol.Caller, action, resource string) error {
				if slices.Contains(s.cfg.Disabled, "ecr") {
					return fmt.Errorf("ecr is unavailable")
				}
				a, ok := s.ecsAuthorization()
				if !ok {
					return nil
				}
				if c.AccessKey == "" {
					return a.failure("ecr", "The task execution role is required to pull from ECR.")
				}
				c = s.ecsCaller(c)
				p, err := a.principal(ctx, c)
				if err != nil {
					return err
				}
				service, _, _ := strings.Cut(action, ":")
				return a.check(ctx, service, makeRequest(c, p, action, resource, contextKeys(c, p, s.Now())), p.Policies)
			},
		}
		svc := ecs.Open(s.StateDir(), s.Clock(), opts)
		s.Add("ecs", svc.Table(), svc.Handler(), ecs.TargetPrefix)
		if !slices.Contains(s.cfg.Disabled, "ecs") {
			s.Edge.HandlePathPrefix(ecs.CredentialsPath, svc.CredentialsHandler())
			s.OnTick(svc)
		}
		s.OnClose(svc.Close)
		s.Provide("ecs", svc)
		return nil
	})
}

func (s *Stack) ecsCaller(c protocol.Caller) protocol.Caller {
	if id, ok := s.Creds.Lookup(c.AccessKey); ok {
		c.Arn, c.Account, c.UserID = id.Arn, id.Account, id.UserID
	}
	return c
}

func (s *Stack) ecsAuthorization() (iamAuthorization, bool) {
	mode := s.cfg.IAMEnforcement
	if mode != "enforce" && mode != "log" {
		return iamAuthorization{}, false
	}
	return iamAuthorization{stack: s, iam: Get[*iam.Service](s, "iam"), mode: mode}, true
}
