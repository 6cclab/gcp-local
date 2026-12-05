package scheduler

import (
	"testing"
	"time"
)

func TestPickWindow(t *testing.T) {
	at := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	random := func(bound int64) int64 {
		if bound != int64(15*time.Minute) {
			t.Fatalf("random bound = %d", bound)
		}
		return int64(10*time.Minute + time.Second)
	}
	if got := pickWindow(at, window{Mode: "FLEXIBLE", MaximumWindowInMinutes: 15}, random); !got.Equal(at.Add(10*time.Minute + time.Second)) {
		t.Errorf("flexible invocation time = %s", got)
	}
	if got := pickWindow(at, window{Mode: "OFF"}, random); !got.Equal(at) {
		t.Errorf("fixed invocation time = %s", got)
	}
}
