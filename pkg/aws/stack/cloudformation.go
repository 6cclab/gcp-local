package stack

import (
	"gcp-local/pkg/aws/cloudformation"
	"gcp-local/pkg/containers"
)

func init() {
	register("cloudformation", 1000, func(s *Stack) error {
		_, docker := s.Runtime().(*containers.Docker)
		svc := cloudformation.Open(s.StateDir(), s.Clock(), cloudformation.Options{
			Tables: s.Tables, Endpoint: s.Endpoint, Random: s.opts.CloudFormationRandom, ContainerCallbacks: docker,
		})
		s.OnClose(svc.Close)
		s.OnTick(svc)
		s.Add("cloudformation", svc.Table(), svc.Handler())
		s.Provide("cloudformation", svc)
		return nil
	})
}
