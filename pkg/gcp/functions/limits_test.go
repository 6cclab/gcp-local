package functions

import (
	"testing"

	"cloud.google.com/go/functions/apiv2/functionspb"
)

// A function's limits reach the instance pool: max and min instances,
// per-instance concurrency, memory and CPU.
func TestInstanceRequestLimits(t *testing.T) {
	sc := &functionspb.ServiceConfig{
		AvailableMemory: "512Mi", AvailableCpu: "0.5",
		MaxInstanceCount: 3, MinInstanceCount: 1, MaxInstanceRequestConcurrency: 8,
	}
	req := (&Service{}).instanceRequest(functionName{"p", "us-central1", "f"}, &record{fn: &functionspb.Function{ServiceConfig: sc}})
	if req.MaxInstances != 3 || req.MinInstances != 1 || req.Concurrency != 8 {
		t.Errorf("instances: max %d, min %d, concurrency %d", req.MaxInstances, req.MinInstances, req.Concurrency)
	}
	memory, cpus, err := functionLimits(sc)
	if err != nil || memory != 512<<20 || cpus != "0.5" {
		t.Errorf("limits: %d, %q, %v", memory, cpus, err)
	}
	for _, bad := range []*functionspb.ServiceConfig{
		{AvailableMemory: "lots"},
		{MinInstanceCount: 5, MaxInstanceCount: 2},
		{MaxInstanceRequestConcurrency: 1001},
	} {
		if _, _, err := functionLimits(bad); err == nil {
			t.Errorf("%v: want an error", bad)
		}
	}
}
