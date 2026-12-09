package console

import (
	"encoding/json"
	"net/http"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// The catalog opens an individual ECS resource by its ARN. On the wire the
// three plural describe operations accept a list of ARNs and return a list.
func ecsDescribeInput(operation string, body []byte) ([]byte, string) {
	var member string
	switch operation {
	case "DescribeClusters":
		member = "cluster"
	case "DescribeServices":
		member = "service"
	case "DescribeTasks":
		member = "task"
	default:
		return body, ""
	}
	var input map[string]json.RawMessage
	if json.Unmarshal(body, &input) != nil || input[member] == nil {
		return body, ""
	}
	var arn string
	if json.Unmarshal(input[member], &arn) != nil || arn == "" {
		return body, ""
	}
	list := member + "s"
	if input[list] != nil {
		return body, ""
	}
	input[list], _ = json.Marshal([]string{arn})
	delete(input, member)
	data, _ := json.Marshal(input)
	return data, list
}

func ecsDescribeOutput(member string, body []byte) ([]byte, *protocol.Error) {
	var out map[string]json.RawMessage
	var list []json.RawMessage
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, protocol.AsError(err)
	}
	if err := json.Unmarshal(out[member], &list); err != nil {
		return nil, protocol.AsError(err)
	}
	if len(list) == 0 {
		return nil, protocol.Errorf(http.StatusNotFound, "ResourceNotFoundException", "The ECS resource was not found.")
	}
	out[member] = list[0]
	data, err := json.Marshal(out)
	if err != nil {
		return nil, protocol.AsError(err)
	}
	return data, nil
}
