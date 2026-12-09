package stack

import (
	"slices"

	"github.com/6cclab/stackyard/pkg/aws/dynamodb"
	"github.com/6cclab/stackyard/pkg/aws/kinesis"
	"github.com/6cclab/stackyard/pkg/aws/lambda"
	"github.com/6cclab/stackyard/pkg/aws/logs"
	"github.com/6cclab/stackyard/pkg/aws/s3"
	"github.com/6cclab/stackyard/pkg/aws/sqs"
)

func init() {
	register("lambda", 62, func(s *Stack) error {
		opts := lambda.Options{
			Runtime: s.Runtime(), Now: s.Clock(), Endpoint: s.Endpoint,
			Logs: Get[*logs.Service](s, "logs"), Queues: Get[*sqs.Service](s, "sqs"),
			Streams: Get[*dynamodb.Service](s, "dynamodb"), Objects: Get[*s3.Service](s, "s3"),
		}
		if source := Get[*kinesis.Service](s, "kinesis"); source != nil {
			opts.Kinesis = source
		}
		svc, err := lambda.Open(s.StateDir(), opts)
		if err != nil {
			return err
		}
		s.Add("lambda", svc.Table(), svc.Handler())
		if !slices.Contains(s.cfg.Disabled, "lambda") {
			svc.RegisterHTTP(s.Edge)
		}
		s.OnTick(svc)
		s.Targets.Register("lambda", svc)
		// Destinations of async invocations; without this they only work with IAM enforcement on.
		svc.SetDestinationTargets(s.Targets)
		s.OnClose(svc.Close)
		s.Provide("lambda", svc)
		return nil
	})
}
