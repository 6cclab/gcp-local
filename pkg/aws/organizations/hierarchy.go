package organizations

import (
	"context"
	"fmt"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func (st *state) arn(kind, id string) string {
	return "arn:aws:organizations::" + st.Organization.MasterAccountId + ":" + kind + "/" + st.Organization.Id + "/" + id
}

func (st *state) next() uint64 {
	st.Sequence++
	return st.Sequence
}

func (st *state) target(id string) (entity, bool) {
	if id != "" && id == st.Root.Id {
		return st.Root, true
	}
	if a := st.Accounts[id]; a != nil {
		return a.entity, true
	}
	ou, ok := st.Units[id]
	return ou, ok
}

func (st *state) isParent(id string) bool {
	_, ok := st.Units[id]
	return st.Root.Id != "" && id == st.Root.Id || ok
}

func (st *state) addTarget(id string, tags []Tag) {
	st.Attachments[id] = map[string]bool{}
	for kind, policyID := range defaults {
		if st.Enabled[kind] {
			st.Attachments[id][policyID] = true
		}
	}
	st.Tags[id] = tagMap(tags)
}

func (st *state) removeTarget(id string) {
	delete(st.Parents, id)
	delete(st.Attachments, id)
	delete(st.Tags, id)
	delete(st.Delegates, id)
}

func (s *Service) registerHierarchy() {
	s.operation("CreateOrganization", public, true, func(ctx context.Context, st *state, in *input) (object, error) {
		if st.Organization != nil {
			return nil, failure("AlreadyInOrganizationException", "The account is already a member of an organization.")
		}
		feature := in.FeatureSet
		if feature == "" {
			feature = "ALL"
		}
		if feature != "ALL" && feature != "CONSOLIDATED_BILLING" {
			return nil, invalid()
		}
		seq := st.next()
		id := fmt.Sprintf("o-%010x", seq)
		caller := protocol.CallerFrom(ctx).Account
		*st = state{
			Sequence: seq,
			Organization: &organization{Id: id, FeatureSet: feature, MasterAccountId: caller,
				MasterAccountEmail: caller + "@aws-local.invalid", AvailablePolicyTypes: []policyType{}},
			Accounts: map[string]*account{}, Units: map[string]entity{}, Parents: map[string]string{},
			Policies: map[string]*orgPolicy{}, Attachments: map[string]map[string]bool{},
			Enabled: map[string]bool{}, Tags: map[string]map[string]string{},
			Requests: map[string]*accountRequest{}, RequestRoles: map[string]string{}, Handshakes: map[string]*handshake{},
			Services: map[string]float64{}, Delegates: map[string]map[string]float64{},
		}
		st.Organization.Arn = "arn:aws:organizations::" + caller + ":organization/" + id
		st.Organization.MasterAccountArn = st.arn("account", caller)
		rootID := fmt.Sprintf("r-%04x", seq)
		st.Root = entity{rootID, st.arn("root", rootID), "Root"}
		st.installDefaults()
		if feature == "ALL" {
			st.Enabled[scp] = true
			st.Organization.AvailablePolicyTypes = []policyType{{scp, "ENABLED"}}
		}
		st.addTarget(rootID, nil)
		st.addAccount(caller, "Management", st.Organization.MasterAccountEmail, "CREATED", epoch(s.now()), nil)
		return object{"Organization": st.Organization}, nil
	})
	s.operation("DescribeOrganization", member, false, func(_ context.Context, st *state, _ *input) (object, error) {
		return object{"Organization": st.Organization}, nil
	})
	s.operation("DeleteOrganization", manager, true, func(_ context.Context, st *state, _ *input) (object, error) {
		if len(st.Accounts) > 1 {
			return nil, failure("OrganizationNotEmptyException", "The organization still contains member accounts.")
		}
		for _, request := range st.Requests {
			if request.State == "IN_PROGRESS" {
				return nil, failure("OrganizationNotEmptyException", "Account creation is in progress.")
			}
		}
		*st = state{Sequence: st.Sequence}
		return object{}, nil
	})
	s.operation("ListRoots", member, false, func(_ context.Context, st *state, in *input) (object, error) {
		types := []policyType{}
		for _, kind := range keys(st.Enabled) {
			if st.Enabled[kind] {
				types = append(types, policyType{kind, "ENABLED"})
			}
		}
		return page(in, "Roots", []object{{"Id": st.Root.Id, "Arn": st.Root.Arn, "Name": st.Root.Name, "PolicyTypes": types}})
	})
	s.operation("CreateOrganizationalUnit", manager, true, func(_ context.Context, st *state, in *input) (object, error) {
		if !st.isParent(in.ParentId) {
			return nil, missing("Parent")
		}
		if len(in.Name) == 0 || len(in.Name) > 128 {
			return nil, invalid()
		}
		if st.duplicateUnit(in.ParentId, in.Name, "") {
			return nil, failure("DuplicateOrganizationalUnitException", "An organizational unit with that name already exists under the parent.")
		}
		id := fmt.Sprintf("ou-%s-%08x", st.Root.Id[2:], st.next())
		ou := entity{id, st.arn("ou", id), in.Name}
		st.Units[id], st.Parents[id] = ou, in.ParentId
		st.addTarget(id, in.Tags)
		return object{"OrganizationalUnit": ou}, nil
	})
	for _, name := range []string{"DescribeOrganizationalUnit", "UpdateOrganizationalUnit", "DeleteOrganizationalUnit"} {
		scope := manager
		if name == "DescribeOrganizationalUnit" {
			scope = member
		}
		s.operation(name, scope, scope == manager, func(_ context.Context, st *state, in *input) (object, error) {
			id := in.OrganizationalUnitId
			ou, ok := st.Units[id]
			if !ok {
				return nil, missing("OrganizationalUnit")
			}
			switch name {
			case "UpdateOrganizationalUnit":
				if len(in.Name) == 0 || len(in.Name) > 128 {
					return nil, invalid()
				}
				if st.duplicateUnit(st.Parents[id], in.Name, id) {
					return nil, failure("DuplicateOrganizationalUnitException", "An organizational unit with that name already exists under the parent.")
				}
				ou.Name = in.Name
				st.Units[id] = ou
			case "DeleteOrganizationalUnit":
				for _, parent := range st.Parents {
					if parent == id {
						return nil, failure("OrganizationalUnitNotEmptyException", "The organizational unit contains accounts or organizational units.")
					}
				}
				delete(st.Units, id)
				st.removeTarget(id)
				return object{}, nil
			}
			return object{"OrganizationalUnit": ou}, nil
		})
	}
	s.operation("ListOrganizationalUnitsForParent", member, false, func(_ context.Context, st *state, in *input) (object, error) {
		if !st.isParent(in.ParentId) {
			return nil, missing("Parent")
		}
		items := []entity{}
		for _, id := range keys(st.Units) {
			if st.Parents[id] == in.ParentId {
				items = append(items, st.Units[id])
			}
		}
		return page(in, "OrganizationalUnits", items)
	})
	s.operation("ListChildren", member, false, func(_ context.Context, st *state, in *input) (object, error) {
		if !st.isParent(in.ParentId) {
			return nil, missing("Parent")
		}
		if in.ChildType != "ACCOUNT" && in.ChildType != "ORGANIZATIONAL_UNIT" {
			return nil, invalid()
		}
		children := []object{}
		for _, id := range keys(st.Parents) {
			if st.Parents[id] == in.ParentId && (st.Accounts[id] != nil) == (in.ChildType == "ACCOUNT") {
				children = append(children, object{"Id": id, "Type": in.ChildType})
			}
		}
		return page(in, "Children", children)
	})
	s.operation("ListParents", member, false, func(_ context.Context, st *state, in *input) (object, error) {
		id := st.Parents[in.ChildId]
		if id == "" {
			return nil, missing("Child")
		}
		kind := "ORGANIZATIONAL_UNIT"
		if id == st.Root.Id {
			kind = "ROOT"
		}
		return page(in, "Parents", []object{{"Id": id, "Type": kind}})
	})
}

func (st *state) duplicateUnit(parent, name, except string) bool {
	for id, ou := range st.Units {
		if id != except && ou.Name == name && st.Parents[id] == parent {
			return true
		}
	}
	return false
}
