package stack

import "github.com/6cclab/stackyard/pkg/aws/events"

func init() {
	register("events", 60, func(s *Stack) error {
		svc := events.Open(s.StateDir(), s.Targets, s.Clock())
		s.OnClose(svc.Close)
		s.OnTick(svc)
		s.Targets.Register("events", svc)
		s.Add("events", svc.Table(), svc.Handler(), events.TargetPrefix)
		s.Provide("events", svc)
		return nil
	})
}
