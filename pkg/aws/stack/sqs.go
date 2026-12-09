package stack

import "github.com/6cclab/stackyard/pkg/aws/sqs"

func init() {
	// SQS opens before the services that deliver to queues (SNS, EventBridge,
	// S3 notifications) and before Lambda, which reads them.
	register("sqs", 30, func(s *Stack) error {
		svc := sqs.Open(s.StateDir(), s.Clock())
		svc.SetEndpoint(s.Endpoint)
		s.OnClose(svc.Close)
		s.Add("sqs", svc.Table(), svc.Handler(), sqs.TargetPrefix)
		s.OnTick(svc)
		s.Targets.Register("sqs", svc)
		s.Provide("sqs", svc)
		return nil
	})
}
