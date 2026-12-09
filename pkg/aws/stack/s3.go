package stack

import "github.com/6cclab/stackyard/pkg/aws/s3"

func init() {
	register("s3", 20, func(s *Stack) error {
		svc, err := s3.Open(s.StateDir(), s.Targets, s.Clock())
		if err != nil {
			return err
		}
		s.OnClose(svc.Close)
		s.OnTick(svc)
		svc.SetDockerCallbacks(true)
		// S3 is the edge's fallback, so it's served for any request no
		// other service claims.
		s.Add("s3", svc.Table(), svc.Handler())
		s.Provide("s3", svc)
		return nil
	})
}
