package stack

import (
	"context"
	"log"

	"github.com/6cclab/stackyard/pkg/aws/ec2"
	"github.com/6cclab/stackyard/pkg/aws/iam"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/aws/ssm"
	"github.com/6cclab/stackyard/pkg/aws/sts"
)

func init() {
	register("ec2", 43, func(s *Stack) error {
		identity := Get[*iam.Service](s, "iam")
		tokens := Get[*sts.Service](s, "sts")
		opts := ec2.Options{
			Endpoint: s.Endpoint,
			Profile: func(ctx context.Context, account, name string) (ec2.Profile, error) {
				p, err := identity.ResolveInstanceProfile(ctx, account, name)
				if err != nil {
					return ec2.Profile{}, err
				}
				out := ec2.Profile{Arn: p.Arn, ID: p.InstanceProfileId}
				if len(p.Roles) > 0 {
					out.RoleArn = p.Roles[0].Arn
					out.RoleName = p.Roles[0].RoleName
				}
				return out, nil
			},
			Credentials: func(ctx context.Context, role, source, account string) (ec2.Credentials, error) {
				c, err := tokens.IssueServiceRoleCredentials(ctx, role, "ec2.amazonaws.com", source, account)
				return ec2.Credentials{AccessKeyID: c.AccessKeyId, SecretAccessKey: c.SecretAccessKey, Token: c.SessionToken, Expiration: c.Expiration.Time}, err
			},
		}
		switch s.cfg.IAMEnforcement {
		case "enforce", "log":
			auth := iamAuthorization{stack: s, iam: identity, mode: s.cfg.IAMEnforcement}
			opts.CheckProfileRole = func(ctx context.Context, role string) error {
				caller := protocol.CallerFrom(ctx)
				principal, err := auth.principal(ctx, caller)
				if err != nil {
					return auth.failure("ec2", "aws-local couldn't evaluate the caller's IAM policies.")
				}
				scope := contextKeys(caller, principal, s.Now())
				scope["iam:PassedToService"] = []string{"ec2.amazonaws.com"}
				return auth.check(ctx, "ec2", makeRequest(caller, principal, "iam:PassRole", role, scope), principal.Policies)
			}
		}
		if s.cfg.Enabled("ec2") && s.cfg.EC2.InstanceContainers != "off" {
			opts.Runtime = s.Runtime()
		}
		Get[*ssm.Service](s, "ssm").SetPublicParameterResolver(ec2.PublicParameter)
		svc := ec2.Open(s.StateDir(), s.Clock(), opts)
		s.OnClose(svc.Close)
		s.Edge.SetVPCEndpoints(svc.LookupVPCEndpoint)
		s.OnTick(ec2Ticker{svc})
		s.Add("ec2", svc.Table(), svc.Handler())
		s.Provide("ec2", svc)
		s.Targets.Register("automate", svc)
		return nil
	})
}

type ec2Ticker struct{ *ec2.Service }

func (t ec2Ticker) Tick(ctx context.Context) {
	if err := t.Service.Tick(); err != nil {
		log.Printf("EC2 tick: %v", err)
	}
	t.PublishCPU(ctx)
}
