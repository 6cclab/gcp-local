package ssm

import (
	"context"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/ec2"
)

// SetManagedInstances connects Systems Manager to EC2's guest runtime.
func (s *Service) SetManagedInstances(guests *ec2.Service, authorize func(context.Context, ec2.ManagedGuest) bool) {
	s.ec2, s.manageAllowed = guests, authorize
}

func (s *Service) managed(ctx context.Context) ([]ec2.ManagedGuest, error) {
	if s.ec2 == nil {
		return nil, nil
	}
	guests, err := s.ec2.ManagedGuests(ctx)
	if err != nil {
		return nil, err
	}
	if s.manageAllowed != nil {
		guests = slices.DeleteFunc(guests, func(g ec2.ManagedGuest) bool { return !s.manageAllowed(ctx, g) })
	}
	return guests, nil
}

func platform(g ec2.ManagedGuest) (string, string) {
	name, version, _ := strings.Cut(g.Distribution, ":")
	switch name {
	case "amazonlinux":
		name = "Amazon Linux"
	case "ubuntu":
		name = "Ubuntu"
	case "debian":
		name = "Debian"
	}
	return name, version
}

func (s *Service) describeManaged(ctx context.Context, in *DescribeInstanceInformationInput) (*DescribeInstanceInformationOutput, error) {
	guests, err := s.managed(ctx)
	if err != nil {
		return nil, err
	}
	filters := append([]InstanceInformationStringFilter(nil), in.Filters...)
	for _, f := range in.InstanceInformationFilterList {
		filters = append(filters, InstanceInformationStringFilter{Key: f.Key, Values: f.ValueSet})
	}
	var out []InstanceInformation
	for _, g := range guests {
		name, version := platform(g)
		info := InstanceInformation{InstanceId: g.ID, IPAddress: g.IP, IamRole: g.RoleName, PlatformType: "Linux", PlatformName: name,
			PlatformVersion: version, ResourceType: "EC2Instance", SourceId: g.ID, SourceType: "AWS::EC2::Instance", PingStatus: "ConnectionLost"}
		if g.Online {
			info.PingStatus, info.LastPingDateTime = "Online", stamp(s.now())
		}
		if !slices.ContainsFunc(filters, func(f InstanceInformationStringFilter) bool {
			switch f.Key {
			case "InstanceIds":
				return !slices.Contains(f.Values, g.ID)
			case "PingStatus":
				return !slices.Contains(f.Values, info.PingStatus)
			case "PlatformTypes":
				return !slices.Contains(f.Values, info.PlatformType)
			case "ResourceType":
				return !slices.Contains(f.Values, info.ResourceType)
			}
			return !matchesTarget(g, Target{Key: f.Key, Values: f.Values})
		}) {
			out = append(out, info)
		}
	}
	items, next, err := page(out, in.MaxResults, in.NextToken)
	return &DescribeInstanceInformationOutput{InstanceInformationList: items, NextToken: next}, err
}

func matchesTarget(g ec2.ManagedGuest, t Target) bool {
	switch t.Key {
	case "InstanceIds", "instanceids":
		return slices.Contains(t.Values, "*") || slices.Contains(t.Values, g.ID)
	case "tag-key":
		return slices.ContainsFunc(g.Tags, func(tag ec2.Tag) bool { return slices.Contains(t.Values, tag.Key) })
	default:
		key, ok := strings.CutPrefix(t.Key, "tag:")
		return ok && slices.ContainsFunc(g.Tags, func(tag ec2.Tag) bool { return tag.Key == key && slices.Contains(t.Values, tag.Value) })
	}
}

func selectGuests(guests []ec2.ManagedGuest, ids []string, targets []Target) []ec2.ManagedGuest {
	return slices.DeleteFunc(slices.Clone(guests), func(g ec2.ManagedGuest) bool {
		if len(ids) > 0 {
			return !slices.Contains(ids, g.ID)
		}
		return len(targets) == 0 || slices.ContainsFunc(targets, func(t Target) bool { return !matchesTarget(g, t) })
	})
}

// AuthorizationTargets resolves tag selectors before IAM evaluates the request.
func (s *Service) AuthorizationTargets(ctx context.Context, targets []Target) ([]string, error) {
	guests, err := s.managed(ctx)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, g := range selectGuests(guests, nil, targets) {
		ids = append(ids, g.ID)
	}
	return ids, nil
}
