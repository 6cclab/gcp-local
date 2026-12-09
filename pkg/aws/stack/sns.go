package stack

import "github.com/6cclab/stackyard/pkg/aws/sns"

func init() {
	// SNS opens after SQS so subscriptions can deliver to queues; both go
	// through s.Targets, which also lets later services publish to topics.
	register("sns", 31, func(s *Stack) error {
		svc := sns.Open(s.StateDir(), s.Targets, s.Clock(), nil)
		svc.SetEndpoint(s.Endpoint)
		svc.SetSandbox(s.cfg.Sandbox)
		s.OnClose(svc.Close)
		s.Add("sns", svc.Table(), svc.Handler())
		// The links in a confirmation or notification carry no credentials.
		s.Edge.UnsignedActions("sns", "ConfirmSubscription", "Unsubscribe")
		s.OnTick(svc)
		s.Targets.Register("sns", svc)
		s.Provide("sns", svc)
		return nil
	})
}
