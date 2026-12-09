package stack

import "github.com/6cclab/stackyard/pkg/aws/logs"

func init() {
	// Logs opens early so Lambda, which writes a function's output through
	// the "logs" service, finds it.
	register("logs", 50, func(s *Stack) error {
		svc := logs.Open(s.StateDir(), s.Targets, s.Clock())
		s.OnClose(svc.Close)
		s.OnTick(svc)
		s.Add("logs", svc.Table(), svc.Handler(), logs.TargetPrefix)
		s.Provide("logs", svc)
		return nil
	})
}
