package stack

import (
	"slices"

	"github.com/6cclab/stackyard/pkg/aws/cognito"
	"github.com/6cclab/stackyard/pkg/aws/sts"
)

func init() {
	// User pools call Lambda functions for their triggers and write codes to
	// their own outbox. Both are provided by name: the Cognito service is the
	// token verifier other services (API Gateway authorizers) look up as
	// "cognito-idp".
	register("cognito-idp", 72, func(s *Stack) error {
		svc := cognito.Open(s.StateDir(), cognito.Options{Now: s.Clock(), Targets: s.Targets, Endpoint: s.Endpoint})
		s.OnClose(svc.Close)
		s.OnTick(svc)
		s.Add("cognito-idp", svc.Table(), svc.Handler(), cognito.TargetPrefix)
		if !slices.Contains(s.cfg.Disabled, "cognito-idp") {
			s.Edge.HandlePath(cognito.HTTPMatch, svc.HTTPHandler())
		}
		s.Provide("cognito-idp", svc)
		return nil
	})
	// Identity pools check user pool tokens against the pools' keys and get
	// credentials from STS.
	register("cognito-identity", 73, func(s *Stack) error {
		svc := cognito.NewIdentity(Get[*cognito.Service](s, "cognito-idp"), Get[*sts.Service](s, "sts"))
		s.Add("cognito-identity", svc.Table(), svc.Handler(), cognito.IdentityTargetPrefix)
		s.Provide("cognito-identity", svc)
		return nil
	})
}
