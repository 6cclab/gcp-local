package awslocal

import (
	"context"
	"time"
)

// Metric is a datapoint emitted by a local AWS service.
type Metric struct {
	Namespace, Name, Unit string
	Dimensions            map[string]string
	Timestamp             time.Time
	Value                 float64
}

// MetricSink records a batch of service metrics for an account and region.
type MetricSink interface {
	EmitMetrics(ctx context.Context, account, region string, metrics ...Metric) error
}
