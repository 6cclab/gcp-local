package providers

import (
	"context"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func anomalyDetector() Provider {
	create := func(ctx context.Context, c Client, name string, p Object) (State, error) {
		in := pick(p, "Namespace MetricName Stat Dimensions Configuration MetricCharacteristics SingleMetricAnomalyDetector MetricMathAnomalyDetector")
		out, err := c.Call(ctx, "monitoring", "PutAnomalyDetector", in)
		if err != nil {
			return State{}, err
		}
		return state(name, str(out, "AnomalyDetectorId"), Object{"Id": out["AnomalyDetectorId"]}), nil
	}
	return Provider{
		Create:    create,
		ReplaceOn: []string{"Namespace", "MetricName", "Stat", "Dimensions", "SingleMetricAnomalyDetector", "MetricMathAnomalyDetector"},
		Update: func(ctx context.Context, c Client, s State, _, p Object) (State, error) {
			return create(ctx, c, s.Name, p)
		},
		Delete: func(ctx context.Context, c Client, s State, _ Object) error {
			_, err := c.Call(ctx, "monitoring", "DeleteAnomalyDetector", Object{"AnomalyDetectorId": s.Ref})
			return err
		},
		Read: func(ctx context.Context, c Client, s State, _ Object) (Object, error) {
			out, err := c.Call(ctx, "monitoring", "DescribeAnomalyDetectors", Object{"AnomalyDetectorIds": []string{s.Ref}})
			if err != nil {
				return nil, err
			}
			if d, ok := nested(out, "AnomalyDetectors.0").(Object); ok {
				return d, nil
			}
			return nil, protocol.NotFound("ResourceNotFound", "Anomaly detector %s does not exist.", s.Ref)
		},
	}
}
