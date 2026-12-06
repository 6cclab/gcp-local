package stack

import (
	"context"

	"gcp-local/pkg/aws/autoscaling"
	"gcp-local/pkg/aws/cloudwatch"
	"gcp-local/pkg/aws/ec2"
	"gcp-local/pkg/aws/iam"
	"gcp-local/pkg/aws/protocol"
)

func init() {
	register("autoscaling", 71, func(s *Stack) error {
		opts := autoscaling.Options{
			RegisterTargets: s.registerTargets,
			EC2:             Get[*ec2.Service](s, "ec2"),
			CloudWatch:      Get[*cloudwatch.Service](s, "monitoring").Table(),
			Targets:         s.Targets,
			EnsureServiceRole: func(ctx context.Context) error {
				identity := Get[*iam.Service](s, "iam").Table()
				ctx = protocol.WithAuthorizer(ctx, nil)
				const name = "AWSServiceRoleForAutoScaling"
				if _, err := identity.CallJSON(ctx, "GetRole", []byte(`{"RoleName":"`+name+`"}`)); err == nil {
					return nil
				} else if protocol.AsError(err).Code != "NoSuchEntity" {
					return err
				}
				_, err := identity.CallJSON(ctx, "CreateServiceLinkedRole", []byte(`{"AWSServiceName":"autoscaling.amazonaws.com"}`))
				if err != nil && protocol.AsError(err).Code == "EntityAlreadyExists" {
					return nil
				}
				return err
			},
		}
		svc := autoscaling.Open(s.StateDir(), s.Clock(), opts)
		s.OnClose(svc.Close)
		if s.cfg.Enabled("autoscaling") {
			s.OnTick(svc)
			s.Targets.Register("autoscaling", svc)
		}
		s.Add("autoscaling", svc.Table(), svc.Handler())
		s.Provide("autoscaling", svc)
		return nil
	})
}
