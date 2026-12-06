package stack

import (
	"gcp-local/pkg/aws/iam"
	"gcp-local/pkg/aws/sts"
)

func init() {
	// IAM opens before STS, which reads its roles.
	register("iam", 10, func(s *Stack) error {
		svc := iam.Open(s.StateDir(), s.Creds, s.Clock())
		s.OnClose(svc.Close)
		s.Add("iam", svc.Table(), svc.Handler())
		s.Provide("iam", svc)
		return nil
	})
	register("sts", 11, func(s *Stack) error {
		identity := Get[*iam.Service](s, "iam")
		svc := sts.New(s.Creds, identity.RoleID, s.Clock())
		svc.SetMFAVerifier(identity.VerifyMFA)
		s.Add("sts", svc.Table(), svc.Handler())
		s.Edge.UnsignedActions("sts", sts.UnsignedActions...)
		s.Provide("sts", svc)
		return nil
	})
}
