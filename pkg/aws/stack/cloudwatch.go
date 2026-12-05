package stack

import (
	"slices"

	"gcp-local/pkg/aws/cloudwatch"
	"gcp-local/pkg/aws/lambda"
	"gcp-local/pkg/aws/logs"
	"gcp-local/pkg/aws/sqs"
)

func init() {
	register("monitoring", 70, func(s *Stack) error {
		svc := cloudwatch.Open(s.StateDir(), s.Clock())
		svc.SetTargets(s.Targets)
		// Sources can still emit while they close.
		s.closers = append([]func() error{svc.Close}, s.closers...)
		s.OnTick(svc)
		s.Add("monitoring", svc.Table(), svc.Handler(), cloudwatch.TargetPrefix)
		if !slices.Contains(s.cfg.Disabled, "monitoring") {
			s.Tables["cloudwatch"] = svc.Table()
			Get[*logs.Service](s, "logs").SetMetricSink(svc)
			Get[*sqs.Service](s, "sqs").SetMetricSink(svc)
			Get[*lambda.Service](s, "lambda").SetMetricSink(svc)
		}
		s.Provide("monitoring", svc)
		return nil
	})
}
