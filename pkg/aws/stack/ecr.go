package stack

import (
	"github.com/6cclab/stackyard/pkg/aws/ecr"
	"github.com/6cclab/stackyard/pkg/aws/secretsmanager"
)

func init() {
	register("ecr", 45, func(s *Stack) error {
		svc := ecr.Open(s.StateDir(), s.Clock())
		svc.SetEndpoint(s.Endpoint)
		if secrets := Get[*secretsmanager.Service](s, "secretsmanager"); secrets != nil {
			svc.SetSecretReader(secrets)
		}
		s.OnClose(svc.Close)
		s.OnTick(svc)
		s.Add("ecr", svc.Table(), svc.Handler(), ecr.TargetPrefix)
		s.Edge.Registry(svc.Registry())
		s.Provide("ecr", svc)
		return nil
	})
}
