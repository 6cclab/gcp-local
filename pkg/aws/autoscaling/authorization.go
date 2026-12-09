package autoscaling

import (
	"context"
	"slices"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

// AuthorizationResources resolves persisted ARNs for IAM checks on existing groups.
func (s *Service) AuthorizationResources(ctx context.Context, fields map[string]any) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.request(ctx, nil)
	if err != nil {
		return nil
	}
	names := inputStrings(fields["AutoScalingGroupName"], fields["AutoScalingGroupNames"])
	policyName, _ := fields["PolicyName"].(string)
	if arn, err := awslocal.ParseARN(policyName); err == nil &&
		arn.Service == "autoscaling" && arn.Account == r.Account && arn.Region == r.Region {
		if name, _, ok := parsePolicyResource(arn.Resource); ok {
			names = append(names, name)
		}
	}
	ids := inputStrings(fields["InstanceId"], fields["InstanceIds"])
	if tags, ok := fields["Tags"].([]any); ok {
		for _, value := range tags {
			if tag, ok := value.(map[string]any); ok {
				names = append(names, inputStrings(tag["ResourceId"])...)
			}
		}
	}
	var out []string
	if len(names) != 0 || len(ids) != 0 {
		groups, err := list[group](r, "group")
		if err != nil {
			return nil
		}
		for _, g := range groups {
			if slices.Contains(names, g.AutoScalingGroupName) || slices.ContainsFunc(ids, func(id string) bool { return g.Members[id] != nil }) {
				out = append(out, g.AutoScalingGroupARN)
			}
		}
	}
	for _, name := range inputStrings(fields["LaunchConfigurationName"], fields["LaunchConfigurationNames"]) {
		if cfg, err := load[LaunchConfiguration](r, "launch-configuration", name); err == nil && cfg != nil {
			out = append(out, cfg.LaunchConfigurationARN)
		}
	}
	return out
}

func inputStrings(fields ...any) []string {
	var out []string
	for _, field := range fields {
		switch field := field.(type) {
		case string:
			if field != "" {
				out = append(out, field)
			}
		case []any:
			out = append(out, inputStrings(field...)...)
		}
	}
	return out
}
