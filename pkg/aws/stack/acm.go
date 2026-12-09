package stack

import (
	"context"

	"github.com/6cclab/stackyard/pkg/aws/acm"
	"github.com/6cclab/stackyard/pkg/aws/elbv2"
	"github.com/6cclab/stackyard/pkg/aws/route53"
)

func init() {
	register("acm", 73, func(s *Stack) error {
		opts := acm.Options{LockUsers: func(ctx context.Context, arn string) ([]string, func()) {
			if !s.cfg.Enabled(elbv2.Name) {
				return nil, func() {}
			}
			return Get[*elbv2.Service](s, elbv2.Name).LockCertificateUsers(ctx, arn)
		}}
		if s.cfg.Enabled("route53") {
			opts.HasCNAME = Get[*route53.Service](s, "route53").HasCNAME
		}
		svc := acm.Open(s.StateDir(), s.Clock(), opts)
		s.OnClose(svc.Close)
		s.Add("acm", svc.Table(), svc.Handler(), acm.TargetPrefix)
		s.Provide("acm", svc)
		return nil
	})
}
