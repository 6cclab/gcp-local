package stack

import "gcp-local/pkg/aws/kinesis"

func init() {
	register("kinesis", 55, func(s *Stack) error {
		svc := kinesis.Open(s.StateDir(), s.Clock())
		s.Add("kinesis", svc.Table(), svc.Handler(), kinesis.TargetPrefix)
		s.OnTick(svc)
		s.Targets.Register("kinesis", svc)
		s.OnClose(svc.Close)
		s.Provide("kinesis", svc)
		return nil
	})
}
