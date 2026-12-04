package stack

import (
	"gcp-local/pkg/aws/dynamodb"
	"gcp-local/pkg/aws/lambda"
	"gcp-local/pkg/aws/logs"
	"gcp-local/pkg/aws/s3"
	"gcp-local/pkg/aws/sqs"
)

func init() {
	register("lambda", 62, func(s *Stack) error {
		svc, err := lambda.Open(s.StateDir(), lambda.Options{
			Runtime: s.Runtime(), Now: s.Clock(), Endpoint: s.Endpoint,
			Logs: Get[*logs.Service](s, "logs"), Queues: Get[*sqs.Service](s, "sqs"),
			Streams: Get[*dynamodb.Service](s, "dynamodb"), Objects: Get[*s3.Service](s, "s3"),
		})
		if err != nil {
			return err
		}
		s.Add("lambda", svc.Table(), svc.Handler())
		s.OnTick(svc)
		s.Targets.Register("lambda", svc)
		s.OnClose(svc.Close)
		s.Provide("lambda", svc)
		return nil
	})
}
