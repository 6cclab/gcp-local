package stack

import "gcp-local/pkg/aws/ses"

func init() {
	register("ses", 70, func(s *Stack) error {
		svc := ses.Open(s.StateDir(), s.Clock())
		svc.SetTargets(s.Targets)
		s.OnTick(svc)
		s.OnClose(svc.Close)
		s.Add("ses", svc.Table(), svc.Handler())
		s.Provide("ses", svc)
		return nil
	})
}
