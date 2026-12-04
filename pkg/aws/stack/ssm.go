package stack

import (
	"gcp-local/pkg/aws/kms"
	"gcp-local/pkg/aws/ssm"
)

func init() {
	register("ssm", 42, func(s *Stack) error {
		svc, err := ssm.Open(s.StateDir(), s.Targets, s.Clock(), Get[*kms.Service](s, "kms"))
		if err != nil {
			return err
		}
		s.OnClose(svc.Close)
		s.Add("ssm", svc.Table(), svc.Handler(), ssm.TargetPrefix)
		s.Provide("ssm", svc)
		return nil
	})
}
