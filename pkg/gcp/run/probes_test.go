package run

import (
	"testing"
	"time"

	"cloud.google.com/go/run/apiv2/runpb"
)

// A service that runs migrations before it listens: 120s before the first
// probe, then up to 30 probes 10s apart, longer than the pool's two-minute
// cold-start limit.
func TestStartupWindow(t *testing.T) {
	slow := &runpb.Probe{InitialDelaySeconds: 120, TimeoutSeconds: 5, PeriodSeconds: 10, FailureThreshold: 30}
	for _, tt := range []struct {
		name       string
		containers []*runpb.Container
		want       time.Duration
	}{
		{"no probe", []*runpb.Container{{}}, 0},
		{"slow", []*runpb.Container{{StartupProbe: slow}}, 120*time.Second + 30*15*time.Second + time.Minute},
		{"defaults", []*runpb.Container{{StartupProbe: &runpb.Probe{}}}, 3*11*time.Second + time.Minute},
		{"longest of two", []*runpb.Container{{StartupProbe: &runpb.Probe{}}, {StartupProbe: slow}}, 630 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := startupWindow(tt.containers); got != tt.want {
				t.Fatalf("got %s, want %s", got, tt.want)
			}
		})
	}
}
