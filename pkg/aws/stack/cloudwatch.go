package stack

import (
	"github.com/6cclab/stackyard/pkg/aws/awslocal"

	"github.com/6cclab/stackyard/pkg/aws/cloudwatch"
	"github.com/6cclab/stackyard/pkg/aws/logs"
)

func init() {
	register("monitoring", 70, func(s *Stack) error {
		svc := cloudwatch.Open(s.StateDir(), s.Clock())
		svc.SetTargets(s.Targets)
		// Sources can still emit while they close.
		s.closers = append([]func() error{svc.Close}, s.closers...)
		s.OnTick(svc)
		s.Add("monitoring", svc.Table(), svc.Handler(), cloudwatch.TargetPrefix)
		if s.cfg.Enabled("monitoring") {
			s.Tables["cloudwatch"] = svc.Table()
			if s.cfg.Enabled("logs") {
				if logService := Get[*logs.Service](s, "logs"); logService != nil {
					svc.SetLogEventReader(logService)
				}
			}
			for _, name := range []string{"logs", "sqs", "lambda", "sns", "kinesis", "apigateway", "apigatewayv2", "states", "dynamodb", "s3", "ec2"} {
				if producer, ok := s.services[name].(interface{ SetMetricSink(awslocal.MetricSink) }); ok && s.cfg.Enabled(name) {
					producer.SetMetricSink(svc)
				}
			}
		}
		s.Provide("monitoring", svc)
		return nil
	})
}
