package compute

import (
	"context"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/containers"
)

func TestScalingRecommendation(t *testing.T) {
	if got := utilizationReplicas(3, 0.81, 0.6); got != 5 {
		t.Fatalf("utilization recommended %d, want 5", got)
	}

	at := time.Date(2025, 6, 2, 13, 30, 0, 0, time.UTC)
	policy := &computepb.AutoscalingPolicy{MinNumReplicas: proto.Int32(1), MaxNumReplicas: proto.Int32(8),
		StabilizationPeriodSec: proto.Int32(0), CoolDownPeriodSec: proto.Int32(60),
		ScaleInControl: &computepb.AutoscalingPolicyScaleInControl{
			TimeWindowSec: proto.Int32(300), MaxScaledInReplicas: &computepb.FixedOrPercent{Fixed: proto.Int32(2)},
		},
		ScalingSchedules: map[string]*computepb.AutoscalingPolicyScalingSchedule{
			"business": {MinRequiredReplicas: proto.Int32(6), Schedule: proto.String("0 9 * * 1-5"), TimeZone: proto.String("America/New_York"), DurationSec: proto.Int32(3600)},
		},
	}
	for _, tc := range []struct {
		name, mode         string
		now                time.Time
		size, demand, want int32
		state              scalingState
	}{
		{"schedule", "ON", at, 2, 1, 6, scalingState{}},
		{"cooldown", "ON", at.Add(time.Hour), 2, 8, 2, scalingState{lastResize: at.Add(59*time.Minute + 30*time.Second)}},
		{"scale in maximum", "ON", at.Add(time.Hour), 7, 1, 5, scalingState{}},
		{"previous peak", "ON", at.Add(time.Hour), 5, 1, 5, scalingState{samples: []scalingSample{{at.Add(59 * time.Minute), 7}}}},
		{"scale out only", "ONLY_SCALE_OUT", at.Add(time.Hour), 7, 1, 7, scalingState{}},
		{"off", "OFF", at, 2, 8, 2, scalingState{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := proto.CloneOf(policy)
			p.Mode = proto.String(tc.mode)
			got, _ := scaleRecommendation(p, tc.size, tc.demand, tc.now, tc.state)
			if got != tc.want {
				t.Fatalf("recommended %d, want %d", got, tc.want)
			}
		})
	}
}

func TestRollingStep(t *testing.T) {
	for _, tc := range []struct {
		total, ready, surge, unavailable int32
		want                             rolloutAction
	}{
		{3, 3, 1, 0, rolloutAdd},
		{4, 3, 1, 0, rolloutWait},
		{4, 4, 1, 0, rolloutRemove},
		{3, 2, 0, 1, rolloutWait},
		{3, 3, 0, 1, rolloutRemove},
		{2, 2, 0, 1, rolloutAdd},
	} {
		if action := rollingStep(3, tc.total, tc.ready, tc.surge, tc.unavailable, true, true); action != tc.want {
			t.Errorf("rolling step %+v = %d", tc, action)
		}
	}
}

type scalingRuntime struct {
	fakeVMRuntime
	cpu float64
}

func (r *scalingRuntime) Stats(context.Context, map[string]string) ([]containers.Stat, error) {
	var stats []containers.Stat
	for _, c := range r.starts {
		cpu := r.cpu
		stats = append(stats, containers.Stat{Name: c.Name, CPUPercent: &cpu})
	}
	return stats, nil
}

func computeResult[T any](t *testing.T, value T, err error) T {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func TestGroupAutoscalerAndRollingUpdateREST(t *testing.T) {
	runtime := &scalingRuntime{cpu: 200}
	e := newVMClientEnv(t, VMOptions{Runtime: runtime})
	managerClient, err := computeapi.NewInstanceGroupManagersRESTClient(e.ctx, e.opts...)
	managers := computeResult(t, managerClient, err)
	defer managers.Close()
	templatesClient, err := computeapi.NewInstanceTemplatesRESTClient(e.ctx, e.opts...)
	templates := computeResult(t, templatesClient, err)
	defer templates.Close()
	autoscalersClient, err := computeapi.NewAutoscalersRESTClient(e.ctx, e.opts...)
	autoscalers := computeResult(t, autoscalersClient, err)
	defer autoscalers.Close()
	for _, name := range []string{"first", "second"} {
		vm := testVM(name)
		op, err := templates.Insert(e.ctx, &computepb.InsertInstanceTemplateRequest{Project: project, InstanceTemplateResource: &computepb.InstanceTemplate{
			Name: &name, Properties: &computepb.InstanceProperties{MachineType: vm.MachineType, Disks: vm.Disks, NetworkInterfaces: vm.NetworkInterfaces},
		}})
		computeResult(t, op, err)
	}
	first := "global/instanceTemplates/first"
	op, err := managers.Insert(e.ctx, &computepb.InsertInstanceGroupManagerRequest{Project: project, Zone: vmTestZone, InstanceGroupManagerResource: &computepb.InstanceGroupManager{
		Name: proto.String("test-group"), TargetSize: proto.Int32(1), InstanceTemplate: &first,
	}})
	computeResult(t, op, err)
	e.clock.step(t, e.svc, 2*vmStageDuration)
	get := func() *computepb.InstanceGroupManager {
		out, err := managers.Get(e.ctx, &computepb.GetInstanceGroupManagerRequest{Project: project, Zone: vmTestZone, InstanceGroupManager: "test-group"})
		return computeResult(t, out, err)
	}
	autoscale, err := autoscalers.Insert(e.ctx, &computepb.InsertAutoscalerRequest{Project: project, Zone: vmTestZone, AutoscalerResource: &computepb.Autoscaler{
		Name: proto.String("scale"), Target: get().SelfLink, AutoscalingPolicy: &computepb.AutoscalingPolicy{
			MinNumReplicas: proto.Int32(1), MaxNumReplicas: proto.Int32(3), CpuUtilization: &computepb.AutoscalingPolicyCpuUtilization{UtilizationTarget: proto.Float64(0.5)},
		},
	}})
	computeResult(t, autoscale, err)
	e.clock.step(t, e.svc, time.Second)
	if got := get().GetTargetSize(); got != 2 {
		t.Fatalf("CPU autoscaler resized to %d, want 2", got)
	}
	deleted, err := autoscalers.Delete(e.ctx, &computepb.DeleteAutoscalerRequest{Project: project, Zone: vmTestZone, Autoscaler: "scale"})
	computeResult(t, deleted, err)
	e.clock.step(t, e.svc, 2*vmStageDuration)
	patch, err := managers.Patch(e.ctx, &computepb.PatchInstanceGroupManagerRequest{Project: project, Zone: vmTestZone, InstanceGroupManager: "test-group", InstanceGroupManagerResource: &computepb.InstanceGroupManager{
		InstanceTemplate: proto.String("global/instanceTemplates/second"), UpdatePolicy: &computepb.InstanceGroupManagerUpdatePolicy{
			Type: proto.String("PROACTIVE"), MaxSurge: &computepb.FixedOrPercent{Fixed: proto.Int32(1)}, MaxUnavailable: &computepb.FixedOrPercent{Fixed: proto.Int32(0)},
		},
	}})
	computeResult(t, patch, err)
	if get().GetStatus().GetVersionTarget().GetIsReached() {
		t.Fatal("version reached before rollout")
	}
	for range 6 {
		e.clock.step(t, e.svc, 2*vmStageDuration)
	}
	if got := get(); !got.GetStatus().GetVersionTarget().GetIsReached() || got.GetTargetSize() != 2 || len(runtime.stops) != 2 {
		t.Fatalf("rollout group = %v, stopped = %v", got, runtime.stops)
	}
}
