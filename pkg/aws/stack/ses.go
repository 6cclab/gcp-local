package stack

import (
	"github.com/6cclab/stackyard/pkg/aws/lambda"
	"github.com/6cclab/stackyard/pkg/aws/s3"
	"github.com/6cclab/stackyard/pkg/aws/ses"
)

func init() {
	register("ses", 70, func(s *Stack) error {
		svc := ses.Open(s.StateDir(), s.Clock())
		svc.SetTargets(s.Targets)
		svc.SetSandbox(s.cfg.Sandbox)
		if objects := Get[*s3.Service](s, "s3"); objects != nil {
			svc.SetObjectWriter(objects)
		}
		if functions := Get[*lambda.Service](s, "lambda"); functions != nil {
			svc.SetInvoker(functions)
		}
		s.OnTick(svc)
		s.OnClose(svc.Close)
		s.Add("ses", svc.Table(), svc.Handler())
		s.Provide("ses", svc)
		return nil
	})
}
