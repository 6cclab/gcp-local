package gateway

import (
	"encoding/json"
	"fmt"
	"gopkg.in/yaml.v3"
)

// DecodeOpenAPI reads a JSON or YAML OpenAPI document.
func DecodeOpenAPI(body []byte) (map[string]any, error) {
	var spec map[string]any
	if err := json.Unmarshal(body, &spec); err != nil {
		var y any
		if yerr := yaml.Unmarshal(body, &y); yerr != nil {
			return nil, fmt.Errorf("Failed to parse the uploaded OpenAPI document: %v", err)
		}
		data, merr := json.Marshal(y)
		if merr != nil {
			return nil, fmt.Errorf("Failed to parse the uploaded OpenAPI document: %v", merr)
		}
		if err := json.Unmarshal(data, &spec); err != nil {
			return nil, fmt.Errorf("Failed to parse the uploaded OpenAPI document: %v", err)
		}
	}
	if spec == nil {
		return nil, fmt.Errorf("Failed to parse the uploaded OpenAPI document: it is empty.")
	}
	return spec, nil
}
