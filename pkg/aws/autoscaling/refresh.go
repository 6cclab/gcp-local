package autoscaling

import (
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type refresh struct {
	InstanceRefresh
	Original  []string
	SurgeID   string
	Replacing string
}

func (s *Service) registerRefresh() {
	register(s, "StartInstanceRefresh", startRefresh)
	register(s, "CancelInstanceRefresh", func(r request, in *CancelInstanceRefreshType) (*CancelInstanceRefreshAnswer, error) {
		g, err := requireGroup(r, in.AutoScalingGroupName)
		if err != nil {
			return nil, err
		}
		if !g.refreshActive() {
			return nil, protocol.Errorf(400, "ActiveInstanceRefreshNotFound", "No active instance refresh found")
		}
		ref := &g.Refreshes[0]
		ref.Status, ref.EndTime = "Cancelled", stamp(r.s.now())
		g.event(r, "EC2 Auto Scaling Instance Refresh Cancelled", map[string]any{"AutoScalingGroupName": g.AutoScalingGroupName, "InstanceRefreshId": ref.InstanceRefreshId})
		return &CancelInstanceRefreshAnswer{InstanceRefreshId: ref.InstanceRefreshId}, g.save(r)
	})
	register(s, "DescribeInstanceRefreshes", func(r request, in *DescribeInstanceRefreshesType) (*DescribeInstanceRefreshesAnswer, error) {
		g, err := load[group](r, "group", in.AutoScalingGroupName)
		if err != nil {
			return nil, err
		}
		var out []InstanceRefresh
		if g != nil {
			for _, item := range g.Refreshes {
				if matches(in.InstanceRefreshIds, item.InstanceRefreshId) {
					out = append(out, item.InstanceRefresh)
				}
			}
		}
		items, next, err := page(out, in.NextToken, in.MaxRecords)
		return &DescribeInstanceRefreshesAnswer{InstanceRefreshes: items, NextToken: next}, err
	})
}

func startRefresh(r request, in *StartInstanceRefreshType) (*StartInstanceRefreshAnswer, error) {
	g, err := requireGroup(r, in.AutoScalingGroupName)
	if err != nil {
		return nil, err
	}
	if g.refreshActive() {
		return nil, protocol.Errorf(400, "InstanceRefreshInProgress", "An instance refresh is already in progress")
	}
	if in.Strategy != "" && in.Strategy != "Rolling" {
		return nil, invalid("Only the Rolling instance refresh strategy is supported")
	}
	p := otherwise(in.Preferences, RefreshPreferences{})
	p.MinHealthyPercentage = ptr(otherwise(p.MinHealthyPercentage, 90))
	if value(p.MinHealthyPercentage) < 0 || value(p.MinHealthyPercentage) > 100 || value(p.InstanceWarmup) < 0 {
		return nil, invalid("Invalid instance refresh preferences")
	}
	if c := in.DesiredConfiguration; c != nil {
		if c.LaunchTemplate != nil || c.MixedInstancesPolicy != nil {
			g.LaunchTemplate, g.MixedInstancesPolicy, g.LaunchConfigurationName = c.LaunchTemplate, c.MixedInstancesPolicy, ""
			if err := g.validateLaunch(r); err != nil {
				return nil, err
			}
		}
	}
	var original []string
	for _, id := range keys(g.Members) {
		m := g.Members[id]
		if m.LifecycleState == "Standby" && p.StandbyInstances == "Ignore" ||
			value(m.ProtectedFromScaleIn) && p.ScaleInProtectedInstances == "Ignore" {
			continue
		}
		original = append(original, id)
	}
	ref := refresh{InstanceRefresh: InstanceRefresh{InstanceRefreshId: uuid.NewString(), AutoScalingGroupName: g.AutoScalingGroupName,
		Status: "Pending", StartTime: stamp(r.s.now()), Preferences: &p, DesiredConfiguration: in.DesiredConfiguration,
		PercentageComplete: ptr(0), InstancesToUpdate: ptr(len(original)), Strategy: "Rolling"}, Original: original}
	g.Refreshes = append([]refresh{ref}, g.Refreshes...)
	g.event(r, "EC2 Auto Scaling Instance Refresh Started", map[string]any{"AutoScalingGroupName": g.AutoScalingGroupName, "InstanceRefreshId": ref.InstanceRefreshId})
	return &StartInstanceRefreshAnswer{InstanceRefreshId: ref.InstanceRefreshId}, g.save(r)
}

func (g *group) refreshActive() bool {
	return len(g.Refreshes) > 0 && (g.Refreshes[0].Status == "Pending" || g.Refreshes[0].Status == "InProgress")
}

func (g *group) advanceRefresh(r request) error {
	ref := &g.Refreshes[0]
	p := ref.Preferences
	ref.Status = "InProgress"
	remaining := 0
	var old []*member
	for _, id := range ref.Original {
		if m := g.Members[id]; m != nil {
			remaining++
			old = append(old, m)
		}
	}
	warmup := max(0, otherwise(p.InstanceWarmup, otherwise(g.DefaultInstanceWarmup, value(g.HealthCheckGracePeriod))))
	ready := func(m *member) bool {
		return m != nil && m.LifecycleState == "InService" && m.HealthStatus == "Healthy" && !r.s.now().Before(m.InService.Add(seconds(warmup)))
	}
	if ref.SurgeID != "" {
		m := g.Members[ref.SurgeID]
		if m != nil && !ready(m) {
			return nil
		}
		if m != nil {
			if previous := g.Members[ref.Replacing]; previous != nil && !g.suspended("Terminate") {
				if err := g.beginTermination(r, previous, "An instance refresh is in progress"); err != nil {
					return err
				}
			}
		}
		ref.SurgeID, ref.Replacing = "", ""
		return nil
	}
	healthy := 0
	for _, m := range g.Members {
		if ready(m) {
			healthy++
		}
	}
	desired := value(g.DesiredCapacity)
	if healthy < desired {
		return nil
	}
	ref.InstancesToUpdate = ptr(remaining)
	if len(ref.Original) > 0 {
		ref.PercentageComplete = ptr(100 * (len(ref.Original) - remaining) / len(ref.Original))
	}
	if remaining == 0 {
		ref.Status, ref.EndTime, ref.PercentageComplete = "Successful", stamp(r.s.now()), ptr(100)
		g.event(r, "EC2 Auto Scaling Instance Refresh Succeeded", map[string]any{"AutoScalingGroupName": g.AutoScalingGroupName, "InstanceRefreshId": ref.InstanceRefreshId})
		return nil
	}
	if g.suspended("Terminate") || g.suspended("Launch") {
		return nil
	}
	slices.SortStableFunc(old, func(a, b *member) int {
		if a.Warm != b.Warm {
			if a.Warm {
				return 1
			}
			return -1
		}
		return g.terminationOrder(r.s.now(), a, b)
	})
	for _, m := range old {
		if m.LifecycleState == "Terminating:Wait" {
			return nil
		}
		if m.LifecycleState == "Standby" && p.StandbyInstances != "Terminate" ||
			value(m.ProtectedFromScaleIn) && p.ScaleInProtectedInstances != "Refresh" {
			ref.StatusReason = "Waiting for standby or scale-in protected instances"
			continue
		}
		ref.StatusReason = ""
		minimum := (desired*value(p.MinHealthyPercentage) + 99) / 100
		if m.Warm || m.LifecycleState == "Standby" || healthy-1 >= minimum {
			return g.beginTermination(r, m, "An instance refresh is in progress")
		}
		if err := g.launch(r, false, m.InstanceId); err != nil {
			return g.recordLaunchFailure(r, err)
		}
		return nil
	}
	if ref.StatusReason != "" && r.s.now().Sub(ref.StartTime.Time) >= time.Hour {
		ref.Status, ref.EndTime = "Failed", stamp(r.s.now())
		g.event(r, "EC2 Auto Scaling Instance Refresh Failed", map[string]any{"AutoScalingGroupName": g.AutoScalingGroupName, "InstanceRefreshId": ref.InstanceRefreshId})
	}
	return nil
}
