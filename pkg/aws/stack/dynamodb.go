package stack

import "github.com/6cclab/stackyard/pkg/aws/dynamodb"

func init() {
	register("dynamodb", 40, func(s *Stack) error {
		svc, err := dynamodb.Open(s.StateDir(), dynamodb.Options{Runtime: s.Runtime(), Now: s.Clock()})
		if err != nil {
			return err
		}
		s.OnClose(svc.Close)
		s.Add("dynamodb", svc.Table(), svc.Handler(), dynamodb.TargetPrefix, dynamodb.StreamsPrefix)
		s.Provide("dynamodb", svc)
		return nil
	})
}
