package asl

import (
	"strings"
	"testing"
)

func TestCheckPayload(t *testing.T) {
	for name, tc := range map[string]struct {
		value any
		over  bool
	}{
		"small":                 {Object{"a": 1.0}, false},
		"exactly the limit":     {strings.Repeat("x", MaxPayloadBytes-2), false}, // two bytes for the quotes
		"one byte over":         {strings.Repeat("x", MaxPayloadBytes-1), true},
		"a large array":         {[]any{strings.Repeat("y", MaxPayloadBytes)}, true},
		"many small items":      {make([]any, MaxPayloadBytes/2), true}, // "null," per item
		"a value that is null":  {nil, false},
		"a nested large string": {Object{"deep": Object{"text": strings.Repeat("z", MaxPayloadBytes)}}, true},
	} {
		err := CheckPayload("Name", tc.value)
		if (err != nil) != tc.over {
			t.Errorf("%s: err = %v, want over = %v", name, err, tc.over)
		}
		if err != nil {
			if failure := runtimeFailure(err); failure.Error != "States.DataLimitExceeded" || !strings.Contains(failure.Cause, "'Name'") {
				t.Errorf("%s: failure = %+v", name, failure)
			}
		}
	}
}

func TestCheckItemInput(t *testing.T) {
	if err := CheckItemInput("Fan", 3, strings.Repeat("x", 100)); err != nil {
		t.Fatalf("small item: %v", err)
	}
	err := CheckItemInput("Fan", 3, strings.Repeat("x", MaxPayloadBytes))
	if err == nil || !strings.Contains(err.Error(), "child workflow 3 of the Map state 'Fan'") {
		t.Fatalf("large item: %v", err)
	}
}

func TestDataLimitExceededCannotBeCaught(t *testing.T) {
	for _, names := range [][]any{{"States.ALL"}, {"States.DataLimitExceeded"}, {"States.TaskFailed"}} {
		if MatchError(Object{"ErrorEquals": names}, "States.DataLimitExceeded") {
			t.Errorf("%v caught States.DataLimitExceeded", names)
		}
	}
}

func TestToleranceExceeded(t *testing.T) {
	const unset = 1 << 31
	for name, tc := range map[string]struct {
		failed, items  int
		count, percent float64
		want           bool
	}{
		"no failures":                      {0, 10, 0, 0, false},
		"no tolerance set":                 {1, 10, 0, 0, true},
		"count not passed":                 {2, 10, 2, 100, false},
		"count passed":                     {3, 10, 2, 100, true},
		"percentage not passed":            {2, 10, unset, 20, false},
		"percentage passed":                {3, 10, unset, 20, true},
		"percentage is of the items":       {1, 3, unset, 33, true},
		"count fine but percentage passed": {2, 100, 5, 1, true},
		"percentage fine but count passed": {6, 100, 5, 50, true},
		"both fine":                        {5, 100, 5, 50, false},
		"zero items cannot divide by zero": {1, 0, unset, 50, true},
		"all failed with 100 percent":      {10, 10, unset, 100, false},
		"all failed with 99.9 percent":     {10, 10, unset, 99.9, true},
		"one in a thousand at 0.1 percent": {1, 1000, unset, 0.1, false},
		"two in a thousand at 0.1 percent": {2, 1000, unset, 0.1, true},
	} {
		if got := ToleranceExceeded(tc.failed, tc.items, tc.count, tc.percent); got != tc.want {
			t.Errorf("%s: ToleranceExceeded(%d, %d, %v, %v) = %v", name, tc.failed, tc.items, tc.count, tc.percent, got)
		}
	}
}
