package stack

import "gcp-local/pkg/aws/elasticache"

func init() {
	register("elasticache", 65, func(s *Stack) error {
		svc := elasticache.Open(s.StateDir(), s.Clock(), s.Runtime(), nil)
		s.OnClose(svc.Close)
		s.OnTick(svc)
		s.Add("elasticache", svc.Table(), svc.Handler())
		for _, action := range svc.Table().Names() {
			s.Edge.UnsignedActions("elasticache", action)
		}
		s.Provide("elasticache", svc)
		return nil
	})
}
