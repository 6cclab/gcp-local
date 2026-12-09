package compute

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/local"
)

const hierarchyFirewallStore = "hierarchical-firewall-policies"

type hierarchicalPolicies struct {
	computepb.UnimplementedFirewallPoliciesServer
	s *Service
}

func (s *Service) hierarchicalFirewallDB() (*sql.DB, error) {
	if s.hierarchicalFirewall != nil {
		return s.hierarchicalFirewall, nil
	}
	db, err := local.OpenDB(filepath.Join(s.stateDir, hierarchyFirewallStore))
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, migrationKey, migrations[:1]); err != nil {
		db.Close()
		return nil, err
	}
	s.hierarchicalFirewall = db
	return db, nil
}

func (s *Service) hierarchicalPolicies() collection[*computepb.FirewallPolicy] {
	return collection[*computepb.FirewallPolicy]{s, hierarchyFirewallStore, "compute#firewallPolicy", "firewall policy", func() *computepb.FirewallPolicy { return &computepb.FirewallPolicy{} }, func(_, _ string, p *computepb.FirewallPolicy) error {
		return validatePolicyRules(p)
	}}
}

func validPolicyParent(parent string) bool {
	kind, id, ok := strings.Cut(parent, "/")
	n, err := strconv.ParseUint(id, 10, 64)
	return ok && (kind == "organizations" || kind == "folders") && err == nil && n > 0
}

func (x *hierarchicalPolicies) checkParent(parent string) error {
	if !validPolicyParent(parent) {
		return status.Error(codes.InvalidArgument, "Specify an organization or folder as the firewall policy parent.")
	}
	if x.s.opts.HierarchyExists != nil && !x.s.opts.HierarchyExists(parent) {
		return status.Errorf(codes.NotFound, "The resource '%s' was not found", parent)
	}
	return nil
}

func (x *hierarchicalPolicies) Insert(_ context.Context, r *computepb.InsertFirewallPolicyRequest) (*computepb.Operation, error) {
	in := r.GetFirewallPolicyResource()
	parent := r.GetParentId()
	if parent == "" {
		parent = in.GetParent()
	}
	if err := x.checkParent(parent); err != nil {
		return nil, err
	}
	if in == nil || !namePattern.MatchString(in.GetShortName()) {
		return nil, status.Error(codes.InvalidArgument, "The firewall policy shortName is invalid.")
	}
	x.s.mu.Lock()
	defer x.s.mu.Unlock()
	db, err := x.s.hierarchicalFirewallDB()
	if err != nil {
		return nil, err
	}
	c := x.s.hierarchicalPolicies()
	existing, err := c.listLocked(db, "global")
	if err != nil {
		return nil, err
	}
	for _, p := range existing {
		if p.GetParent() == parent && p.GetShortName() == in.GetShortName() {
			return nil, status.Errorf(codes.AlreadyExists, "A firewall policy named %q already exists.", in.GetShortName())
		}
	}
	p := proto.Clone(in).(*computepb.FirewallPolicy)
	p.Id = proto.Uint64(x.s.newID())
	p.Name = proto.String(strconv.FormatUint(p.GetId(), 10))
	p.Kind = proto.String(c.kind)
	p.PolicyType = proto.String("HIERARCHY")
	p.Parent = proto.String(parent)
	p.SelfLink = proto.String(linkPrefix + "locations/global/firewallPolicies/" + p.GetName())
	p.SelfLinkWithId = p.SelfLink
	p.CreationTimestamp = proto.String(x.s.opts.Now().Format(timeFormat))
	p.Associations = nil
	if err := validatePolicyRules(p); err != nil {
		return nil, err
	}
	p.Fingerprint = proto.String(fingerprint(p))
	return runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
		if err := c.save(tx, "global", p); err != nil {
			return nil, err
		}
		return x.s.opLocked(tx, hierarchyFirewallStore, "", "insert", p.GetSelfLink(), p.GetId())
	})
}

func (x *hierarchicalPolicies) Get(_ context.Context, r *computepb.GetFirewallPolicyRequest) (*computepb.FirewallPolicy, error) {
	return x.s.hierarchicalPolicies().get(hierarchyFirewallStore, "", r.GetFirewallPolicy())
}

func (x *hierarchicalPolicies) List(_ context.Context, r *computepb.ListFirewallPoliciesRequest) (*computepb.FirewallPolicyList, error) {
	if err := x.checkParent(r.GetParentId()); err != nil {
		return nil, err
	}
	items, err := x.s.hierarchicalPolicies().list(hierarchyFirewallStore, "")
	items = slices.DeleteFunc(items, func(p *computepb.FirewallPolicy) bool { return p.GetParent() != r.GetParentId() })
	return &computepb.FirewallPolicyList{Kind: proto.String("compute#firewallPolicyList"), Items: items}, err
}

func (x *hierarchicalPolicies) Delete(_ context.Context, r *computepb.DeleteFirewallPolicyRequest) (*computepb.Operation, error) {
	return x.s.hierarchicalPolicies().delete(hierarchyFirewallStore, "", r.GetFirewallPolicy())
}

func (x *hierarchicalPolicies) Patch(_ context.Context, r *computepb.PatchFirewallPolicyRequest) (*computepb.Operation, error) {
	return x.s.hierarchicalPolicies().change(hierarchyFirewallStore, "", r.GetFirewallPolicy(), "patch", func(p *computepb.FirewallPolicy) error {
		in := r.GetFirewallPolicyResource()
		if in == nil {
			return status.Error(codes.InvalidArgument, "The request needs a firewall policy.")
		}
		if in.Description != nil {
			p.Description = in.Description
		}
		return nil
	})
}

func (x *hierarchicalPolicies) Move(_ context.Context, r *computepb.MoveFirewallPolicyRequest) (*computepb.Operation, error) {
	if err := x.checkParent(r.GetParentId()); err != nil {
		return nil, err
	}
	return x.s.hierarchicalPolicies().change(hierarchyFirewallStore, "", r.GetFirewallPolicy(), "move", func(p *computepb.FirewallPolicy) error {
		p.Parent = proto.String(r.GetParentId())
		return nil
	})
}

func (x *hierarchicalPolicies) AddAssociation(_ context.Context, r *computepb.AddAssociationFirewallPolicyRequest) (*computepb.Operation, error) {
	a := r.GetFirewallPolicyAssociationResource()
	if a.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "A firewall policy association needs a name.")
	}
	if err := x.checkParent(a.GetAttachmentTarget()); err != nil {
		return nil, err
	}
	c := x.s.hierarchicalPolicies()
	return c.change(hierarchyFirewallStore, "", r.GetFirewallPolicy(), "addAssociation", func(p *computepb.FirewallPolicy) error {
		db, err := x.s.hierarchicalFirewallDB()
		if err != nil {
			return err
		}
		items, err := c.listLocked(db, "global")
		if err != nil {
			return err
		}
		for _, policy := range items {
			for _, existing := range policy.Associations {
				if existing.GetAttachmentTarget() == a.GetAttachmentTarget() || (p.GetName() == policy.GetName() && existing.GetName() == a.GetName()) {
					return status.Error(codes.AlreadyExists, "The target already has a firewall policy association or the association name is in use.")
				}
			}
		}
		association := proto.Clone(a).(*computepb.FirewallPolicyAssociation)
		association.FirewallPolicyId = p.Name
		association.ShortName = p.ShortName
		p.Associations = append(p.Associations, association)
		return nil
	})
}

func (x *hierarchicalPolicies) GetAssociation(_ context.Context, r *computepb.GetAssociationFirewallPolicyRequest) (*computepb.FirewallPolicyAssociation, error) {
	return getPolicyAssociation(x.s.hierarchicalPolicies(), hierarchyFirewallStore, "", r.GetFirewallPolicy(), r.GetName())
}

func (x *hierarchicalPolicies) RemoveAssociation(_ context.Context, r *computepb.RemoveAssociationFirewallPolicyRequest) (*computepb.Operation, error) {
	return removePolicyAssociation(x.s.hierarchicalPolicies(), hierarchyFirewallStore, "", r.GetFirewallPolicy(), r.GetName())
}

func (x *hierarchicalPolicies) ListAssociations(_ context.Context, r *computepb.ListAssociationsFirewallPolicyRequest) (*computepb.FirewallPoliciesListAssociationsResponse, error) {
	items, err := x.s.hierarchicalPolicies().list(hierarchyFirewallStore, "")
	if err != nil {
		return nil, err
	}
	targets := []string{r.GetTargetResource()}
	if r.GetIncludeInheritedPolicies() && x.s.opts.FirewallAncestors != nil {
		targets = append(targets, x.s.opts.FirewallAncestors(r.GetTargetResource())...)
	}
	out := &computepb.FirewallPoliciesListAssociationsResponse{}
	for _, p := range items {
		for _, a := range p.Associations {
			if slices.Contains(targets, a.GetAttachmentTarget()) {
				out.Associations = append(out.Associations, a)
			}
		}
	}
	return out, nil
}

type firewallOrganizationOperations struct {
	computepb.UnimplementedGlobalOrganizationOperationsServer
	s *Service
}

func (x *firewallOrganizationOperations) Get(_ context.Context, r *computepb.GetGlobalOrganizationOperationRequest) (*computepb.Operation, error) {
	x.s.mu.Lock()
	defer x.s.mu.Unlock()
	db, err := x.s.hierarchicalFirewallDB()
	if err != nil {
		return nil, err
	}
	return readOperation(db, r.GetParentId(), "global", r.GetOperation())
}

func (s *Service) inheritedFirewallsLocked(project string) ([]*computepb.FirewallPolicy, error) {
	if s.opts.FirewallAncestors == nil {
		return nil, nil
	}
	parents := slices.Clone(s.opts.FirewallAncestors("projects/" + project))
	if len(parents) == 0 {
		return nil, nil
	}
	db, err := s.hierarchicalFirewallDB()
	if err != nil {
		return nil, err
	}
	items, err := s.hierarchicalPolicies().listLocked(db, "global")
	if err != nil {
		return nil, err
	}
	slices.Reverse(parents)
	var policies []*computepb.FirewallPolicy
	for _, parent := range parents {
		for _, policy := range items {
			if slices.ContainsFunc(policy.Associations, func(a *computepb.FirewallPolicyAssociation) bool { return a.GetAttachmentTarget() == parent }) {
				policies = append(policies, policy)
			}
		}
	}
	return policies, nil
}
