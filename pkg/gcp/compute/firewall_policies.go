package compute

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

func (s *Service) networkFirewallPolicies() collection[*computepb.FirewallPolicy] {
	return collection[*computepb.FirewallPolicy]{s, "firewallPolicies", "compute#firewallPolicy", "firewall policy", func() *computepb.FirewallPolicy { return &computepb.FirewallPolicy{} }, s.prepareFirewallPolicyLocked}
}

func (s *Service) prepareFirewallPolicyLocked(project, scope string, policy *computepb.FirewallPolicy) error {
	def(&policy.ShortName, policy.GetName())
	if scope == "global" {
		def(&policy.PolicyType, "NETWORK")
	} else {
		def(&policy.PolicyType, "NETWORK_REGIONAL")
	}
	if err := validatePolicyRules(policy); err != nil {
		return err
	}
	associationNames := make(map[string]bool)
	for _, a := range policy.Associations {
		if a.GetName() == "" || associationNames[a.GetName()] {
			return status.Errorf(codes.InvalidArgument, "Invalid or duplicate firewall policy association %q.", a.GetName())
		}
		associationNames[a.GetName()] = true
		a.FirewallPolicyId = proto.String(policy.GetSelfLink())
		if strings.HasPrefix(a.GetAttachmentTarget(), "projects/") {
			a.AttachmentTarget = proto.String(canonical(project, a.GetAttachmentTarget()))
		}
		if err := requireScopedRef(a.GetAttachmentTarget(), "networks", "global", "attachmentTarget"); err != nil {
			return err
		}
	}
	return nil
}

func validatePolicyRules(policy *computepb.FirewallPolicy) error {
	priorities := make(map[int32]bool)
	for _, rule := range policy.Rules {
		if rule.GetPriority() < 0 || rule.Priority == nil || rule.GetPriority() > 2147483646 || priorities[rule.GetPriority()] {
			return status.Errorf(codes.InvalidArgument, "Invalid or duplicate firewall policy rule priority %d.", rule.GetPriority())
		}
		priorities[rule.GetPriority()] = true
		switch rule.GetAction() {
		case "allow", "deny", "goto_next", "apply_security_profile_group":
		default:
			return status.Errorf(codes.InvalidArgument, "Invalid firewall policy rule action %q.", rule.GetAction())
		}
		def(&rule.Direction, "INGRESS")
		if rule.GetDirection() != "INGRESS" && rule.GetDirection() != "EGRESS" {
			return status.Error(codes.InvalidArgument, "Invalid firewall policy rule direction.")
		}
		if rule.GetMatch() == nil {
			return status.Error(codes.InvalidArgument, "A firewall policy rule needs a match.")
		}
		if rule.Disabled == nil {
			rule.Disabled = proto.Bool(false)
		}
		if rule.EnableLogging == nil {
			rule.EnableLogging = proto.Bool(false)
		}
	}
	slices.SortStableFunc(policy.Rules, func(a, b *computepb.FirewallPolicyRule) int {
		return int(a.GetPriority()) - int(b.GetPriority())
	})
	return nil
}

func changePolicyRule(ctx context.Context, c collection[*computepb.FirewallPolicy], project, region, name, action string, priority int32, rule *computepb.FirewallPolicyRule) (*computepb.Operation, error) {
	return c.change(project, region, name, action, func(policy *computepb.FirewallPolicy) error {
		index := slices.IndexFunc(policy.Rules, func(existing *computepb.FirewallPolicyRule) bool {
			return existing.GetPriority() == priority
		})
		if action == "addRule" {
			if rule == nil {
				return status.Error(codes.InvalidArgument, "The request needs a firewall policy rule.")
			}
			if index >= 0 {
				return status.Errorf(codes.AlreadyExists, "A firewall policy rule with priority %d already exists.", priority)
			}
			policy.Rules = append(policy.Rules, proto.Clone(rule).(*computepb.FirewallPolicyRule))
			return nil
		}
		if index < 0 {
			return status.Errorf(codes.NotFound, "Firewall policy rule with priority %d was not found.", priority)
		}
		if action == "removeRule" {
			policy.Rules = slices.Delete(policy.Rules, index, index+1)
			return nil
		}
		if rule == nil {
			return status.Error(codes.InvalidArgument, "The request needs a firewall policy rule.")
		}
		dst := policy.Rules[index].ProtoReflect()
		mergePatch(dst, rule.ProtoReflect())
		clearPatchFields(dst, rest.PatchBody(ctx))
		return nil
	})
}

func getPolicyRule(c collection[*computepb.FirewallPolicy], project, region, name string, priority int32) (*computepb.FirewallPolicyRule, error) {
	policy, err := c.get(project, region, name)
	if err != nil {
		return nil, err
	}
	for _, rule := range policy.Rules {
		if rule.GetPriority() == priority {
			return rule, nil
		}
	}
	return nil, status.Errorf(codes.NotFound, "Firewall policy rule with priority %d was not found.", priority)
}

func removePolicyAssociation(c collection[*computepb.FirewallPolicy], project, region, name, association string) (*computepb.Operation, error) {
	return c.change(project, region, name, "removeAssociation", func(policy *computepb.FirewallPolicy) error {
		index := slices.IndexFunc(policy.Associations, func(item *computepb.FirewallPolicyAssociation) bool {
			return item.GetName() == association
		})
		if index < 0 {
			return status.Errorf(codes.NotFound, "Firewall policy association %q was not found.", association)
		}
		policy.Associations = slices.Delete(policy.Associations, index, index+1)
		return nil
	})
}

func addPolicyAssociation(c collection[*computepb.FirewallPolicy], project, region, name string, a *computepb.FirewallPolicyAssociation, replace bool) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	if a.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "A firewall policy association needs a name.")
	}
	s := c.s
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := c.database(project)
	if err != nil {
		return nil, err
	}
	scope := scopeOf(region)
	policy, err := loadResource(c, db, project, scope, name)
	if err != nil {
		return nil, err
	}
	target := canonical(project, a.GetAttachmentTarget())
	if slices.ContainsFunc(policy.Associations, func(item *computepb.FirewallPolicyAssociation) bool {
		return item.GetName() == a.GetName()
	}) {
		return nil, status.Errorf(codes.AlreadyExists, "Firewall policy association %q already exists.", a.GetName())
	}
	policy.Associations = append(policy.Associations, proto.Clone(a).(*computepb.FirewallPolicyAssociation))
	canonicalize(project, policy)
	if err := c.prepare(project, scope, policy); err != nil {
		return nil, err
	}
	if err := s.checkRefsLocked(project, policy); err != nil {
		return nil, err
	}
	policies, err := c.listLocked(db, scope)
	if err != nil {
		return nil, err
	}
	var changed []*computepb.FirewallPolicy
	for _, existing := range policies {
		index := slices.IndexFunc(existing.Associations, func(a *computepb.FirewallPolicyAssociation) bool {
			return a.GetAttachmentTarget() == target
		})
		if index < 0 {
			continue
		}
		if !replace {
			return nil, status.Errorf(codes.AlreadyExists, "The network already has a firewall policy association: %s.", existing.Associations[index].GetName())
		}
		if existing.GetName() == name {
			policy.Associations = slices.Delete(policy.Associations, index, index+1)
		} else {
			existing.Associations = slices.Delete(existing.Associations, index, index+1)
			changed = append(changed, existing)
		}
	}
	return runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
		for _, p := range append(changed, policy) {
			p.Fingerprint = proto.String(fingerprint(p))
			if err := c.save(tx, scope, p); err != nil {
				return nil, err
			}
		}
		return s.opLocked(tx, project, region, "addAssociation", policy.GetSelfLink(), policy.GetId())
	})
}

func getPolicyAssociation(c collection[*computepb.FirewallPolicy], project, region, name, association string) (*computepb.FirewallPolicyAssociation, error) {
	policy, err := c.get(project, region, name)
	if err != nil {
		return nil, err
	}
	for _, item := range policy.Associations {
		if item.GetName() == association {
			return item, nil
		}
	}
	return nil, status.Errorf(codes.NotFound, "Firewall policy association %q was not found.", association)
}

type effectiveFirewallPolicy struct {
	policy   *computepb.FirewallPolicy
	kind     string
	priority int32
}

func (p effectiveFirewallPolicy) associationPriority() *int32 {
	if p.kind == "HIERARCHY" {
		return nil
	}
	return proto.Int32(p.priority)
}

// orderEffectiveFirewalls assigns evaluation positions. The response keeps
// classic rules in a separate array, so their position is left as a gap.
func orderEffectiveFirewalls(hierarchical, global, regional []*computepb.FirewallPolicy, classicFirst bool) []effectiveFirewallPolicy {
	var out []effectiveFirewallPolicy
	priority := int32(0)
	add := func(policies []*computepb.FirewallPolicy, kind string) {
		for _, p := range policies {
			out = append(out, effectiveFirewallPolicy{p, kind, priority})
			priority++
		}
	}
	add(hierarchical, "HIERARCHY")
	if classicFirst {
		priority++
	}
	add(global, "NETWORK")
	add(regional, "NETWORK_REGIONAL")
	return out
}

func (s *Service) effectiveFirewalls(network, region string) ([]*computepb.Firewall, []effectiveFirewallPolicy, error) {
	r, ok := parseRef(network)
	if !ok || r.Collection != "networks" {
		return nil, nil, status.Error(codes.InvalidArgument, "Specify a network.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(r.Project)
	if err != nil {
		return nil, nil, err
	}
	n, found, err := s.networks.load(db, "global", r.Name)
	if err != nil {
		return nil, nil, err
	}
	if !found && r.Name != "default" {
		return nil, nil, notFound(r.Project, "global", "networks", r.Name)
	}
	rules, err := s.firewalls.listLocked(db, "global")
	if err != nil {
		return nil, nil, err
	}
	rules = slices.DeleteFunc(rules, func(f *computepb.Firewall) bool { return f.GetNetwork() != network })
	slices.SortStableFunc(rules, func(a, b *computepb.Firewall) int {
		if a.GetPriority() != b.GetPriority() {
			return int(a.GetPriority()) - int(b.GetPriority())
		}
		return len(b.Denied) - len(a.Denied)
	})
	policies, err := s.networkFirewallPolicies().listLocked(db, "")
	if err != nil {
		return nil, nil, err
	}
	var global, regional []*computepb.FirewallPolicy
	for _, policy := range policies {
		if !slices.ContainsFunc(policy.Associations, func(a *computepb.FirewallPolicyAssociation) bool {
			return a.GetAttachmentTarget() == network
		}) {
			continue
		}
		switch loc := resourceName(policy.GetRegion()); {
		case loc == "":
			global = append(global, policy)
		case loc == region:
			regional = append(regional, policy)
		}
	}
	inherited, err := s.inheritedFirewallsLocked(r.Project)
	if err != nil {
		return nil, nil, err
	}
	return rules, orderEffectiveFirewalls(inherited, global, regional, n.GetNetworkFirewallPolicyEnforcementOrder() != "BEFORE_CLASSIC_FIREWALL"), nil
}

func (x *networks) GetEffectiveFirewalls(_ context.Context, r *computepb.GetEffectiveFirewallsNetworkRequest) (*computepb.NetworksGetEffectiveFirewallsResponse, error) {
	rules, policies, err := x.s.effectiveFirewalls(selfLink(r.GetProject(), "global", "networks", r.GetNetwork()), "")
	if err != nil {
		return nil, err
	}
	out := &computepb.NetworksGetEffectiveFirewallsResponse{Firewalls: rules}
	for _, p := range policies {
		out.FirewallPolicys = append(out.FirewallPolicys, &computepb.NetworksGetEffectiveFirewallsResponseEffectiveFirewallPolicy{
			Name: p.policy.Name, ShortName: p.policy.ShortName, DisplayName: p.policy.DisplayName, Priority: p.associationPriority(), Type: proto.String(p.kind), Rules: p.policy.Rules, PacketMirroringRules: p.policy.PacketMirroringRules,
		})
	}
	return out, nil
}

func (x instances) GetEffectiveFirewalls(ctx context.Context, r *computepb.GetEffectiveFirewallsInstanceRequest) (*computepb.InstancesGetEffectiveFirewallsResponse, error) {
	vm, err := x.Get(ctx, &computepb.GetInstanceRequest{Project: r.GetProject(), Zone: r.GetZone(), Instance: r.GetInstance()})
	if err != nil {
		return nil, err
	}
	iface := r.GetNetworkInterface()
	if iface == "" {
		iface = "nic0"
	}
	for _, nic := range vm.NetworkInterfaces {
		if nic.GetName() != iface {
			continue
		}
		rules, policies, err := x.s.effectiveFirewalls(nic.GetNetwork(), zoneRegion(r.GetZone()))
		if err != nil {
			return nil, err
		}
		rules = slices.DeleteFunc(rules, func(rule *computepb.Firewall) bool {
			if len(rule.TargetTags) != 0 && !slices.ContainsFunc(rule.TargetTags, func(tag string) bool {
				return slices.Contains(vm.GetTags().GetItems(), tag)
			}) {
				return true
			}
			return len(rule.TargetServiceAccounts) != 0 && !slices.ContainsFunc(vm.ServiceAccounts, func(account *computepb.ServiceAccount) bool {
				return slices.Contains(rule.TargetServiceAccounts, account.GetEmail())
			})
		})
		out := &computepb.InstancesGetEffectiveFirewallsResponse{Firewalls: rules}
		for _, p := range policies {
			out.FirewallPolicys = append(out.FirewallPolicys, &computepb.InstancesGetEffectiveFirewallsResponseEffectiveFirewallPolicy{
				Name: p.policy.Name, ShortName: p.policy.ShortName, DisplayName: p.policy.DisplayName, Priority: p.associationPriority(), Type: proto.String(p.kind), Rules: p.policy.Rules, PacketMirroringRules: p.policy.PacketMirroringRules,
			})
		}
		return out, nil
	}
	return nil, status.Errorf(codes.NotFound, "Network interface %q was not found.", iface)
}

func (x *networkRegionNetworkFirewallPolicies) GetEffectiveFirewalls(_ context.Context, r *computepb.GetEffectiveFirewallsRegionNetworkFirewallPolicyRequest) (*computepb.RegionNetworkFirewallPoliciesGetEffectiveFirewallsResponse, error) {
	network := canonical(r.GetProject(), r.GetNetwork())
	if !strings.Contains(network, "/") {
		network = selfLink(r.GetProject(), "global", "networks", network)
	}
	rules, policies, err := x.resources.s.effectiveFirewalls(network, r.GetRegion())
	if err != nil {
		return nil, err
	}
	out := &computepb.RegionNetworkFirewallPoliciesGetEffectiveFirewallsResponse{Firewalls: rules}
	for _, p := range policies {
		out.FirewallPolicys = append(out.FirewallPolicys, &computepb.RegionNetworkFirewallPoliciesGetEffectiveFirewallsResponseEffectiveFirewallPolicy{
			Name: p.policy.Name, DisplayName: p.policy.DisplayName, Priority: p.associationPriority(), Type: proto.String(p.kind), Rules: p.policy.Rules, PacketMirroringRules: p.policy.PacketMirroringRules,
		})
	}
	return out, nil
}
