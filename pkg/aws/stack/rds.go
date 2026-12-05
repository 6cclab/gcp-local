package stack

import "gcp-local/pkg/aws/rds"

func init() {
	register("rds", 46, func(s *Stack) error {
		svc := rds.Open(s.StateDir(), s.Clock(), rds.Options{Runtime: s.Runtime(), Credentials: s.Creds})
		s.Add("rds", svc.Table(), svc.Handler())
		s.OnTick(svc)
		s.OnClose(svc.Close)
		s.Provide("rds", svc)
		return nil
	})
}
