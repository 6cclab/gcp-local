package stack

import (
	"slices"

	"github.com/6cclab/stackyard/pkg/aws/sfn"
)

func init() {
	register("states", 63, func(s *Stack) error {
		svc := sfn.Open(s.StateDir(), s.Clock())
		svc.SetTables(s.Tables)
		s.OnClose(svc.Close)
		s.OnTick(svc)
		s.Add("states", svc.Table(), svc.Handler(), sfn.TargetPrefix)
		if !slices.Contains(s.cfg.Disabled, "states") {
			s.Targets.Register("states", svc)
		}
		s.Provide("states", svc)
		return nil
	})
}
