package stack

import (
	"gcp-local/pkg/aws/kms"
	"gcp-local/pkg/aws/secretsmanager"
)

func init() {
	register("secretsmanager", 41, func(s *Stack) error {
		svc, err := secretsmanager.Open(s.StateDir(), s.Targets, s.Clock(), Get[*kms.Service](s, "kms"))
		if err != nil {
			return err
		}
		s.OnClose(svc.Close)
		s.OnTick(svc)
		s.Add("secretsmanager", svc.Table(), svc.Handler(), secretsmanager.TargetPrefix)
		s.Provide("secretsmanager", svc)
		return nil
	})
}
