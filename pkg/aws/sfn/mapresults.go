package sfn

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/sfn/asl"
)

// childEntry is a child workflow execution as a Distributed Map reports it,
// in the form ResultWriter calls the NONE transformation.
func childEntry(data document) document {
	status := asl.String(data, "status")
	entry := document{
		"ExecutionArn": data["executionArn"], "Input": data["input"], "InputDetails": document{"Included": true},
		"Name": data["name"], "RedriveCount": int(asl.Number(data["redriveCount"])), "StartDate": entryTime(data["startDate"]),
		"StateMachineArn": data["stateMachineArn"], "Status": status,
	}
	if _, ok := data["stopDate"]; ok {
		entry["StopDate"] = entryTime(data["stopDate"])
	}
	if output, ok := data["output"]; ok {
		entry["Output"] = output
		entry["OutputDetails"] = document{"Included": true}
	}
	for _, key := range []string{"error", "cause"} {
		if value, ok := data[key]; ok {
			entry[strings.ToUpper(key[:1])+key[1:]] = value
		}
	}
	if status == "SUCCEEDED" {
		entry["RedriveStatus"] = "NOT_REDRIVABLE"
		entry["RedriveStatusReason"] = "Execution is SUCCEEDED and cannot be redriven"
	} else {
		entry["RedriveStatus"] = "REDRIVABLE"
	}
	return entry
}

func entryTime(value any) string {
	seconds, _ := value.(float64)
	return time.UnixMilli(int64(seconds * 1000)).UTC().Format("2006-01-02T15:04:05.000Z")
}

// childOutput is a succeeded child's output as a JSON value.
func childOutput(data document) any {
	var value any
	if raw, ok := data["output"].(string); ok {
		_ = json.Unmarshal([]byte(raw), &value)
	}
	return value
}

// transformResults applies ResultWriter's Transformation to the child
// executions' entries, in item order. A child that did not succeed keeps its
// entry whatever the transformation.
func transformResults(transformation string, children []document) []any {
	out := make([]any, 0, len(children))
	for _, data := range children {
		if transformation == "NONE" || data["status"] != "SUCCEEDED" {
			out = append(out, childEntry(data))
			continue
		}
		output := childOutput(data)
		if list, ok := output.([]any); ok && transformation == "FLATTEN" {
			out = append(out, list...)
			continue
		}
		out = append(out, output)
	}
	return out
}

// encodeResults writes values as a JSON array or as JSON Lines.
func encodeResults(values []any, outputType string) []byte {
	if outputType != "JSONL" {
		raw, _ := json.Marshal(values)
		return raw
	}
	var out bytes.Buffer
	for _, value := range values {
		raw, _ := json.Marshal(value)
		out.Write(raw)
		out.WriteByte('\n')
	}
	return out.Bytes()
}
