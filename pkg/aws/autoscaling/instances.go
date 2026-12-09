package autoscaling

import (
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/ec2"
)

func (s *Service) registerInstances() {
	register(s, "DescribeAutoScalingInstances", describeInstances)
	register(s, "SetInstanceHealth", setInstanceHealth)
	register(s, "TerminateInstanceInAutoScalingGroup", terminateInstance)
	register(s, "AttachInstances", attachInstances)
	register(s, "DetachInstances", detachInstances)
	register(s, "EnterStandby", enterStandby)
	register(s, "ExitStandby", exitStandby)
	register(s, "SetInstanceProtection", setInstanceProtection)
	register(s, "DescribeScalingActivities", describeActivities)
}

func describeInstances(r request, in *DescribeAutoScalingInstancesType) (*AutoScalingInstancesType, error) {
	groups, err := list[group](r, "group")
	if err != nil {
		return nil, err
	}
	var all []AutoScalingInstanceDetails
	for _, g := range groups {
		for _, id := range keys(g.Members) {
			m := g.Members[id]
			if !m.Warm && matches(in.InstanceIds, id) {
				entry := AutoScalingInstanceDetails{AutoScalingGroupName: g.AutoScalingGroupName}
				if err := copyFields(m.Instance, &entry); err != nil {
					return nil, err
				}
				entry.HealthStatus = strings.ToUpper(entry.HealthStatus)
				all = append(all, entry)
			}
		}
	}
	items, next, err := page(all, in.NextToken, in.MaxRecords)
	return &AutoScalingInstancesType{AutoScalingInstances: items, NextToken: next}, err
}

func findMember(r request, id string) (*group, *member, error) {
	groups, err := list[group](r, "group")
	if err != nil {
		return nil, nil, err
	}
	for _, g := range groups {
		if m := g.Members[id]; m != nil {
			return &g, m, nil
		}
	}
	return nil, nil, instanceNotFound(id)
}

func setInstanceHealth(r request, in *SetInstanceHealthQuery) (*empty, error) {
	g, m, err := findMember(r, in.InstanceId)
	if err != nil {
		return nil, err
	}
	if in.HealthStatus != "Healthy" && in.HealthStatus != "Unhealthy" {
		return nil, invalid("HealthStatus must be Healthy or Unhealthy")
	}
	m.HealthStatus, m.HealthAfter = in.HealthStatus, time.Time{}
	if in.HealthStatus == "Unhealthy" && otherwise(in.ShouldRespectGracePeriod, true) {
		m.HealthAfter = m.InService.Add(seconds(value(g.HealthCheckGracePeriod)))
	}
	return nil, g.save(r)
}

func terminateInstance(r request, in *TerminateInstanceInAutoScalingGroupType) (*ActivityType, error) {
	g, m, err := findMember(r, in.InstanceId)
	if err != nil {
		return nil, err
	}
	if in.ShouldDecrementDesiredCapacity == nil {
		return nil, invalid("ShouldDecrementDesiredCapacity is required")
	}
	if strings.HasPrefix(m.LifecycleState, "Terminating") {
		return nil, invalid("Instance %s is already terminating", m.InstanceId)
	}
	if value(in.ShouldDecrementDesiredCapacity) && !m.Warm {
		if err := g.checkCapacity(-1); err != nil {
			return nil, err
		}
		g.DesiredCapacity = ptr(value(g.DesiredCapacity) - 1)
	}
	if err := g.beginTermination(r, m, "An instance termination was requested"); err != nil {
		return nil, err
	}
	return &ActivityType{Activity: &g.Activities[0]}, g.save(r)
}

func attachInstances(r request, in *AttachInstancesQuery) (*empty, error) {
	g, err := requireGroup(r, in.AutoScalingGroupName)
	if err != nil {
		return nil, err
	}
	ids := unique(in.InstanceIds)
	if len(ids) == 0 {
		return nil, invalid("At least one instance ID is required")
	}
	if err := g.checkCapacity(len(ids)); err != nil {
		return nil, err
	}
	instances, err := r.s.options.EC2.AutoScalingInstances(r, "", ids)
	if err != nil {
		return nil, err
	}
	if len(instances) != len(ids) {
		return nil, invalid("One or more instances do not exist")
	}
	subnets, err := g.subnets(r)
	if err != nil {
		return nil, err
	}
	for _, v := range instances {
		if v.State == nil || v.State.Name != "running" {
			return nil, invalid("Instance %s is not running", v.InstanceId)
		}
		if !slices.ContainsFunc(subnets, func(sub ec2.Subnet) bool { return sub.SubnetId == v.SubnetId }) {
			return nil, invalid("Instance %s is not in a subnet configured for the group", v.InstanceId)
		}
		if slices.ContainsFunc(v.Tags, func(t ec2.Tag) bool { return t.Key == ec2.AutoScalingGroupTag }) {
			return nil, invalid("Instance %s is already part of an Auto Scaling group", v.InstanceId)
		}
	}
	if err := r.s.options.EC2.AutoScalingTag(r, g.AutoScalingGroupName, ids); err != nil {
		return nil, err
	}
	for _, v := range instances {
		g.newMember(r, v, "InService")
		g.activity(r, "Attaching EC2 instance: "+v.InstanceId, "An instance attachment was requested", "Successful")
	}
	g.DesiredCapacity = ptr(value(g.DesiredCapacity) + len(ids))
	return nil, g.save(r)
}

func detachInstances(r request, in *DetachInstancesQuery) (*DetachInstancesAnswer, error) {
	g, err := requireGroup(r, in.AutoScalingGroupName)
	if err != nil {
		return nil, err
	}
	members, err := g.requireMembers(in.InstanceIds, "")
	if err != nil {
		return nil, err
	}
	count := 0
	for _, m := range members {
		if m.LifecycleState != "InService" && m.LifecycleState != "Standby" {
			return nil, invalid("Instance %s cannot be detached in state %s", m.InstanceId, m.LifecycleState)
		}
		if m.active() {
			count++
		}
	}
	if value(in.ShouldDecrementDesiredCapacity) {
		if err := g.checkCapacity(-count); err != nil {
			return nil, err
		}
		g.DesiredCapacity = ptr(value(g.DesiredCapacity) - count)
	}
	if err := r.s.options.EC2.AutoScalingTag(r, "", unique(in.InstanceIds)); err != nil {
		return nil, err
	}
	out := &DetachInstancesAnswer{}
	for _, m := range members {
		delete(g.Members, m.InstanceId)
		out.Activities = append(out.Activities, g.activity(r, "Detaching EC2 instance: "+m.InstanceId, "An instance detachment was requested", "Successful"))
		g.event(r, "EC2 Instance Detach Successful", map[string]any{"AutoScalingGroupName": g.AutoScalingGroupName,
			"EC2InstanceId": m.InstanceId, "ActivityId": out.Activities[len(out.Activities)-1].ActivityId, "StatusCode": "Successful"})
	}
	return out, g.save(r)
}

func enterStandby(r request, in *EnterStandbyQuery) (*EnterStandbyAnswer, error) {
	activities, err := standby(r, in.AutoScalingGroupName, in.InstanceIds, true, value(in.ShouldDecrementDesiredCapacity))
	return &EnterStandbyAnswer{Activities: activities}, err
}

func exitStandby(r request, in *ExitStandbyQuery) (*ExitStandbyAnswer, error) {
	activities, err := standby(r, in.AutoScalingGroupName, in.InstanceIds, false, false)
	return &ExitStandbyAnswer{Activities: activities}, err
}

func standby(r request, name string, ids []string, enter, decrement bool) ([]Activity, error) {
	g, err := requireGroup(r, name)
	if err != nil {
		return nil, err
	}
	from, to := "Standby", "InService"
	if enter {
		from, to = to, from
	}
	members, err := g.requireMembers(ids, from)
	if err != nil {
		return nil, err
	}
	delta := len(members)
	if enter {
		delta = 0
		if decrement {
			delta = -len(members)
		}
	}
	if err := g.checkCapacity(delta); err != nil {
		return nil, err
	}
	g.DesiredCapacity = ptr(value(g.DesiredCapacity) + delta)
	var activities []Activity
	for _, m := range members {
		m.LifecycleState = to
		if !enter {
			m.InService = r.s.now()
		}
		activities = append(activities, g.activity(r, "Moving EC2 instance "+m.InstanceId+" to "+to, "An instance standby change was requested", "Successful"))
	}
	return activities, g.save(r)
}

func setInstanceProtection(r request, in *SetInstanceProtectionQuery) (*SetInstanceProtectionAnswer, error) {
	g, err := requireGroup(r, in.AutoScalingGroupName)
	if err != nil {
		return nil, err
	}
	members, err := g.requireMembers(in.InstanceIds, "InService")
	if err != nil {
		return nil, err
	}
	if in.ProtectedFromScaleIn == nil {
		return nil, invalid("ProtectedFromScaleIn is required")
	}
	for _, m := range members {
		m.ProtectedFromScaleIn = in.ProtectedFromScaleIn
	}
	return nil, g.save(r)
}

func describeActivities(r request, in *DescribeScalingActivitiesType) (*ActivitiesType, error) {
	groups, err := list[group](r, "group")
	if err != nil {
		return nil, err
	}
	var all []Activity
	for _, g := range groups {
		if in.AutoScalingGroupName != "" && in.AutoScalingGroupName != g.AutoScalingGroupName {
			continue
		}
		for _, a := range g.Activities {
			if matches(in.ActivityIds, a.ActivityId) {
				all = append(all, a)
			}
		}
	}
	slices.SortStableFunc(all, func(a, b Activity) int { return b.StartTime.Compare(a.StartTime.Time) })
	items, next, err := page(all, in.NextToken, in.MaxRecords)
	return &ActivitiesType{Activities: items, NextToken: next}, err
}

func unique(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return slices.Compact(out)
}
