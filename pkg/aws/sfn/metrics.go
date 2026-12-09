package sfn

import (
	"context"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/sfn/asl"
)

func (s *Service) executionMetrics(e *execution) {
	if s.metricSink == nil || len(e.pendingMetrics) == 0 {
		return
	}
	dims := map[string]string{"StateMachineArn": asl.String(e.data, "stateMachineArn")}
	now := s.now()
	metrics := make([]awslocal.Metric, 0, len(e.pendingMetrics)+1)
	for _, name := range e.pendingMetrics {
		metrics = append(metrics, awslocal.Metric{Namespace: "AWS/States", Name: name, Unit: "Count", Dimensions: dims, Timestamp: now, Value: 1})
		if name != "ExecutionsStarted" {
			elapsed := 1000 * (asl.Number(e.data["stopDate"]) - asl.Number(e.data["startDate"]))
			metrics = append(metrics, awslocal.Metric{Namespace: "AWS/States", Name: "ExecutionTime", Unit: "Milliseconds", Dimensions: dims, Timestamp: now, Value: max(0, elapsed)})
		}
	}
	_ = s.metricSink.EmitMetrics(context.Background(), e.store.caller.Account, e.store.caller.Region, metrics...)
	e.pendingMetrics = nil
}
