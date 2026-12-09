package ec2

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const AutoScalingGroupTag = "aws:autoscaling:groupName"

type scalingLaunch struct{ tags []Tag }
type scalingLaunchKey struct{}

func internal[T any](s *Service, ctx context.Context, fn func(request) (*T, error)) (*T, error) {
	caller := protocol.CallerFrom(ctx)
	sc := scope{caller.Account, caller.Region}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, fmt.Errorf("EC2 is closed")
	}
	if !s.scopes[sc] {
		if _, err := transact(s, sc, seed); err != nil {
			return nil, err
		}
		s.scopes[sc] = true
	}
	return transact(s, sc, func(r request) (*T, error) {
		r.ctx = ctx
		return fn(r)
	})
}

// RunAutoScalingInstance runs the usual EC2 launch as an Auto Scaling service role.
func (s *Service) RunAutoScalingInstance(ctx context.Context, in RunInstancesRequest, tags []Tag) (*Reservation, *LaunchTemplateSpecification, error) {
	ctx = context.WithValue(ctx, scalingLaunchKey{}, scalingLaunch{tags})
	in.MinCount, in.MaxCount = ptr(1), ptr(1)
	out, err := internal(s, ctx, func(r request) (*Reservation, error) { return runInstances(r, &in) })
	return out, in.LaunchTemplate, err
}

// CheckAutoScalingProfile checks the submitting caller's permission to pass the
// instance profile role before a group can use the configuration asynchronously.
func (s *Service) CheckAutoScalingProfile(ctx context.Context, in RunInstancesRequest) (*LaunchTemplateSpecification, error) {
	return internal(s, ctx, func(r request) (*LaunchTemplateSpecification, error) {
		var resolved *LaunchTemplateSpecification
		if p := in.LaunchTemplate; p != nil {
			t, err := lookupTemplate(r, p.LaunchTemplateId, p.LaunchTemplateName)
			if err != nil {
				return nil, err
			}
			v, err := lookupVersion(t, p.Version)
			if err != nil {
				return nil, err
			}
			resolved = &LaunchTemplateSpecification{LaunchTemplateId: t.LaunchTemplateId, LaunchTemplateName: t.LaunchTemplateName, Version: fmt.Sprint(val(v.VersionNumber))}
			if err := applyLaunchTemplate(r, &in); err != nil {
				return nil, err
			}
		}
		if p := in.IamInstanceProfile; p != nil {
			profile, err := resolveProfile(s, r.account, fallback(p.Arn, p.Name))
			if err != nil {
				return nil, invalid("Invalid IAM instance profile: %v", err)
			}
			if err := checkProfileRole(r, profile); err != nil {
				return nil, err
			}
		}
		return resolved, nil
	})
}

func applyScalingLaunch(in *RunInstancesRequest, launch scalingLaunch) {
	for i := range in.NetworkInterfaces {
		if val(in.NetworkInterfaces[i].DeviceIndex) == 0 && in.SubnetId != "" {
			in.NetworkInterfaces[i].SubnetId = in.SubnetId
		}
	}
	i := slices.IndexFunc(in.TagSpecifications, func(t TagSpecification) bool { return t.ResourceType == "instance" })
	if i < 0 {
		in.TagSpecifications = append(in.TagSpecifications, TagSpecification{ResourceType: "instance"})
		i = len(in.TagSpecifications) - 1
	}
	for _, tag := range launch.tags {
		existing := slices.IndexFunc(in.TagSpecifications[i].Tags, func(t Tag) bool { return t.Key == tag.Key })
		if existing < 0 {
			in.TagSpecifications[i].Tags = append(in.TagSpecifications[i].Tags, tag)
		} else {
			in.TagSpecifications[i].Tags[existing] = tag
		}
	}
}

func (s *Service) AutoScalingSubnets(ctx context.Context) ([]Subnet, error) {
	p, err := internal(s, ctx, func(r request) (*[]Subnet, error) {
		out, err := selectRecords(r, subnets, nil, func(Subnet) bool { return true })
		return &out, err
	})
	if err != nil {
		return nil, err
	}
	return *p, nil
}

func (s *Service) AutoScalingInstances(ctx context.Context, group string, ids []string) ([]Instance, error) {
	p, err := internal(s, ctx, func(r request) (*[]Instance, error) {
		all, err := records[instanceRecord](r, instances)
		var out []Instance
		for _, item := range all {
			v := item.data.Instance
			if slices.Contains(ids, v.InstanceId) || group != "" && slices.Contains(v.Tags, Tag{Key: AutoScalingGroupTag, Value: group}) {
				out = append(out, v)
			}
		}
		return &out, err
	})
	if err != nil {
		return nil, err
	}
	return *p, nil
}

func (s *Service) AutoScalingTag(ctx context.Context, group string, ids []string) error {
	_, err := internal(s, ctx, func(r request) (*struct{}, error) {
		for _, id := range ids {
			v, err := get[instanceRecord](r, instances, id)
			if err != nil {
				return nil, err
			}
			v.Tags = slices.DeleteFunc(v.Tags, func(t Tag) bool { return t.Key == AutoScalingGroupTag })
			if group != "" {
				v.Tags = append(v.Tags, Tag{Key: AutoScalingGroupTag, Value: group})
			}
			if err := put(r, instances, id, v); err != nil {
				return nil, err
			}
		}
		return nil, nil
	})
	return err
}

type scalingChangeKey struct{}

func (s *Service) AutoScalingChange(ctx context.Context, action, id string) error {
	// API stop and termination protection do not apply to Auto Scaling.
	ctx = context.WithValue(ctx, scalingChangeKey{}, true)
	_, err := internal(s, ctx, func(r request) (*[]InstanceStateChange, error) {
		out, err := changeInstances(r, []string{id}, action)
		return &out, err
	})
	return err
}

// AutoScalingHealthy checks the runtime of a running EC2 instance.
func (s *Service) AutoScalingHealthy(ctx context.Context, id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runtimeHealthy(ctx, id)
}

func (s *Service) runtimeHealthy(ctx context.Context, id string) (bool, error) {
	g := s.guests[id]
	if g == nil {
		return s.options.Runtime == nil, nil
	}
	if runtime, ok := s.options.Runtime.(interface {
		IsRunning(context.Context, string) (bool, error)
	}); ok {
		return runtime.IsRunning(ctx, g.name)
	}
	return true, nil
}

// Receive executes a CloudWatch EC2 alarm action.
func (s *Service) Receive(ctx context.Context, target string, m awslocal.Message) error {
	a, err := awslocal.ParseARN(target)
	if err != nil {
		return err
	}
	source, err := awslocal.ParseARN(m.Source)
	if err != nil || source.Service != "cloudwatch" || source.Region != a.Region || a.Service != "automate" || a.Account != "ec2" {
		return fmt.Errorf("invalid EC2 alarm action %q", target)
	}
	var event struct{ InstanceId string }
	if err := json.Unmarshal(m.Body, &event); err != nil {
		return err
	}
	if event.InstanceId == "" || !strings.HasPrefix(event.InstanceId, "i-") {
		return fmt.Errorf("EC2 alarm actions require an InstanceId dimension")
	}
	action := a.Resource
	if !slices.Contains([]string{"stop", "terminate", "reboot", "recover"}, action) {
		return fmt.Errorf("unsupported EC2 alarm action %q", action)
	}
	ctx = protocol.WithCaller(ctx, protocol.Caller{Account: source.Account, Region: a.Region})
	_, err = internal(s, ctx, func(r request) (*[]InstanceStateChange, error) {
		if action == "recover" {
			v, err := get[instanceRecord](r, instances, event.InstanceId)
			if err != nil {
				return nil, err
			}
			action = "reboot"
			if v.State.Name == "stopped" {
				action = "start"
			}
		}
		out, err := changeInstances(r, []string{event.InstanceId}, action)
		return &out, err
	})
	return err
}
