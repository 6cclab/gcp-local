package stack

import (
	"github.com/6cclab/stackyard/pkg/aws/s3"
	"github.com/6cclab/stackyard/pkg/aws/s3tables"
)

func init() {
	// S3 Tables opens after S3, which holds its tables' files.
	register("s3tables", 21, func(s *Stack) error {
		var store s3tables.Store
		if objects := Get[*s3.Service](s, "s3"); objects != nil {
			store = objects
		}
		svc := s3tables.Open(s.StateDir(), s.Clock(), store)
		s.OnClose(svc.Close)
		s.Add("s3tables", svc.Table(), svc.Handler())
		s.Provide("s3tables", svc)
		return nil
	})
}
