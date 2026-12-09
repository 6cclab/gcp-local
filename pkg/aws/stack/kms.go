package stack

import "github.com/6cclab/stackyard/pkg/aws/kms"

func init() {
	// KMS opens before the services that keep values under a customer key
	// (Secrets Manager, SSM), which resolve their KmsKeyId through it.
	register("kms", 40, func(s *Stack) error {
		svc, err := kms.Open(s.StateDir(), s.Targets, s.Clock())
		if err != nil {
			return err
		}
		s.OnClose(svc.Close)
		s.OnTick(svc)
		s.Add("kms", svc.Table(), svc.Handler(), kms.TargetPrefix)
		s.Provide("kms", svc)
		return nil
	})
}
