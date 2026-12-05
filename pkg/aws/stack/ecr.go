package stack

import "gcp-local/pkg/aws/ecr"

func init() {
	register("ecr", 45, func(s *Stack) error {
		svc := ecr.Open(s.StateDir(), s.Clock())
		svc.SetEndpoint(s.Endpoint)
		s.OnClose(svc.Close)
		s.OnTick(svc)
		s.Add("ecr", svc.Table(), svc.Handler(), ecr.TargetPrefix)
		s.Edge.Registry(svc.Registry())
		s.Provide("ecr", svc)
		return nil
	})
}
