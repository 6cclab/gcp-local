package stack

import (
	"github.com/6cclab/stackyard/pkg/aws/firehose"
	"github.com/6cclab/stackyard/pkg/aws/kinesis"
	"github.com/6cclab/stackyard/pkg/aws/kms"
	"github.com/6cclab/stackyard/pkg/aws/s3"
)

func init() {
	// Firehose opens after S3, which its delivery streams write to.
	register("firehose", 61, func(s *Stack) error {
		svc := firehose.Open(s.StateDir(), s.Clock())
		if source := Get[*kinesis.Service](s, "kinesis"); source != nil {
			svc.SetKinesisReader(source)
		}
		svc.SetTargets(s.Targets)
		if keys := Get[*kms.Service](s, "kms"); keys != nil {
			svc.SetKeyService(keys)
		}
		svc.SetObjectWriter(Get[*s3.Service](s, "s3"))
		s.OnClose(svc.Close)
		s.OnTick(svc)
		s.Targets.Register("firehose", svc)
		s.Add("firehose", svc.Table(), svc.Handler(), firehose.TargetPrefix)
		s.Provide("firehose", svc)
		return nil
	})
}
