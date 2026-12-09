package autoscaling

import (
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func (s *Service) registerWarmPool() {
	register(s, "PutWarmPool", func(r request, in *PutWarmPoolType) (*PutWarmPoolAnswer, error) {
		g, err := requireGroup(r, in.AutoScalingGroupName)
		if err != nil {
			return nil, err
		}
		cfg := otherwise(g.WarmPoolConfiguration, WarmPoolConfiguration{PoolState: "Stopped", MinSize: ptr(0), MaxGroupPreparedCapacity: ptr(-1)})
		if err := copyFields(in, &cfg); err != nil {
			return nil, err
		}
		if value(cfg.MinSize) < 0 || value(cfg.MaxGroupPreparedCapacity) < -1 || !matches([]string{"Stopped", "Running", "Hibernated"}, cfg.PoolState) {
			return nil, invalid("Invalid warm pool configuration")
		}
		g.WarmPoolConfiguration = &cfg
		return nil, g.save(r)
	})
	register(s, "DeleteWarmPool", func(r request, in *DeleteWarmPoolType) (*DeleteWarmPoolAnswer, error) {
		g, err := load[group](r, "group", in.AutoScalingGroupName)
		if err != nil || g == nil || g.WarmPoolConfiguration == nil {
			return nil, err
		}
		if value(in.ForceDelete) {
			for _, m := range g.Members {
				if m.Warm {
					if err := g.terminate(r, m); err != nil {
						return nil, err
					}
				}
			}
			g.WarmPoolConfiguration = nil
		} else {
			g.WarmPoolConfiguration.Status = "PendingDelete"
		}
		return nil, g.save(r)
	})
	register(s, "DescribeWarmPool", func(r request, in *DescribeWarmPoolType) (*DescribeWarmPoolAnswer, error) {
		g, err := requireGroup(r, in.AutoScalingGroupName)
		if err != nil {
			return nil, err
		}
		var out []Instance
		for _, id := range keys(g.Members) {
			if m := g.Members[id]; m.Warm {
				out = append(out, m.Instance)
			}
		}
		items, next, err := page(out, in.NextToken, in.MaxRecords)
		return &DescribeWarmPoolAnswer{Instances: items, WarmPoolConfiguration: g.WarmPoolConfiguration, NextToken: next}, err
	})
}

func (g *group) desiredWarm() int {
	cfg := g.WarmPoolConfiguration
	if cfg == nil || cfg.Status == "PendingDelete" {
		return 0
	}
	capacity := otherwise(cfg.MaxGroupPreparedCapacity, -1)
	if capacity < 0 {
		capacity = value(g.MaxSize)
	}
	return max(value(cfg.MinSize), capacity-value(g.DesiredCapacity))
}

func (g *group) warmCount() int {
	n := 0
	for _, m := range g.Members {
		if m.Warm && !strings.HasPrefix(m.LifecycleState, "Terminating") {
			n++
		}
	}
	return n
}

func (g *group) reconcileWarmPool(r request) error {
	wanted, count := g.desiredWarm(), g.warmCount()
	for _, id := range keys(g.Members) {
		m := g.Members[id]
		if count <= wanted || g.suspended("Terminate") {
			break
		}
		if m.Warm && !strings.HasPrefix(m.LifecycleState, "Terminating") {
			if err := g.beginTermination(r, m, "The warm pool capacity target decreased"); err != nil {
				return err
			}
			count--
		}
	}
	if g.WarmPoolConfiguration != nil && g.WarmPoolConfiguration.Status == "PendingDelete" {
		for _, m := range g.Members {
			if m.Warm {
				return nil
			}
		}
		g.WarmPoolConfiguration = nil
	}
	for count < wanted && !g.suspended("Launch") {
		if err := g.launch(r, true, ""); err != nil {
			return g.recordLaunchFailure(r, err)
		}
		count++
	}
	return nil
}

func (g *group) promoteWarm(r request) (bool, error) {
	if g.WarmPoolConfiguration == nil || g.WarmPoolConfiguration.Status == "PendingDelete" || g.refreshActive() {
		return false, nil
	}
	zones := map[string]int{}
	for _, m := range g.Members {
		if m.active() {
			zones[m.AvailabilityZone]++
		}
	}
	var best *member
	for _, id := range keys(g.Members) {
		m := g.Members[id]
		if m.LifecycleState != "Warmed:Stopped" && m.LifecycleState != "Warmed:Running" {
			continue
		}
		if best == nil || zones[m.AvailabilityZone] < zones[best.AvailabilityZone] {
			best = m
		}
	}
	if best == nil {
		return false, nil
	}
	if best.LifecycleState == "Warmed:Stopped" {
		if err := r.s.options.EC2.AutoScalingChange(g.serviceContext(r), "start", best.InstanceId); err != nil {
			return false, err
		}
	}
	best.Warm, best.FromWarm, best.LifecycleState = false, true, "Pending"
	best.ActivityID = g.activity(r, "Launching EC2 instance "+best.InstanceId+" from the warm pool", "The group's desired capacity increased", "InProgress").ActivityId
	return true, nil
}

func (g *group) returnToWarmPool(r request, m *member) error {
	m.Warm, m.FromWarm = true, false
	m.ActivityID = g.activity(r, "Moving EC2 instance "+m.InstanceId+" to the warm pool", "The group's desired capacity decreased", "InProgress").ActivityId
	if g.WarmPoolConfiguration.PoolState == "Running" {
		m.LifecycleState = "Warmed:Running"
		g.finishActivity(r, m.ActivityID, "Successful", "")
	} else if err := g.stopWarm(r, m); err != nil {
		return err
	}
	g.LastScaling = r.s.now()
	return nil
}

func (g *group) stopWarm(r request, m *member) error {
	err := r.s.options.EC2.AutoScalingChange(g.serviceContext(r), "stop", m.InstanceId)
	if err != nil && protocol.AsError(err).Code != "InvalidInstanceID.NotFound" {
		return err
	}
	m.LifecycleState = "Warmed:Pending:Proceed"
	return nil
}
