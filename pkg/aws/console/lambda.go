package console

import (
	"encoding/json"
	"strconv"
	"strings"
)

// The layer list nests the version ARN, while the console uses one scalar ID
// per row. Preserve that specific version when the user opens or deletes it.
func layerListForConsole(body []byte) ([]byte, error) {
	var list struct {
		Layers     []map[string]any
		NextMarker string `json:",omitempty"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, err
	}
	for _, item := range list.Layers {
		if latest, ok := item["LatestMatchingVersion"].(map[string]any); ok {
			item["LayerVersionArn"] = latest["LayerVersionArn"]
		}
	}
	return json.Marshal(list)
}

// DeleteLayerVersion takes the version number separately from the layer ARN.
func layerDeleteForConsole(body []byte) []byte {
	var input struct{ Arn string }
	if json.Unmarshal(body, &input) != nil || input.Arn == "" {
		return body
	}
	i := strings.LastIndexByte(input.Arn, ':')
	if i < 0 {
		return body
	}
	version, err := strconv.Atoi(input.Arn[i+1:])
	if err != nil {
		return body
	}
	out, _ := json.Marshal(map[string]any{"LayerName": input.Arn[:i], "VersionNumber": version})
	return out
}
