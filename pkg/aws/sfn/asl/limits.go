package asl

import (
	"encoding/json"
	"fmt"
)

// MaxPayloadBytes is the largest JSON input or output of a state, and the
// largest input of a child workflow execution: 256 KiB.
const MaxPayloadBytes = 262144

// limitError is a value over a service limit. It fails the execution with
// States.DataLimitExceeded, which Retry and Catch cannot handle.
type limitError struct{ message string }

func (e *limitError) Error() string { return e.message }

// CheckPayload reports an error when the JSON form of value is over
// MaxPayloadBytes. state names the state in the message.
func CheckPayload(state string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil || len(raw) <= MaxPayloadBytes {
		return nil
	}
	return &limitError{fmt.Sprintf("The state/task '%s' returned a result with a size exceeding the maximum number of bytes service limit.", state)}
}

// CheckItemInput reports an error when the input of one child workflow of a
// distributed Map state, at the given index, is over MaxPayloadBytes.
func CheckItemInput(state string, index int, value any) error {
	raw, err := json.Marshal(value)
	if err != nil || len(raw) <= MaxPayloadBytes {
		return nil
	}
	return &limitError{fmt.Sprintf("The input of child workflow %d of the Map state '%s' is %d bytes, over the limit of %d bytes.", index, state, len(raw), MaxPayloadBytes)}
}

// ToleranceExceeded reports whether a Map Run has failed: more than count
// items failed, or more than percent of the items did. A Map state with
// neither field tolerates nothing. With both, passing either limit fails it.
func ToleranceExceeded(failed, items int, count, percent float64) bool {
	if failed == 0 {
		return false
	}
	return float64(failed) > count || 100*float64(failed)/float64(max(items, 1)) > percent
}
