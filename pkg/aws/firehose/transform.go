package firehose

import (
	"context"
	"encoding/json"
	"strconv"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

type lambdaProcessor struct {
	arn      string
	role     string
	bytes    int64
	interval int
}

func processorOf(dest destRec) lambdaProcessor {
	processing, _ := dest.Config["ProcessingConfiguration"].(object)
	if processing["Enabled"] != true {
		return lambdaProcessor{}
	}
	processors, _ := processing["Processors"].([]any)
	for _, value := range processors {
		p, _ := value.(object)
		if str(p, "Type") != "Lambda" {
			continue
		}
		out := lambdaProcessor{bytes: 1 << 20, interval: 60}
		if dest.Key == splunkDestination {
			out.bytes = 256 << 10
		}
		params, _ := p["Parameters"].([]any)
		for _, value := range params {
			param, _ := value.(object)
			v := str(param, "ParameterValue")
			switch str(param, "ParameterName") {
			case "LambdaArn":
				out.arn = v
			case "RoleArn":
				out.role = v
			case "BufferSizeInMBs":
				if size, err := strconv.ParseFloat(v, 64); err == nil && size > 0 && size <= 3 {
					out.bytes = int64(size * (1 << 20))
				}
			case "BufferIntervalInSeconds":
				if interval, err := strconv.Atoi(v); err == nil && interval >= 0 && interval <= 900 {
					out.interval = interval
				}
			}
		}
		return out
	}
	return lambdaProcessor{}
}

type bufferedRecord struct {
	ID      string `json:"recordId"`
	Arrival int64  `json:"approximateArrivalTimestamp"`
	Data    []byte `json:"data"`
	// PartitionKeys are the keys a Lambda processor returned, named like
	// PartitionKeyName, and Partition is the prefix they and the JQ keys
	// expand to. Both are set after the Lambda call.
	PartitionKeys map[string]string `json:"partitionKeys,omitempty"`
	Partition     string            `json:"partition,omitempty"`
}

type failedRecord struct {
	Attempts int    `json:"attemptsMade"`
	Arrival  int64  `json:"arrivalTimestamp"`
	Ended    int64  `json:"attemptEndingTimestamp"`
	Code     string `json:"errorCode"`
	Message  string `json:"errorMessage"`
	Data     []byte `json:"rawData"`
	ARN      string `json:"lambdaArn,omitempty"`
}

func (s *Service) SetTargets(targets *awslocal.Targets) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.targets = targets
}

func (s *Service) transform(ctx context.Context, batch *deliveryBatch, arn, region, function, role, destinationRole string) {
	event := struct {
		ID      string           `json:"invocationId"`
		ARN     string           `json:"deliveryStreamArn"`
		Region  string           `json:"region"`
		Records []bufferedRecord `json:"records"`
	}{batch.ID, arn, region, batch.Records}
	payload, _ := json.Marshal(event)
	s.mu.Lock()
	targets := s.targets
	s.mu.Unlock()

	var response struct {
		Records []struct {
			ID       string `json:"recordId"`
			Result   string `json:"result"`
			Data     []byte `json:"data"`
			Metadata struct {
				PartitionKeys map[string]string `json:"partitionKeys"`
			} `json:"metadata"`
		} `json:"records"`
	}
	message := "Lambda target is unavailable."
	if targets != nil {
		if role == "" {
			role = destinationRole
		}
		err := targets.Authorize(ctx, function, awslocal.Message{Source: arn, RoleARN: role})
		var body []byte
		if err == nil {
			body, err = targets.Invoke(ctx, function, payload)
		}
		switch {
		case err != nil:
			message = err.Error()
		case json.Unmarshal(body, &response) != nil:
			message = "Lambda returned an invalid Firehose response."
			response.Records = nil
		default:
			message = "Lambda did not return a valid result for this record."
		}
	}
	byID := make(map[string]int, len(response.Records))
	for i, result := range response.Records {
		if _, exists := byID[result.ID]; exists {
			byID[result.ID] = -1
		} else {
			byID[result.ID] = i
		}
	}
	var transformed []bufferedRecord
	for _, record := range batch.Records {
		detail := message
		if i, ok := byID[record.ID]; ok && i >= 0 {
			result := response.Records[i]
			switch result.Result {
			case "Ok":
				if result.Data != nil {
					record.Data = result.Data
					for k, v := range result.Metadata.PartitionKeys {
						if record.PartitionKeys == nil {
							record.PartitionKeys = map[string]string{}
						}
						record.PartitionKeys[PartitionKeyName(lambdaKeyNamespace, k)] = v
					}
					transformed = append(transformed, record)
					continue
				}
			case "Dropped":
				continue
			case "ProcessingFailed":
				detail = "Lambda returned ProcessingFailed."
			}
		}
		batch.Failed = append(batch.Failed, failedRecord{
			Attempts: 1, Arrival: record.Arrival, Ended: s.now().UnixMilli(),
			Code: "Lambda.ProcessingFailed", Message: detail, Data: record.Data, ARN: function,
		})
	}
	batch.Records = transformed
}
