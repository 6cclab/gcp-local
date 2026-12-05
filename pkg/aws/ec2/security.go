package ec2

import (
	"fmt"
	"net/netip"
	"slices"
)

var rules = resource{"security-group-rule", "InvalidSecurityGroupRuleId.NotFound"}

func newGroup(r request, vpc, name, description string, tags []Tag) SecurityGroup {
	g := SecurityGroup{GroupId: id("sg"), GroupName: name, Description: description, VpcId: vpc, OwnerId: r.account, Tags: tags}
	g.SecurityGroupArn = arn(r, "security-group", g.GroupId)
	g.IpPermissionsEgress = []IpPermission{{IpProtocol: "-1", IpRanges: []IpRange{{CidrIp: "0.0.0.0/0"}}}}
	return g
}

func saveGroup(r request, g SecurityGroup) error {
	for _, pair := range []struct {
		egress      bool
		permissions []IpPermission
	}{{false, g.IpPermissions}, {true, g.IpPermissionsEgress}} {
		for _, rule := range permissionRules(r, g.GroupId, pair.egress, pair.permissions, nil) {
			if err := put(r, rules, rule.SecurityGroupRuleId, rule); err != nil {
				return err
			}
		}
	}
	g.IpPermissions = nil
	g.IpPermissionsEgress = nil
	return put(r, groups, g.GroupId, g)
}

func permissionRules(r request, group string, egress bool, permissions []IpPermission, tags []Tag) []SecurityGroupRule {
	var out []SecurityGroupRule
	for _, p := range permissions {
		base := SecurityGroupRule{GroupId: group, GroupOwnerId: r.account, IsEgress: ptr(egress), IpProtocol: p.IpProtocol, FromPort: p.FromPort, ToPort: p.ToPort, Tags: tags}
		if p.IpProtocol == "-1" {
			base.FromPort, base.ToPort = ptr(-1), ptr(-1)
		}
		add := func(rule SecurityGroupRule) {
			rule.SecurityGroupRuleId = id("sgr")
			rule.SecurityGroupRuleArn = arn(r, "security-group-rule", rule.SecurityGroupRuleId)
			out = append(out, rule)
		}
		for _, ip := range p.IpRanges {
			rule := base
			rule.CidrIpv4, rule.Description = canonicalCIDR(ip.CidrIp), ip.Description
			add(rule)
		}
		for _, ip := range p.Ipv6Ranges {
			rule := base
			rule.CidrIpv6, rule.Description = canonicalCIDR(ip.CidrIpv6), ip.Description
			add(rule)
		}
		for _, p := range p.PrefixListIds {
			rule := base
			rule.PrefixListId, rule.Description = p.PrefixListId, p.Description
			add(rule)
		}
		for _, g := range p.UserIdGroupPairs {
			rule := base
			rule.ReferencedGroupInfo = &ReferencedSecurityGroup{GroupId: g.GroupId, UserId: fallback(g.UserId, r.account), VpcId: g.VpcId, VpcPeeringConnectionId: g.VpcPeeringConnectionId}
			rule.Description = g.Description
			add(rule)
		}
	}
	return out
}

func canonicalCIDR(s string) string {
	if p, err := netip.ParsePrefix(s); err == nil {
		return p.Masked().String()
	}
	return s
}

func refID(rule SecurityGroupRule) string {
	if rule.ReferencedGroupInfo != nil {
		return rule.ReferencedGroupInfo.GroupId
	}
	return ""
}
func sameRule(a, b SecurityGroupRule) bool {
	return a.GroupId == b.GroupId && val(a.IsEgress) == val(b.IsEgress) && a.IpProtocol == b.IpProtocol && val(a.FromPort) == val(b.FromPort) && val(a.ToPort) == val(b.ToPort) && a.CidrIpv4 == b.CidrIpv4 && a.CidrIpv6 == b.CidrIpv6 && a.PrefixListId == b.PrefixListId && refID(a) == refID(b)
}

func groupPermissions(g *SecurityGroup, all []entry[SecurityGroupRule]) {
	for _, item := range all {
		rule := item.data
		if rule.GroupId != g.GroupId {
			continue
		}
		ps := &g.IpPermissions
		if val(rule.IsEgress) {
			ps = &g.IpPermissionsEgress
		}
		i := slices.IndexFunc(*ps, func(p IpPermission) bool {
			return p.IpProtocol == rule.IpProtocol && val(p.FromPort) == val(rule.FromPort) && val(p.ToPort) == val(rule.ToPort) || p.IpProtocol == "-1" && rule.IpProtocol == "-1"
		})
		if i < 0 {
			p := IpPermission{IpProtocol: rule.IpProtocol, FromPort: rule.FromPort, ToPort: rule.ToPort}
			if p.IpProtocol == "-1" {
				p.FromPort, p.ToPort = nil, nil
			}
			*ps = append(*ps, p)
			i = len(*ps) - 1
		}
		p := &(*ps)[i]
		switch {
		case rule.CidrIpv4 != "":
			p.IpRanges = append(p.IpRanges, IpRange{CidrIp: rule.CidrIpv4, Description: rule.Description})
		case rule.CidrIpv6 != "":
			p.Ipv6Ranges = append(p.Ipv6Ranges, Ipv6Range{CidrIpv6: rule.CidrIpv6, Description: rule.Description})
		case rule.PrefixListId != "":
			p.PrefixListIds = append(p.PrefixListIds, PrefixListId{PrefixListId: rule.PrefixListId, Description: rule.Description})
		case rule.ReferencedGroupInfo != nil:
			ref := rule.ReferencedGroupInfo
			p.UserIdGroupPairs = append(p.UserIdGroupPairs, UserIdGroupPair{GroupId: ref.GroupId, UserId: ref.UserId, VpcId: ref.VpcId, VpcPeeringConnectionId: ref.VpcPeeringConnectionId, Description: rule.Description})
		}
	}
}

type ruleChange struct {
	GroupId, GroupName, CidrIp, IpProtocol string
	FromPort, ToPort                       *int
	IpPermissions                          []IpPermission
	TagSpecifications                      []TagSpecification
	SecurityGroupRuleIds                   []string
}

func changeRules(r request, input any, egress bool, action string) ([]SecurityGroupRule, error) {
	in, err := project[ruleChange](input)
	if err != nil {
		return nil, err
	}
	if in.GroupId == "" {
		vpc, err := findDefaultVPC(r)
		if err != nil {
			return nil, err
		}
		gs, err := groupIdentifiers(r, vpc.VpcId, nil, []string{in.GroupName})
		if err != nil {
			return nil, err
		}
		in.GroupId = gs[0].GroupId
	}
	if _, err := get[SecurityGroup](r, groups, in.GroupId); err != nil {
		return nil, err
	}
	if in.CidrIp != "" {
		in.IpPermissions = append(in.IpPermissions, IpPermission{IpProtocol: in.IpProtocol, FromPort: in.FromPort, ToPort: in.ToPort, IpRanges: []IpRange{{CidrIp: in.CidrIp}}})
	}
	wanted := permissionRules(r, in.GroupId, egress, in.IpPermissions, tagged(in.TagSpecifications, "security-group-rule"))
	existing, err := records[SecurityGroupRule](r, rules)
	if err != nil {
		return nil, err
	}
	if action == "add" {
		if len(wanted) == 0 {
			return nil, invalid("At least one security group rule is required.")
		}
		for _, rule := range wanted {
			if rule.IpProtocol == "" {
				return nil, invalid("IP protocol is required.")
			}
			for _, cidr := range []string{rule.CidrIpv4, rule.CidrIpv6} {
				if cidr != "" {
					if _, err := netip.ParsePrefix(cidr); err != nil {
						return nil, invalid("Invalid CIDR: %s", cidr)
					}
				}
			}
			if slices.ContainsFunc(existing, func(x entry[SecurityGroupRule]) bool { return sameRule(x.data, rule) }) {
				return nil, fault("InvalidPermission.Duplicate", "The specified rule already exists.")
			}
			if err := put(r, rules, rule.SecurityGroupRuleId, rule); err != nil {
				return nil, err
			}
			existing = append(existing, entry[SecurityGroupRule]{rule.SecurityGroupRuleId, rule})
		}
		return wanted, nil
	}
	for _, item := range existing {
		rule := item.data
		if rule.GroupId != in.GroupId || val(rule.IsEgress) != egress {
			continue
		}
		index := slices.IndexFunc(wanted, func(x SecurityGroupRule) bool { return sameRule(rule, x) })
		if index < 0 && !slices.Contains(in.SecurityGroupRuleIds, item.id) {
			continue
		}
		if action == "delete" {
			err = erase(r, rules, item.id)
		} else if index >= 0 {
			rule.Description = wanted[index].Description
			err = put(r, rules, item.id, rule)
		}
		if err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func (s *Service) registerSecurity() {
	register(s, "CreateSecurityGroup", func(r request, in *CreateSecurityGroupRequest) (*CreateSecurityGroupResult, error) {
		if in.GroupName == "" || in.Description == "" {
			return nil, invalid("GroupName and GroupDescription are required.")
		}
		if in.VpcId == "" {
			v, err := findDefaultVPC(r)
			if err != nil {
				return nil, err
			}
			in.VpcId = v.VpcId
		}
		if _, err := get[vpcRecord](r, vpcs, in.VpcId); err != nil {
			return nil, err
		}
		items, err := records[SecurityGroup](r, groups)
		if err != nil {
			return nil, err
		}
		for _, x := range items {
			if x.data.VpcId == in.VpcId && x.data.GroupName == in.GroupName {
				return nil, fault("InvalidGroup.Duplicate", "The security group '%s' already exists.", in.GroupName)
			}
		}
		g := newGroup(r, in.VpcId, in.GroupName, in.Description, tagged(in.TagSpecifications, "security-group"))
		return &CreateSecurityGroupResult{GroupId: g.GroupId, SecurityGroupArn: g.SecurityGroupArn, Tags: g.Tags}, saveGroup(r, g)
	})
	register(s, "DescribeSecurityGroups", func(r request, in *DescribeSecurityGroupsRequest) (*DescribeSecurityGroupsResult, error) {
		items, err := selectRecords(r, groups, in.GroupIds, func(g SecurityGroup) bool {
			return (len(in.GroupNames) == 0 || slices.Contains(in.GroupNames, g.GroupName)) && matches(in.Filters, g.Tags, fields{"group-id": {g.GroupId}, "group-name": {g.GroupName}, "vpc-id": {g.VpcId}, "owner-id": {g.OwnerId}, "description": {g.Description}})
		})
		if err != nil {
			return nil, err
		}
		all, err := records[SecurityGroupRule](r, rules)
		if err != nil {
			return nil, err
		}
		for i := range items {
			groupPermissions(&items[i], all)
		}
		return &DescribeSecurityGroupsResult{SecurityGroups: items}, nil
	})
	register(s, "DeleteSecurityGroup", func(r request, in *DeleteSecurityGroupRequest) (*DeleteSecurityGroupResult, error) {
		if in.GroupId == "" {
			v, err := findDefaultVPC(r)
			if err != nil {
				return nil, err
			}
			gs, err := groupIdentifiers(r, v.VpcId, nil, []string{in.GroupName})
			if err != nil {
				return nil, err
			}
			in.GroupId = gs[0].GroupId
		}
		g, err := get[SecurityGroup](r, groups, in.GroupId)
		if err != nil {
			return nil, err
		}
		if g.GroupName == "default" {
			return nil, fault("CannotDelete", "The default security group cannot be deleted.")
		}
		nics, err := records[NetworkInterface](r, interfaces)
		if err != nil {
			return nil, err
		}
		for _, nic := range nics {
			if slices.ContainsFunc(nic.data.Groups, func(x GroupIdentifier) bool { return x.GroupId == g.GroupId }) {
				return nil, dependency("Resource '%s' has a dependent object.", g.GroupId)
			}
		}
		all, err := records[SecurityGroupRule](r, rules)
		if err != nil {
			return nil, err
		}
		for _, x := range all {
			if x.data.GroupId == g.GroupId {
				if err := erase(r, rules, x.id); err != nil {
					return nil, err
				}
			} else if refID(x.data) == g.GroupId {
				return nil, dependency("Resource '%s' has a dependent object.", g.GroupId)
			}
		}
		return &DeleteSecurityGroupResult{Return: ptr(true), GroupId: g.GroupId}, erase(r, groups, g.GroupId)
	})
	register(s, "AuthorizeSecurityGroupIngress", func(r request, in *AuthorizeSecurityGroupIngressRequest) (*AuthorizeSecurityGroupIngressResult, error) {
		items, err := changeRules(r, in, false, "add")
		return &AuthorizeSecurityGroupIngressResult{Return: ptr(true), SecurityGroupRules: items}, err
	})
	register(s, "AuthorizeSecurityGroupEgress", func(r request, in *AuthorizeSecurityGroupEgressRequest) (*AuthorizeSecurityGroupEgressResult, error) {
		items, err := changeRules(r, in, true, "add")
		return &AuthorizeSecurityGroupEgressResult{Return: ptr(true), SecurityGroupRules: items}, err
	})
	register(s, "RevokeSecurityGroupIngress", func(r request, in *RevokeSecurityGroupIngressRequest) (*RevokeSecurityGroupIngressResult, error) {
		_, err := changeRules(r, in, false, "delete")
		return &RevokeSecurityGroupIngressResult{Return: ptr(true)}, err
	})
	register(s, "RevokeSecurityGroupEgress", func(r request, in *RevokeSecurityGroupEgressRequest) (*RevokeSecurityGroupEgressResult, error) {
		_, err := changeRules(r, in, true, "delete")
		return &RevokeSecurityGroupEgressResult{Return: ptr(true)}, err
	})
	register(s, "UpdateSecurityGroupRuleDescriptionsIngress", func(r request, in *UpdateSecurityGroupRuleDescriptionsIngressRequest) (*UpdateSecurityGroupRuleDescriptionsIngressResult, error) {
		_, err := changeRules(r, in, false, "describe")
		return &UpdateSecurityGroupRuleDescriptionsIngressResult{Return: ptr(true)}, err
	})
	register(s, "UpdateSecurityGroupRuleDescriptionsEgress", func(r request, in *UpdateSecurityGroupRuleDescriptionsEgressRequest) (*UpdateSecurityGroupRuleDescriptionsEgressResult, error) {
		_, err := changeRules(r, in, true, "describe")
		return &UpdateSecurityGroupRuleDescriptionsEgressResult{Return: ptr(true)}, err
	})
	register(s, "DescribeSecurityGroupRules", func(r request, in *DescribeSecurityGroupRulesRequest) (*DescribeSecurityGroupRulesResult, error) {
		items, err := selectRecords(r, rules, in.SecurityGroupRuleIds, func(x SecurityGroupRule) bool {
			return matches(in.Filters, x.Tags, fields{
				"security-group-rule-id": {x.SecurityGroupRuleId}, "group-id": {x.GroupId}, "is-egress": {fmt.Sprint(val(x.IsEgress))},
			})
		})
		return &DescribeSecurityGroupRulesResult{SecurityGroupRules: items}, err
	})
	register(s, "ModifySecurityGroupRules", func(r request, in *ModifySecurityGroupRulesRequest) (*ModifySecurityGroupRulesResult, error) {
		for _, u := range in.SecurityGroupRules {
			x, err := get[SecurityGroupRule](r, rules, u.SecurityGroupRuleId)
			if err != nil {
				return nil, err
			}
			if x.GroupId != in.GroupId || u.SecurityGroupRule == nil {
				return nil, invalid("Invalid security group rule update.")
			}
			p := u.SecurityGroupRule
			x.IpProtocol, x.FromPort, x.ToPort, x.Description = p.IpProtocol, p.FromPort, p.ToPort, p.Description
			x.CidrIpv4, x.CidrIpv6, x.PrefixListId = canonicalCIDR(p.CidrIpv4), canonicalCIDR(p.CidrIpv6), p.PrefixListId
			x.ReferencedGroupInfo = nil
			if p.ReferencedGroupId != "" {
				x.ReferencedGroupInfo = &ReferencedSecurityGroup{GroupId: p.ReferencedGroupId, UserId: r.account}
			}
			if err := put(r, rules, u.SecurityGroupRuleId, x); err != nil {
				return nil, err
			}
		}
		return &ModifySecurityGroupRulesResult{Return: ptr(true)}, nil
	})
}
