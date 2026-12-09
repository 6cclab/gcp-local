package autoscaling

import (
	"cmp"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/ec2"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type member struct {
	Instance
	Launched    time.Time
	InService   time.Time
	Subnet      string
	Warm        bool
	FromWarm    bool
	HealthAfter time.Time
	HookActions map[string]hookAction
	ActivityID  string
}

func (m *member) active() bool {
	return !m.Warm && (m.LifecycleState == "InService" || strings.HasPrefix(m.LifecycleState, "Pending"))
}

type launchIntent struct {
	Input         ec2.RunInstancesRequest
	Tags          []ec2.Tag
	Configuration string
	Warm          bool
	Replacing     string
}

func (g *group) tick(r request) error {
	if g.Status == "Delete in progress" {
		return g.delete(r)
	}
	if g.LaunchIntent != nil {
		if err := g.finishLaunch(r); err != nil {
			return g.recordLaunchFailure(r, err)
		}
	}
	g.runSchedules(r)
	instances, err := r.s.options.EC2.AutoScalingInstances(r, g.AutoScalingGroupName, keys(g.Members))
	if err != nil {
		return err
	}
	byID := map[string]ec2.Instance{}
	for _, instance := range instances {
		byID[instance.InstanceId] = instance
	}
	for _, id := range keys(g.Members) {
		if err := g.advanceMember(r, g.Members[id], byID[id]); err != nil {
			return err
		}
	}
	if err := g.reconcile(r); err != nil {
		return err
	}
	return g.save(r)
}

func (g *group) advanceMember(r request, m *member, instance ec2.Instance) error {
	now := r.s.now()
	state := ""
	if instance.State != nil {
		state = instance.State.Name
	}
	if state == "" || state == "terminated" || state == "shutting-down" {
		if m.LifecycleState == "Terminating:Wait" {
			g.finishActivity(r, m.ActivityID, "Successful", "")
		} else if strings.Contains(m.LifecycleState, "Pending") {
			g.finishActivity(r, m.ActivityID, "Failed", "The instance terminated before entering service")
			g.instanceEvent(r, "launch", "Failed", m)
		} else {
			g.activity(r, "Terminating EC2 instance: "+m.InstanceId, "The EC2 instance was terminated", "Successful")
		}
		delete(g.Members, m.InstanceId)
		g.instanceEvent(r, "terminate", "Successful", m)
		return nil
	}
	switch m.LifecycleState {
	case "Pending:Wait", "Warmed:Pending:Wait", "Terminating:Wait":
		return g.expireHooks(r, m)
	case "Pending", "Warmed:Pending":
		if state == "running" && !g.beginHooks(r, m, launchingHook) {
			return g.finishTransition(r, m, "CONTINUE")
		}
	case "Warmed:Pending:Proceed":
		if state == "stopped" {
			m.LifecycleState = "Warmed:Stopped"
			g.finishActivity(r, m.ActivityID, "Successful", "")
			g.instanceEvent(r, "launch", "Successful", m)
		}
	case "InService":
		if state != "running" && state != "pending" {
			m.HealthStatus, m.HealthAfter = "Unhealthy", time.Time{}
		} else if state == "running" && !g.suspended("HealthCheck") && !now.Before(m.InService.Add(seconds(value(g.HealthCheckGracePeriod)))) {
			healthy, err := r.s.options.EC2.AutoScalingHealthy(r, m.InstanceId)
			if err != nil {
				return err
			}
			if !healthy {
				m.HealthStatus, m.HealthAfter = "Unhealthy", time.Time{}
			}
		}
		if m.HealthStatus == "Unhealthy" && !now.Before(m.HealthAfter) && !g.suspended("ReplaceUnhealthy") && !g.suspended("Terminate") {
			return g.beginTermination(r, m, "The instance failed its health checks")
		}
	}
	return nil
}

func (g *group) reconcile(r request) error {
	desired := value(g.DesiredCapacity)
	active := 0
	for _, m := range g.Members {
		if m.active() {
			active++
		}
	}
	if g.refreshActive() && !g.suspended("InstanceRefresh") && active == desired {
		if err := g.advanceRefresh(r); err != nil {
			return err
		}
		// A refresh may launch a surge instance or drop below desired capacity.
		// Its own state machine controls capacity while the batch is in flight.
		return g.reconcileWarmPool(r)
	}
	if g.refreshActive() && g.Refreshes[0].SurgeID != "" {
		return g.advanceRefresh(r)
	}
	for active > desired && !g.suspended("Terminate") {
		m := g.scaleInCandidate(r.s.now())
		if m == nil {
			break
		}
		if g.WarmPoolConfiguration != nil && value(otherwise(g.WarmPoolConfiguration.InstanceReusePolicy, InstanceReusePolicy{}).ReuseOnScaleIn) &&
			g.warmCount() < g.desiredWarm() && m.LifecycleState == "InService" {
			if err := g.returnToWarmPool(r, m); err != nil {
				return err
			}
		} else if err := g.beginTermination(r, m, "The group's desired capacity decreased"); err != nil {
			return err
		}
		active--
	}
	for active < desired && !g.suspended("Launch") {
		promoted, err := g.promoteWarm(r)
		if err != nil {
			return err
		}
		if !promoted {
			if err := g.launch(r, false, ""); err != nil {
				return g.recordLaunchFailure(r, err)
			}
		}
		active++
	}
	return g.reconcileWarmPool(r)
}

func (g *group) launch(r request, warm bool, replacing string) error {
	in, err := g.launchRequest(r)
	if err != nil {
		return err
	}
	subnets, err := g.subnets(r)
	if err != nil {
		return err
	}
	zones, perSubnet := map[string]int{}, map[string]int{}
	for _, m := range g.Members {
		if m.Warm == warm && !strings.HasPrefix(m.LifecycleState, "Terminating") {
			zones[m.AvailabilityZone]++
			perSubnet[m.Subnet]++
		}
	}
	subnets = slices.DeleteFunc(subnets, func(sub ec2.Subnet) bool { return value(sub.AvailableIpAddressCount) == 0 })
	if len(subnets) == 0 {
		return invalid("No subnet has free addresses")
	}
	slices.SortStableFunc(subnets, func(a, b ec2.Subnet) int {
		if diff := zones[a.AvailabilityZone] - zones[b.AvailabilityZone]; diff != 0 {
			return diff
		}
		return perSubnet[a.SubnetId] - perSubnet[b.SubnetId]
	})
	sub := subnets[0]
	in.SubnetId = sub.SubnetId
	tags := []ec2.Tag{}
	for _, tag := range g.Tags {
		if value(tag.PropagateAtLaunch) {
			tags = append(tags, ec2.Tag{Key: tag.Key, Value: tag.Value})
		}
	}
	tags = append(tags, ec2.Tag{Key: ec2.AutoScalingGroupTag, Value: g.AutoScalingGroupName})
	// The EC2 client token allows the tick to resume if EC2 committed a
	// launch before the group could record its new member.
	in.ClientToken = uuid.NewString()
	g.LaunchIntent = &launchIntent{Input: in, Tags: tags, Configuration: g.LaunchConfigurationName, Warm: warm, Replacing: replacing}
	if err := g.save(r); err != nil {
		return err
	}
	return g.finishLaunch(r)
}

func (g *group) finishLaunch(r request) error {
	plan := g.LaunchIntent
	reservation, template, err := r.s.options.EC2.RunAutoScalingInstance(g.serviceContext(r), plan.Input, slices.Clone(plan.Tags))
	if err != nil {
		var fault *protocol.Error
		if errors.As(err, &fault) && fault.Status < 500 {
			g.LaunchIntent = nil
		}
		return err
	}
	instance := reservation.Instances[0]
	m := g.newMember(r, instance, "Pending")
	m.LaunchConfigurationName = plan.Configuration
	if template != nil {
		m.LaunchTemplate = &LaunchTemplateSpecification{LaunchTemplateId: template.LaunchTemplateId,
			LaunchTemplateName: template.LaunchTemplateName, Version: template.Version}
	}
	m.Warm = plan.Warm
	if plan.Warm {
		m.LifecycleState = "Warmed:Pending"
	}
	m.ActivityID = g.activity(r, "Launching a new EC2 instance: "+m.InstanceId, "The group's capacity is below its target", "InProgress").ActivityId
	if plan.Replacing != "" && g.refreshActive() {
		g.Refreshes[0].SurgeID, g.Refreshes[0].Replacing = m.InstanceId, plan.Replacing
	}
	g.LaunchIntent = nil
	return g.save(r)
}

func (g *group) recordLaunchFailure(r request, err error) error {
	if g.LaunchIntent != nil {
		return err
	}
	g.failedLaunch(r, err)
	return g.save(r)
}

func (g *group) newMember(r request, v ec2.Instance, lifecycle string) *member {
	m := &member{Instance: Instance{
		InstanceId: v.InstanceId, InstanceType: v.InstanceType, ImageId: v.ImageId,
		LifecycleState: lifecycle, HealthStatus: "Healthy",
		ProtectedFromScaleIn: ptr(value(g.NewInstancesProtectedFromScaleIn)),
	}, Launched: v.LaunchTime.Time, Subnet: v.SubnetId}
	if v.Placement != nil {
		m.AvailabilityZone, m.AvailabilityZoneId = v.Placement.AvailabilityZone, v.Placement.AvailabilityZoneId
	}
	if lifecycle == "InService" {
		m.InService = r.s.now()
	}
	g.Members[m.InstanceId] = m
	return m
}

func (g *group) failedLaunch(r request, err error) {
	message := err.Error()
	if len(g.Activities) > 0 && g.Activities[0].StatusCode == "Failed" && g.Activities[0].StatusMessage == message &&
		r.s.now().Sub(g.Activities[0].StartTime.Time) < time.Minute {
		return
	}
	a := g.activity(r, "Launching a new EC2 instance", "The group's capacity is below its target", "Failed")
	g.finishActivity(r, a.ActivityId, "Failed", message)
	g.instanceEvent(r, "launch", "Failed", nil)
}

func (g *group) beginTermination(r request, m *member, cause string) error {
	m.ActivityID = g.activity(r, "Terminating EC2 instance: "+m.InstanceId, cause, "InProgress").ActivityId
	if g.beginHooks(r, m, terminatingHook) {
		return nil
	}
	return g.terminate(r, m)
}

func (g *group) terminate(r request, m *member) error {
	err := r.s.options.EC2.AutoScalingChange(g.serviceContext(r), "terminate", m.InstanceId)
	if err != nil && protocol.AsError(err).Code != "InvalidInstanceID.NotFound" {
		return err
	}
	delete(g.Members, m.InstanceId)
	g.LastScaling = r.s.now()
	g.finishActivity(r, m.ActivityID, "Successful", "")
	g.instanceEvent(r, "terminate", "Successful", m)
	return nil
}

func (g *group) activity(r request, description, cause, status string) Activity {
	now := stamp(r.s.now())
	a := Activity{ActivityId: uuid.NewString(), AutoScalingGroupName: g.AutoScalingGroupName, AutoScalingGroupARN: g.AutoScalingGroupARN,
		Description: description, Cause: cause, StatusCode: status, StartTime: now, Progress: ptr(0)}
	if status == "Successful" {
		a.Progress, a.EndTime = ptr(100), now
	}
	g.Activities = append([]Activity{a}, g.Activities...)
	return a
}

func (g *group) finishActivity(r request, id, status, message string) {
	for i := range g.Activities {
		a := &g.Activities[i]
		if a.ActivityId == id {
			a.StatusCode, a.StatusMessage = status, message
			a.EndTime, a.Progress = stamp(r.s.now()), ptr(100)
			return
		}
	}
}

func (g *group) scaleInCandidate(now time.Time) *member {
	counts := map[string]int{}
	var candidates []*member
	for _, id := range keys(g.Members) {
		m := g.Members[id]
		if m.active() {
			counts[m.AvailabilityZone]++
			if !value(m.ProtectedFromScaleIn) {
				candidates = append(candidates, m)
			}
		}
	}
	slices.SortStableFunc(candidates, func(a, b *member) int {
		if diff := counts[b.AvailabilityZone] - counts[a.AvailabilityZone]; diff != 0 {
			return diff
		}
		return g.terminationOrder(now, a, b)
	})
	if len(candidates) == 0 {
		return nil
	}
	return candidates[0]
}

func (g *group) terminationOrder(now time.Time, a, b *member) int {
	policies := g.TerminationPolicies
	if len(policies) == 0 {
		policies = []string{"Default"}
	}
	for _, policy := range policies {
		var cmp int
		switch policy {
		case "OldestInstance":
			cmp = a.Launched.Compare(b.Launched)
		case "NewestInstance":
			cmp = b.Launched.Compare(a.Launched)
		case "OldestLaunchConfiguration":
			if a.LaunchConfigurationName != b.LaunchConfigurationName {
				cmp = a.Launched.Compare(b.Launched)
			}
		case "OldestLaunchTemplate", "Default":
			cmp = g.compareLaunch(a, b, policy == "Default")
			if cmp == 0 && policy == "Default" {
				cmp = billingHourOrder(now, a, b)
			}
		case "ClosestToNextInstanceHour":
			cmp = billingHourOrder(now, a, b)
		}
		if cmp != 0 {
			return cmp
		}
	}
	return 0
}

func (g *group) compareLaunch(a, b *member, includeConfigurations bool) int {
	if a.LaunchTemplate == nil || b.LaunchTemplate == nil {
		if !includeConfigurations {
			return 0
		}
		if a.LaunchTemplate != b.LaunchTemplate {
			if a.LaunchTemplate == nil {
				return -1
			}
			return 1
		}
		if a.LaunchConfigurationName != b.LaunchConfigurationName {
			return a.Launched.Compare(b.Launched)
		}
		return 0
	}
	current := g.LaunchTemplate
	if g.MixedInstancesPolicy != nil && g.MixedInstancesPolicy.LaunchTemplate != nil {
		current = g.MixedInstancesPolicy.LaunchTemplate.LaunchTemplateSpecification
	}
	if current != nil {
		matches := func(p *LaunchTemplateSpecification) bool {
			return current.LaunchTemplateId != "" && current.LaunchTemplateId == p.LaunchTemplateId ||
				current.LaunchTemplateName != "" && current.LaunchTemplateName == p.LaunchTemplateName
		}
		if ma, mb := matches(a.LaunchTemplate), matches(b.LaunchTemplate); ma != mb {
			if ma {
				return 1
			}
			return -1
		}
	}
	if a.LaunchTemplate.LaunchTemplateId != b.LaunchTemplate.LaunchTemplateId {
		return a.Launched.Compare(b.Launched)
	}
	av, _ := strconv.Atoi(a.LaunchTemplate.Version)
	bv, _ := strconv.Atoi(b.LaunchTemplate.Version)
	return av - bv
}

func billingHourOrder(now time.Time, a, b *member) int {
	return cmp.Compare(now.Sub(b.Launched)%time.Hour, now.Sub(a.Launched)%time.Hour)
}

func (g *group) inService(r request, m *member) {
	m.LifecycleState = "InService"
	m.InService = r.s.now()
	g.LastScaling = m.InService
	g.finishActivity(r, m.ActivityID, "Successful", "")
	g.instanceEvent(r, "launch", "Successful", m)
}

func (g *group) checkCapacity(delta int) error {
	desired := value(g.DesiredCapacity) + delta
	if desired < value(g.MinSize) || desired > value(g.MaxSize) {
		return invalid("The requested operation would change desired capacity to %d, outside the group's min and max size", desired)
	}
	return nil
}

func instanceNotFound(id string) error {
	return invalid("Instance %s is not part of an Auto Scaling group", id)
}

func (g *group) requireMembers(ids []string, state string) ([]*member, error) {
	if len(ids) == 0 {
		return nil, invalid("At least one instance ID is required")
	}
	var members []*member
	seen := map[string]bool{}
	for _, id := range ids {
		m := g.Members[id]
		if m == nil || m.Warm {
			return nil, instanceNotFound(id)
		}
		if state != "" && m.LifecycleState != state {
			return nil, invalid("Instance %s is in %s instead of %s", id, m.LifecycleState, state)
		}
		if !seen[id] {
			members = append(members, m)
			seen[id] = true
		}
	}
	return members, nil
}
