package apigateway

import (
	"context"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

func (s *Service) requestMetrics(ctx context.Context, loc location, dimension, api, stage string, status int, started time.Time) {
	if s.metricSink == nil {
		return
	}
	var metrics []awslocal.Metric
	for _, dims := range []map[string]string{{dimension: api}, {dimension: api, "Stage": stage}} {
		add := func(name, unit string, v float64) {
			metrics = append(metrics, awslocal.Metric{Namespace: "AWS/ApiGateway", Name: name, Unit: unit, Dimensions: dims, Timestamp: started, Value: v})
		}
		clientError, serverError := 0.0, 0.0
		if status >= 500 {
			serverError = 1
		} else if status >= 400 {
			clientError = 1
		}
		add("Count", "Count", 1)
		add("Latency", "Milliseconds", max(0, float64(s.now().Sub(started))/float64(time.Millisecond)))
		if dimension == "ApiId" {
			add("4xx", "Count", clientError)
			add("5xx", "Count", serverError)
		} else {
			add("4XXError", "Count", clientError)
			add("5XXError", "Count", serverError)
		}
	}
	_ = s.metricSink.EmitMetrics(context.WithoutCancel(ctx), loc.account, loc.region, metrics...)
}
