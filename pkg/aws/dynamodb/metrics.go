package dynamodb

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type capacityUse struct {
	TableName         string
	CapacityUnits     float64
	ReadCapacityUnits *float64
}

func (s *Service) forwardReadMetrics(ctx context.Context, target string, body []byte) ([]byte, int, error) {
	var input map[string]json.RawMessage
	if json.Unmarshal(body, &input) != nil || input == nil {
		return s.forward(ctx, target, body)
	}
	var requested string
	_ = json.Unmarshal(input["ReturnConsumedCapacity"], &requested)
	hide := requested == "" || requested == "NONE"
	if hide {
		input["ReturnConsumedCapacity"] = json.RawMessage(`"TOTAL"`)
		body, _ = json.Marshal(input)
	}
	data, status, err := s.forward(ctx, target, body)
	if err != nil || status != http.StatusOK {
		return data, status, err
	}
	var result map[string]json.RawMessage
	if json.Unmarshal(data, &result) != nil || len(result["ConsumedCapacity"]) == 0 {
		return data, status, nil
	}
	raw := result["ConsumedCapacity"]
	var uses []capacityUse
	if json.Unmarshal(raw, &uses) != nil {
		var one capacityUse
		if json.Unmarshal(raw, &one) == nil {
			uses = append(uses, one)
		}
	}
	c := protocol.CallerFrom(ctx)
	for _, use := range uses {
		units := use.CapacityUnits
		if use.ReadCapacityUnits != nil {
			units = *use.ReadCapacityUnits
		}
		if use.TableName != "" {
			_ = s.metricSink.EmitMetrics(context.WithoutCancel(ctx), c.Account, c.Region, awslocal.Metric{
				Namespace: "AWS/DynamoDB", Name: "ConsumedReadCapacityUnits", Unit: "Count", Dimensions: map[string]string{"TableName": use.TableName}, Timestamp: s.opts.Now(), Value: units,
			})
		}
	}
	if hide {
		delete(result, "ConsumedCapacity")
		data, _ = json.Marshal(result)
	}
	return data, status, nil
}
