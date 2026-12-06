package autoscaling

import (
	"slices"
	"strings"
)

var terminationPolicies = []string{"Default", "OldestInstance", "NewestInstance", "OldestLaunchConfiguration", "OldestLaunchTemplate", "ClosestToNextInstanceHour"}
var processes = []string{"Launch", "Terminate", "AddToLoadBalancer", "AlarmNotification", "AZRebalance", "HealthCheck", "InstanceRefresh", "ReplaceUnhealthy", "ScheduledActions"}
var metrics = []string{"GroupMinSize", "GroupMaxSize", "GroupDesiredCapacity", "GroupInServiceInstances", "GroupPendingInstances",
	"GroupStandbyInstances", "GroupTerminatingInstances", "GroupTotalInstances", "WarmPoolDesiredCapacity", "WarmPoolWarmedCapacity"}

func (s *Service) registerInventory() {
	register(s, "CreateOrUpdateTags", func(r request, in *CreateOrUpdateTagsType) (*empty, error) { return nil, updateTags(r, in.Tags, false) })
	register(s, "DeleteTags", func(r request, in *DeleteTagsType) (*empty, error) { return nil, updateTags(r, in.Tags, true) })
	register(s, "DescribeTags", describeTags)
	register(s, "SuspendProcesses", func(r request, in *ScalingProcessQuery) (*empty, error) { return nil, setProcesses(r, in, true) })
	register(s, "ResumeProcesses", func(r request, in *ScalingProcessQuery) (*empty, error) { return nil, setProcesses(r, in, false) })
	register(s, "EnableMetricsCollection", func(r request, in *EnableMetricsCollectionQuery) (*empty, error) {
		g, err := requireGroup(r, in.AutoScalingGroupName)
		if err != nil {
			return nil, err
		}
		if in.Granularity != "1Minute" {
			return nil, invalid("Granularity must be 1Minute")
		}
		names := in.Metrics
		if len(names) == 0 {
			names = metrics
		}
		for _, name := range unique(names) {
			if !slices.ContainsFunc(g.EnabledMetrics, func(m EnabledMetric) bool { return m.Metric == name }) {
				g.EnabledMetrics = append(g.EnabledMetrics, EnabledMetric{Metric: name, Granularity: in.Granularity})
			}
		}
		return nil, g.save(r)
	})
	register(s, "DisableMetricsCollection", func(r request, in *DisableMetricsCollectionQuery) (*empty, error) {
		g, err := requireGroup(r, in.AutoScalingGroupName)
		if err != nil {
			return nil, err
		}
		g.EnabledMetrics = slices.DeleteFunc(g.EnabledMetrics, func(m EnabledMetric) bool { return matches(in.Metrics, m.Metric) })
		return nil, g.save(r)
	})
	register(s, "DescribeTerminationPolicyTypes", func(request, *empty) (*DescribeTerminationPolicyTypesAnswer, error) {
		return &DescribeTerminationPolicyTypesAnswer{TerminationPolicyTypes: terminationPolicies}, nil
	})
	register(s, "DescribeLifecycleHookTypes", func(request, *empty) (*DescribeLifecycleHookTypesAnswer, error) {
		return &DescribeLifecycleHookTypesAnswer{LifecycleHookTypes: []string{launchingHook, terminatingHook}}, nil
	})
	register(s, "DescribeAutoScalingNotificationTypes", func(request, *empty) (*DescribeAutoScalingNotificationTypesAnswer, error) {
		return &DescribeAutoScalingNotificationTypesAnswer{AutoScalingNotificationTypes: notificationTypes}, nil
	})
	register(s, "DescribeAdjustmentTypes", func(request, *empty) (*DescribeAdjustmentTypesAnswer, error) {
		return &DescribeAdjustmentTypesAnswer{AdjustmentTypes: []AdjustmentType{{"ChangeInCapacity"}, {"ExactCapacity"}, {"PercentChangeInCapacity"}}}, nil
	})
	register(s, "DescribeScalingProcessTypes", func(request, *empty) (*ProcessesType, error) {
		out := &ProcessesType{}
		for _, name := range processes {
			out.Processes = append(out.Processes, ProcessType{ProcessName: name})
		}
		return out, nil
	})
	register(s, "DescribeMetricCollectionTypes", func(request, *empty) (*DescribeMetricCollectionTypesAnswer, error) {
		out := &DescribeMetricCollectionTypesAnswer{Granularities: []MetricGranularityType{{"1Minute"}}}
		for _, name := range metrics {
			out.Metrics = append(out.Metrics, MetricCollectionType{Metric: name})
		}
		return out, nil
	})
	s.registerLoadBalancers()
}

func (g *group) putTag(tag Tag) {
	tag.PropagateAtLaunch = ptr(otherwise(tag.PropagateAtLaunch, true))
	value := TagDescription{ResourceId: g.AutoScalingGroupName, ResourceType: "auto-scaling-group", Key: tag.Key, Value: tag.Value, PropagateAtLaunch: tag.PropagateAtLaunch}
	i := slices.IndexFunc(g.Tags, func(t TagDescription) bool { return t.Key == tag.Key })
	if i < 0 {
		g.Tags = append(g.Tags, value)
	} else {
		g.Tags[i] = value
	}
}

func updateTags(r request, tags []Tag, deleting bool) error {
	groups := map[string]*group{}
	for _, tag := range tags {
		if tag.Key == "" || strings.HasPrefix(tag.Key, "aws:") || tag.ResourceType != "auto-scaling-group" {
			return invalid("Invalid Auto Scaling group tag")
		}
		g := groups[tag.ResourceId]
		if g == nil {
			var err error
			g, err = requireGroup(r, tag.ResourceId)
			if err != nil {
				return err
			}
			groups[tag.ResourceId] = g
		}
		if deleting {
			g.Tags = slices.DeleteFunc(g.Tags, func(t TagDescription) bool {
				return t.Key == tag.Key && (tag.Value == "" || t.Value == tag.Value)
			})
		} else {
			g.putTag(tag)
		}
	}
	for _, name := range keys(groups) {
		if err := groups[name].save(r); err != nil {
			return err
		}
	}
	return nil
}

func describeTags(r request, in *DescribeTagsType) (*TagsType, error) {
	groups, err := list[group](r, "group")
	if err != nil {
		return nil, err
	}
	var all []TagDescription
	for _, g := range groups {
		for _, tag := range g.Tags {
			fields := map[string]string{"auto-scaling-group": tag.ResourceId, "key": tag.Key, "value": tag.Value, "propagate-at-launch": "false"}
			if value(tag.PropagateAtLaunch) {
				fields["propagate-at-launch"] = "true"
			}
			if !slices.ContainsFunc(in.Filters, func(f Filter) bool { return !slices.Contains(f.Values, fields[f.Name]) }) {
				all = append(all, tag)
			}
		}
	}
	items, next, err := page(all, in.NextToken, in.MaxRecords)
	return &TagsType{Tags: items, NextToken: next}, err
}

func groupMatches(g group, filters []Filter) bool {
	for _, f := range filters {
		if !slices.ContainsFunc(g.Tags, func(tag TagDescription) bool {
			switch f.Name {
			case "tag-key":
				return slices.Contains(f.Values, tag.Key)
			case "tag-value":
				return slices.Contains(f.Values, tag.Value)
			default:
				return f.Name == "tag:"+tag.Key && slices.Contains(f.Values, tag.Value)
			}
		}) {
			return false
		}
	}
	return true
}

func setProcesses(r request, in *ScalingProcessQuery, suspend bool) error {
	g, err := requireGroup(r, in.AutoScalingGroupName)
	if err != nil {
		return err
	}
	names := in.ScalingProcesses
	if len(names) == 0 {
		names = processes
	}
	for _, name := range names {
		if !slices.Contains(processes, name) {
			return invalid("Unknown scaling process %s", name)
		}
		if suspend && !g.suspended(name) {
			g.SuspendedProcesses = append(g.SuspendedProcesses, SuspendedProcess{ProcessName: name, SuspensionReason: "User suspended"})
		}
	}
	if !suspend {
		g.SuspendedProcesses = slices.DeleteFunc(g.SuspendedProcesses, func(p SuspendedProcess) bool { return slices.Contains(names, p.ProcessName) })
	}
	return g.save(r)
}

func (s *Service) registerLoadBalancers() {
	register(s, "AttachLoadBalancerTargetGroups", func(r request, in *AttachLoadBalancerTargetGroupsType) (*AttachLoadBalancerTargetGroupsResultType, error) {
		return nil, changeLoadBalancers(r, in.AutoScalingGroupName, in.TargetGroupARNs, true, true)
	})
	register(s, "DetachLoadBalancerTargetGroups", func(r request, in *DetachLoadBalancerTargetGroupsType) (*DetachLoadBalancerTargetGroupsResultType, error) {
		return nil, changeLoadBalancers(r, in.AutoScalingGroupName, in.TargetGroupARNs, true, false)
	})
	register(s, "DescribeLoadBalancerTargetGroups", func(r request, in *DescribeLoadBalancerTargetGroupsRequest) (*DescribeLoadBalancerTargetGroupsResponse, error) {
		g, err := requireGroup(r, in.AutoScalingGroupName)
		if err != nil {
			return nil, err
		}
		var out []LoadBalancerTargetGroupState
		for _, arn := range g.TargetGroupARNs {
			out = append(out, LoadBalancerTargetGroupState{LoadBalancerTargetGroupARN: arn, State: "Added"})
		}
		items, next, err := page(out, in.NextToken, in.MaxRecords)
		return &DescribeLoadBalancerTargetGroupsResponse{LoadBalancerTargetGroups: items, NextToken: next}, err
	})
	register(s, "AttachLoadBalancers", func(r request, in *AttachLoadBalancersType) (*AttachLoadBalancersResultType, error) {
		return nil, changeLoadBalancers(r, in.AutoScalingGroupName, in.LoadBalancerNames, false, true)
	})
	register(s, "DetachLoadBalancers", func(r request, in *DetachLoadBalancersType) (*DetachLoadBalancersResultType, error) {
		return nil, changeLoadBalancers(r, in.AutoScalingGroupName, in.LoadBalancerNames, false, false)
	})
	register(s, "DescribeLoadBalancers", func(r request, in *DescribeLoadBalancersRequest) (*DescribeLoadBalancersResponse, error) {
		g, err := requireGroup(r, in.AutoScalingGroupName)
		if err != nil {
			return nil, err
		}
		var out []LoadBalancerState
		for _, name := range g.LoadBalancerNames {
			out = append(out, LoadBalancerState{LoadBalancerName: name, State: "Added"})
		}
		items, next, err := page(out, in.NextToken, in.MaxRecords)
		return &DescribeLoadBalancersResponse{LoadBalancers: items, NextToken: next}, err
	})
}

func changeLoadBalancers(r request, name string, values []string, targets, attach bool) error {
	g, err := requireGroup(r, name)
	if err != nil {
		return err
	}
	field := &g.LoadBalancerNames
	if targets {
		field = &g.TargetGroupARNs
	}
	if attach {
		*field = unique(append(*field, values...))
	} else {
		*field = slices.DeleteFunc(*field, func(s string) bool { return slices.Contains(values, s) })
	}
	return g.save(r)
}
