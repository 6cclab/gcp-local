package autoscaling

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/ec2"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const serviceRolePath = ":role/aws-service-role/autoscaling.amazonaws.com/AWSServiceRoleForAutoScaling"

type group struct {
	AutoScalingGroup
	Members       map[string]*member
	Policies      map[string]ScalingPolicy
	Schedules     map[string]schedule
	Hooks         map[string]LifecycleHook
	Notifications map[string][]string
	Activities    []Activity
	Refreshes     []refresh
	LastScaling   time.Time
	LaunchIntent  *launchIntent
}

func (s *Service) registerGroups() {
	register(s, "CreateAutoScalingGroup", createGroup)
	register(s, "UpdateAutoScalingGroup", updateGroup)
	register(s, "DeleteAutoScalingGroup", deleteGroup)
	register(s, "DescribeAutoScalingGroups", describeGroups)
	register(s, "SetDesiredCapacity", func(r request, in *SetDesiredCapacityType) (*empty, error) {
		g, err := requireGroup(r, in.AutoScalingGroupName)
		if err != nil {
			return nil, err
		}
		if in.DesiredCapacity == nil || *in.DesiredCapacity < value(g.MinSize) || *in.DesiredCapacity > value(g.MaxSize) {
			return nil, invalid("Desired capacity must be between the specified min size and max size")
		}
		if !value(in.HonorCooldown) || !g.cooling(r.s.now(), value(g.DefaultCooldown)) {
			g.DesiredCapacity = in.DesiredCapacity
		}
		return nil, g.save(r)
	})
	register(s, "CreateLaunchConfiguration", createLaunchConfiguration)
	register(s, "DeleteLaunchConfiguration", func(r request, in *LaunchConfigurationNameType) (*empty, error) {
		groups, err := list[group](r, "group")
		if err != nil {
			return nil, err
		}
		for _, g := range groups {
			if g.LaunchConfigurationName == in.LaunchConfigurationName {
				return nil, protocol.Errorf(400, "ResourceInUse", "Cannot delete launch configuration %s because it is attached to AutoScalingGroup %s", in.LaunchConfigurationName, g.AutoScalingGroupName)
			}
		}
		return nil, remove(r, "launch-configuration", in.LaunchConfigurationName)
	})
	register(s, "DescribeLaunchConfigurations", func(r request, in *LaunchConfigurationNamesType) (*LaunchConfigurationsType, error) {
		all, err := list[LaunchConfiguration](r, "launch-configuration")
		if err != nil {
			return nil, err
		}
		all = slices.DeleteFunc(all, func(l LaunchConfiguration) bool {
			return !matches(in.LaunchConfigurationNames, l.LaunchConfigurationName)
		})
		items, next, err := page(all, in.NextToken, in.MaxRecords)
		return &LaunchConfigurationsType{LaunchConfigurations: items, NextToken: next}, err
	})
}

func createGroup(r request, in *CreateAutoScalingGroupType) (*empty, error) {
	if in.AutoScalingGroupName == "" || in.MinSize == nil || in.MaxSize == nil {
		return nil, invalid("AutoScalingGroupName, MinSize and MaxSize are required")
	}
	if g, err := load[group](r, "group", in.AutoScalingGroupName); err != nil {
		return nil, err
	} else if g != nil {
		return nil, duplicate("AutoScalingGroup by this name already exists")
	}
	g := group{Members: map[string]*member{}, Policies: map[string]ScalingPolicy{}, Hooks: map[string]LifecycleHook{},
		Schedules: map[string]schedule{}, Notifications: map[string][]string{}}
	// Tags are normalized separately because the response includes the owning resource.
	tags := in.Tags
	in.Tags = nil
	if err := copyFields(in, &g.AutoScalingGroup); err != nil {
		return nil, err
	}
	for _, tag := range tags {
		g.putTag(tag)
	}
	g.AutoScalingGroupARN = awslocal.MakeARN("autoscaling", r.Region, r.Account, "autoScalingGroup:"+uuid.NewString()+":autoScalingGroupName/"+in.AutoScalingGroupName)
	g.CreatedTime = stamp(r.s.now())
	g.DefaultCooldown = ptr(otherwise(g.DefaultCooldown, 300))
	g.HealthCheckGracePeriod = ptr(value(g.HealthCheckGracePeriod))
	g.NewInstancesProtectedFromScaleIn = ptr(value(g.NewInstancesProtectedFromScaleIn))
	g.CapacityRebalance = ptr(value(g.CapacityRebalance))
	g.MaxInstanceLifetime = ptr(value(g.MaxInstanceLifetime))
	if g.HealthCheckType == "" {
		g.HealthCheckType = "EC2"
	}
	if len(g.TerminationPolicies) == 0 {
		g.TerminationPolicies = []string{"Default"}
	}
	if g.ServiceLinkedRoleARN == "" {
		g.ServiceLinkedRoleARN = "arn:aws:iam::" + r.Account + serviceRolePath
		if r.s.options.EnsureServiceRole != nil {
			if err := r.s.options.EnsureServiceRole(r); err != nil {
				return nil, err
			}
		}
	}
	if g.DesiredCapacity == nil {
		g.DesiredCapacity = g.MinSize
	}
	if err := g.capacity(g.MinSize, g.MaxSize, g.DesiredCapacity); err != nil {
		return nil, err
	}
	if err := g.validateLaunch(r); err != nil {
		return nil, err
	}
	if err := g.setZones(r); err != nil {
		return nil, err
	}
	for _, spec := range in.LifecycleHookSpecificationList {
		var hook LifecycleHook
		if err := copyFields(spec, &hook); err != nil {
			return nil, err
		}
		if err := g.putHook(hook); err != nil {
			return nil, err
		}
	}
	return nil, g.save(r)
}

func updateGroup(r request, in *UpdateAutoScalingGroupType) (*empty, error) {
	g, err := requireGroup(r, in.AutoScalingGroupName)
	if err != nil {
		return nil, err
	}
	if g.Status == "Delete in progress" {
		return nil, invalid("AutoScalingGroup is being deleted")
	}
	launchChanged := in.LaunchTemplate != nil || in.MixedInstancesPolicy != nil || in.LaunchConfigurationName != ""
	if launchChanged {
		g.LaunchTemplate, g.MixedInstancesPolicy, g.LaunchConfigurationName = nil, nil, ""
	}
	if in.VPCZoneIdentifier != "" {
		g.AvailabilityZones, g.AvailabilityZoneIds = nil, nil
	} else if len(in.AvailabilityZones) > 0 || len(in.AvailabilityZoneIds) > 0 {
		g.VPCZoneIdentifier = ""
		if len(in.AvailabilityZones) > 0 {
			g.AvailabilityZoneIds = nil
		} else {
			g.AvailabilityZones = nil
		}
	}
	if err := copyFields(in, &g.AutoScalingGroup); err != nil {
		return nil, err
	}
	if err := g.capacity(g.MinSize, g.MaxSize, in.DesiredCapacity); err != nil {
		return nil, err
	}
	if launchChanged {
		if err := g.validateLaunch(r); err != nil {
			return nil, err
		}
	}
	if err := g.setZones(r); err != nil {
		return nil, err
	}
	return nil, g.save(r)
}

func (g *group) capacity(minimum, maximum, desired *int) error {
	low, high := otherwise(minimum, value(g.MinSize)), otherwise(maximum, value(g.MaxSize))
	if low < 0 || high < low {
		return invalid("MinSize must be non-negative and less than or equal to MaxSize")
	}
	if desired != nil && (*desired < low || *desired > high) {
		return invalid("Desired capacity must be between the specified min size and max size")
	}
	g.MinSize, g.MaxSize = ptr(low), ptr(high)
	g.DesiredCapacity = ptr(otherwise(desired, min(high, max(low, value(g.DesiredCapacity)))))
	return nil
}

func (g *group) validateLaunch(r request) error {
	launch, err := g.launchRequest(r)
	if err != nil {
		return err
	}
	if r.s.options.EC2 == nil {
		return invalid("EC2 is unavailable")
	}
	_, err = r.s.options.EC2.CheckAutoScalingProfile(r, launch)
	return err
}

func (g *group) launchRequest(r request) (ec2.RunInstancesRequest, error) {
	var in ec2.RunInstancesRequest
	if g.LaunchConfigurationName != "" && (g.LaunchTemplate != nil || g.MixedInstancesPolicy != nil) ||
		g.LaunchTemplate != nil && g.MixedInstancesPolicy != nil {
		return in, invalid("Specify only one launch configuration, launch template, or mixed instances policy")
	}
	if g.LaunchConfigurationName != "" {
		cfg, err := load[LaunchConfiguration](r, "launch-configuration", g.LaunchConfigurationName)
		if err != nil {
			return in, err
		}
		if cfg == nil {
			return in, invalid("Launch Configuration name not found - %s", g.LaunchConfigurationName)
		}
		return configurationRequest(cfg)
	}
	template := g.LaunchTemplate
	if policy := g.MixedInstancesPolicy; policy != nil && policy.LaunchTemplate != nil {
		template = policy.LaunchTemplate.LaunchTemplateSpecification
		if overrides := policy.LaunchTemplate.Overrides; len(overrides) > 0 {
			in.InstanceType = overrides[0].InstanceType
			if overrides[0].LaunchTemplateSpecification != nil {
				template = overrides[0].LaunchTemplateSpecification
			}
		}
	}
	if template == nil {
		return in, invalid("A launch configuration or launch template is required")
	}
	in.LaunchTemplate = &ec2.LaunchTemplateSpecification{LaunchTemplateId: template.LaunchTemplateId,
		LaunchTemplateName: template.LaunchTemplateName, Version: template.Version}
	return in, nil
}

func (g *group) setZones(r request) error {
	subnets, err := g.subnets(r)
	if err != nil {
		return err
	}
	g.AvailabilityZones, g.AvailabilityZoneIds = nil, nil
	for _, sub := range subnets {
		g.AvailabilityZones = append(g.AvailabilityZones, sub.AvailabilityZone)
		g.AvailabilityZoneIds = append(g.AvailabilityZoneIds, sub.AvailabilityZoneId)
	}
	slices.Sort(g.AvailabilityZoneIds)
	g.AvailabilityZoneIds = slices.Compact(g.AvailabilityZoneIds)
	slices.Sort(g.AvailabilityZones)
	g.AvailabilityZones = slices.Compact(g.AvailabilityZones)
	return nil
}

func (g *group) subnets(r request) ([]ec2.Subnet, error) {
	all, err := r.s.options.EC2.AutoScalingSubnets(r)
	if err != nil {
		return nil, err
	}
	var out []ec2.Subnet
	if g.VPCZoneIdentifier != "" {
		for id := range strings.SplitSeq(g.VPCZoneIdentifier, ",") {
			id = strings.TrimSpace(id)
			i := slices.IndexFunc(all, func(sub ec2.Subnet) bool { return sub.SubnetId == id })
			if i < 0 {
				return nil, invalid("The subnet ID %s does not exist", id)
			}
			out = append(out, all[i])
		}
	} else {
		for _, sub := range all {
			if value(sub.DefaultForAz) && matches(g.AvailabilityZones, sub.AvailabilityZone) && matches(g.AvailabilityZoneIds, sub.AvailabilityZoneId) {
				out = append(out, sub)
			}
		}
	}
	if len(out) == 0 {
		return nil, invalid("No subnets found for Auto Scaling group %s", g.AutoScalingGroupName)
	}
	for _, sub := range out[1:] {
		if sub.VpcId != out[0].VpcId {
			return nil, invalid("All subnets must belong to the same VPC")
		}
	}
	return out, nil
}

func deleteGroup(r request, in *DeleteAutoScalingGroupType) (*empty, error) {
	g, err := load[group](r, "group", in.AutoScalingGroupName)
	if err != nil || g == nil {
		return nil, err
	}
	if !value(in.ForceDelete) && (len(g.Members) > 0 || value(g.DesiredCapacity) > 0 || g.LaunchIntent != nil) {
		return nil, protocol.Errorf(400, "ResourceInUse", "Cannot delete AutoScalingGroup %s while there are instances or pending scaling activities", g.AutoScalingGroupName)
	}
	g.Status = "Delete in progress"
	if err := g.save(r); err != nil {
		return nil, err
	}
	return nil, g.delete(r)
}

func (g *group) delete(r request) error {
	if g.LaunchIntent != nil {
		if err := g.finishLaunch(r); err != nil && g.LaunchIntent != nil {
			return err
		}
	}
	for _, id := range keys(g.Members) {
		if err := g.terminate(r, g.Members[id]); err != nil {
			return err
		}
	}
	for _, p := range g.Policies {
		if err := deletePolicyAlarms(r, p.Alarms); err != nil {
			return err
		}
	}
	if err := remove(r, "group", g.AutoScalingGroupName); err != nil {
		return err
	}
	g.registerTargets(r, nil)
	return nil
}

func describeGroups(r request, in *AutoScalingGroupNamesType) (*AutoScalingGroupsType, error) {
	all, err := list[group](r, "group")
	if err != nil {
		return nil, err
	}
	var out []AutoScalingGroup
	for _, g := range all {
		if !matches(in.AutoScalingGroupNames, g.AutoScalingGroupName) || !groupMatches(g, in.Filters) {
			continue
		}
		g.Instances = nil
		warm := 0
		for _, id := range keys(g.Members) {
			m := g.Members[id]
			if m.Warm {
				warm++
			} else if otherwise(in.IncludeInstances, true) {
				g.Instances = append(g.Instances, m.Instance)
			}
		}
		if g.WarmPoolConfiguration != nil {
			g.WarmPoolSize = ptr(warm)
		}
		out = append(out, g.AutoScalingGroup)
	}
	items, next, err := page(out, in.NextToken, in.MaxRecords)
	return &AutoScalingGroupsType{AutoScalingGroups: items, NextToken: next}, err
}

func createLaunchConfiguration(r request, in *CreateLaunchConfigurationType) (*empty, error) {
	if in.LaunchConfigurationName == "" || in.ImageId == "" || in.InstanceType == "" {
		return nil, invalid("LaunchConfigurationName, ImageId and InstanceType are required")
	}
	if existing, err := load[LaunchConfiguration](r, "launch-configuration", in.LaunchConfigurationName); err != nil {
		return nil, err
	} else if existing != nil {
		return nil, duplicate("Launch Configuration by this name already exists")
	}
	var cfg LaunchConfiguration
	if err := copyFields(in, &cfg); err != nil {
		return nil, err
	}
	cfg.CreatedTime = stamp(r.s.now())
	cfg.LaunchConfigurationARN = awslocal.MakeARN("autoscaling", r.Region, r.Account, "launchConfiguration:"+uuid.NewString()+":launchConfigurationName/"+cfg.LaunchConfigurationName)
	if cfg.InstanceMonitoring == nil {
		cfg.InstanceMonitoring = &InstanceMonitoring{Enabled: ptr(true)}
	}
	launch, err := configurationRequest(&cfg)
	if err != nil {
		return nil, err
	}
	if r.s.options.EC2 == nil {
		return nil, invalid("EC2 is unavailable")
	}
	if _, err := r.s.options.EC2.CheckAutoScalingProfile(r, launch); err != nil {
		return nil, err
	}
	return nil, save(r, "launch-configuration", cfg.LaunchConfigurationName, cfg)
}

func configurationRequest(cfg *LaunchConfiguration) (ec2.RunInstancesRequest, error) {
	var in ec2.RunInstancesRequest
	converted := *cfg
	converted.IamInstanceProfile = ""
	converted.SecurityGroups = nil
	if err := copyFields(converted, &in); err != nil {
		return in, err
	}
	for _, group := range cfg.SecurityGroups {
		if strings.HasPrefix(group, "sg-") {
			in.SecurityGroupIds = append(in.SecurityGroupIds, group)
		} else {
			in.SecurityGroups = append(in.SecurityGroups, group)
		}
	}
	// The response and EC2 launch shapes use different names for monitoring.
	if cfg.InstanceMonitoring != nil {
		in.Monitoring = &ec2.RunInstancesMonitoringEnabled{Enabled: cfg.InstanceMonitoring.Enabled}
	}
	if cfg.PlacementTenancy != "" {
		in.Placement = &ec2.Placement{Tenancy: cfg.PlacementTenancy}
	}
	if cfg.IamInstanceProfile != "" {
		in.IamInstanceProfile = &ec2.IamInstanceProfileSpecification{Name: cfg.IamInstanceProfile}
		if strings.HasPrefix(cfg.IamInstanceProfile, "arn:") {
			in.IamInstanceProfile = &ec2.IamInstanceProfileSpecification{Arn: cfg.IamInstanceProfile}
		}
	}
	if cfg.AssociatePublicIpAddress != nil {
		in.NetworkInterfaces = []ec2.InstanceNetworkInterfaceSpecification{{DeviceIndex: ptr(0), AssociatePublicIpAddress: cfg.AssociatePublicIpAddress}}
	}
	return in, nil
}

func (g *group) serviceContext(r request) context.Context {
	caller := r.Caller
	caller.Arn = g.ServiceLinkedRoleARN
	caller.AccessKey, caller.UserID = "", ""
	return protocol.WithCaller(r, caller)
}

func (g *group) cooling(now time.Time, cooldown int) bool {
	return now.Before(g.LastScaling.Add(seconds(cooldown)))
}

func (g *group) suspended(process string) bool {
	return slices.ContainsFunc(g.SuspendedProcesses, func(p SuspendedProcess) bool { return p.ProcessName == process })
}
