package cloudformation

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/cloudformation/providers"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// Service-managed stack sets deploy to the accounts of AWS Organizations
// units. aws-local reads the organization from its Organizations service:
// a unit's accounts are the ones under it now, at any depth, and
// auto-deployment follows them as they move.

// stackSetsPrincipal is the service principal an account is delegated
// administrator of, to manage service-managed stack sets.
const stackSetsPrincipal = "member.org.stacksets.cloudformation.amazonaws.com"

// targetGroup is what one CreateStackInstances call asked for through
// organizational units. Auto-deployment applies it again to the accounts the
// units hold later.
type targetGroup struct {
	OrganizationalUnitIds []string
	AccountFilterType     string   `json:",omitempty"`
	Accounts              []string `json:",omitempty"`
	Regions               []string
}

// targetPlan carries what resolving organizational units found, besides the
// instances to run: the unit each account came through, and the group to
// remember.
type targetPlan struct {
	units map[string]string
	group *targetGroup
}

// filterAccounts applies AccountFilterType to the accounts of the
// organizational units (members) and the accounts the caller listed. The
// result is sorted and has no duplicates.
func filterAccounts(members []string, filter string, listed []string) ([]string, error) {
	var out []string
	switch filter {
	case "", "NONE":
		if len(listed) > 0 {
			return nil, invalid("Accounts and AccountsUrl need an AccountFilterType of INTERSECTION, DIFFERENCE or UNION")
		}
		out = members
	case "INTERSECTION":
		out = slices.DeleteFunc(slices.Clone(members), func(a string) bool { return !slices.Contains(listed, a) })
	case "DIFFERENCE":
		out = slices.DeleteFunc(slices.Clone(members), func(a string) bool { return slices.Contains(listed, a) })
	case "UNION":
		out = append(slices.Clone(members), listed...)
	default:
		return nil, invalid("AccountFilterType must be NONE, INTERSECTION, DIFFERENCE or UNION")
	}
	if len(out) == 0 {
		return nil, nil
	}
	out = slices.Clone(out)
	slices.Sort(out)
	return slices.Compact(out), nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func (s *Service) organizations(ctx context.Context, operation string, in providers.Object) (providers.Object, error) {
	out, err := s.client.Call(ctx, "organizations", operation, in)
	if err != nil {
		return nil, invalid("%s", protocol.AsError(err).Message)
	}
	return out, nil
}

// accountsInUnits maps each account under the units, at any depth, to the
// unit the caller named that holds it.
func (s *Service) accountsInUnits(ctx context.Context, units []string) (map[string]string, error) {
	members := map[string]string{}
	var walk func(parent, top string, depth int) error
	walk = func(parent, top string, depth int) error {
		for _, kind := range []string{"ACCOUNT", "ORGANIZATIONAL_UNIT"} {
			token := ""
			for {
				in := providers.Object{"ParentId": parent, "ChildType": kind}
				if token != "" {
					in["NextToken"] = token
				}
				out, err := s.client.Call(ctx, "organizations", "ListChildren", in)
				if err != nil {
					if protocol.AsError(err).Code == "ParentNotFoundException" {
						return invalid("Organizational unit %s doesn't exist in the organization.", parent)
					}
					return invalid("%s", protocol.AsError(err).Message)
				}
				children, _ := out["Children"].([]any)
				for _, child := range children {
					id := ""
					if o, ok := child.(providers.Object); ok {
						id, _ = o["Id"].(string)
					}
					if kind == "ACCOUNT" {
						if _, seen := members[id]; !seen {
							members[id] = top
						}
					} else if depth < 8 {
						if err := walk(id, top, depth+1); err != nil {
							return err
						}
					}
				}
				token, _ = out["NextToken"].(string)
				if token == "" {
					break
				}
			}
		}
		return nil
	}
	for _, unit := range units {
		if err := walk(unit, unit, 0); err != nil {
			return nil, err
		}
	}
	return members, nil
}

var listSeparator = regexp.MustCompile(`[\s,]+`)

// listedAccounts reads the account IDs an AccountsUrl object holds.
func (s *Service) listedAccounts(ctx context.Context, location string) ([]string, error) {
	items, err := s.listedItems(ctx, location)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		if !accountID.MatchString(item) {
			return nil, invalid("%s lists %q, which isn't a 12 digit account ID", location, item)
		}
	}
	return items, nil
}

// listedItems reads a comma or line separated list from a local S3 object.
func (s *Service) listedItems(ctx context.Context, location string) ([]string, error) {
	bucket, key, version, err := s.localObject(location)
	if err != nil {
		return nil, invalid("%s isn't a URL of a local S3 object", location)
	}
	body, err := s.readObject(ctx, bucket, key, version)
	if err != nil {
		return nil, invalid("Could not read %s: %s", location, err)
	}
	var items []string
	for _, item := range listSeparator.Split(strings.TrimSpace(body), -1) {
		if item != "" {
			items = append(items, item)
		}
	}
	return items, nil
}

// authorizeCallAs checks that the caller may manage a stack set as itself or
// as a delegated administrator. Self-managed stack sets have no rules.
func (s *Service) authorizeCallAs(ctx context.Context, model, callAs string) error {
	switch callAs {
	case "", "SELF":
	case "DELEGATED_ADMIN":
		if model != "SERVICE_MANAGED" {
			return invalid("CallAs can only be DELEGATED_ADMIN for a stack set with PermissionModel SERVICE_MANAGED")
		}
	default:
		return invalid("CallAs must be SELF or DELEGATED_ADMIN")
	}
	if model != "SERVICE_MANAGED" {
		return nil
	}
	caller := protocol.CallerFrom(ctx).Account
	if callAs == "DELEGATED_ADMIN" {
		out, err := s.organizations(ctx, "ListDelegatedAdministrators", providers.Object{"ServicePrincipal": stackSetsPrincipal})
		if err != nil {
			return err
		}
		admins, _ := out["DelegatedAdministrators"].([]any)
		for _, admin := range admins {
			if o, ok := admin.(providers.Object); ok && o["Id"] == caller {
				return nil
			}
		}
		return invalid("Account used is not a delegated administrator")
	}
	out, err := s.organizations(ctx, "DescribeOrganization", providers.Object{})
	if err != nil {
		return err
	}
	organization, _ := out["Organization"].(providers.Object)
	if organization["MasterAccountId"] != caller {
		return invalid("Account used is not the management account of the organization. Use CallAs DELEGATED_ADMIN from a delegated administrator account.")
	}
	return nil
}

// forgetUnits stops auto-deployment from covering the units in the regions
// (every region when none are named), after their instances are deleted.
func (r *stackSetRecord) forgetUnits(units, regions []string) {
	var kept []targetGroup
	for _, g := range r.Groups {
		if !slices.ContainsFunc(g.OrganizationalUnitIds, func(u string) bool { return slices.Contains(units, u) }) {
			kept = append(kept, g)
			continue
		}
		covered := len(regions) == 0 || !slices.ContainsFunc(g.Regions, func(region string) bool { return !slices.Contains(regions, region) })
		if covered {
			g.OrganizationalUnitIds = slices.DeleteFunc(slices.Clone(g.OrganizationalUnitIds), func(u string) bool { return slices.Contains(units, u) })
		} else {
			g.Regions = slices.DeleteFunc(slices.Clone(g.Regions), func(region string) bool { return slices.Contains(regions, region) })
		}
		if len(g.OrganizationalUnitIds) > 0 && len(g.Regions) > 0 {
			kept = append(kept, g)
		}
	}
	r.Groups = kept
}

type placedSet struct{ account, region, id string }

// autoDeploySets lists the stack sets that follow their organizational units.
func (s *Service) autoDeploySets() []placedSet {
	accounts, err := awslocal.ListAccounts(s.stateDir)
	if err != nil {
		return nil
	}
	var out []placedSet
	for _, account := range accounts {
		db, err := s.dbs.For(account)
		if err != nil {
			continue
		}
		rows, err := db.Query(`SELECT region, data FROM cfn_stacksets ORDER BY rowid`)
		if err != nil {
			continue
		}
		for rows.Next() {
			var region string
			var data []byte
			if rows.Scan(&region, &data) != nil {
				continue
			}
			if r, ok := decodeSet(data); ok && r.Status == "ACTIVE" && r.PermissionModel == "SERVICE_MANAGED" && r.AutoDeployment != nil && r.AutoDeployment.Enabled && len(r.Groups) > 0 {
				out = append(out, placedSet{account, region, r.StackSetId})
			}
		}
		rows.Close()
	}
	return out
}

// autoDeploy brings the instances of every auto-deploying stack set in step
// with the accounts their organizational units hold: it deploys to accounts
// that joined, and removes the instances of accounts that left. Each pass
// starts at most one operation per stack set, creates first.
func (s *Service) autoDeploy() {
	for _, p := range s.autoDeploySets() {
		if s.ctx.Err() != nil {
			return
		}
		s.autoDeploySet(p)
	}
}

func (s *Service) autoDeploySet(p placedSet) {
	c := protocol.Caller{Account: p.account, Region: p.region}
	ctx := protocol.WithCaller(s.ctx, c)
	s.mu.Lock()
	r, err := s.findSet(c, p.id)
	s.mu.Unlock()
	if err != nil {
		return
	}
	desired := map[instanceKey]string{}
	for _, g := range r.Groups {
		members, err := s.accountsInUnits(ctx, g.OrganizationalUnitIds)
		if err != nil {
			return
		}
		chosen, err := filterAccounts(sortedKeys(members), g.AccountFilterType, g.Accounts)
		if err != nil {
			return
		}
		for _, account := range chosen {
			for _, region := range g.Regions {
				desired[instanceKey{account, region}] = members[account]
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err = s.findSet(c, p.id)
	if err != nil || r.Status != "ACTIVE" || r.running() != nil || s.closed {
		return
	}
	var add, drop []instanceKey
	for key := range desired {
		if r.instance(key.Account, key.Region) == nil {
			add = append(add, key)
		}
	}
	for _, i := range r.Instances {
		if _, wanted := desired[instanceKey{i.Account, i.Region}]; !wanted && i.OrganizationalUnitId != "" {
			drop = append(drop, instanceKey{i.Account, i.Region})
		}
	}
	byPlace := func(a, b instanceKey) int {
		if a.Region != b.Region {
			return strings.Compare(a.Region, b.Region)
		}
		return strings.Compare(a.Account, b.Account)
	}
	slices.SortFunc(add, byPlace)
	slices.SortFunc(drop, byPlace)
	in := &stackSetInput{}
	switch {
	case len(add) > 0:
		op, err := s.startOperation(c, r, "CREATE", add, in, false, func(set stackSetRecord, key instanceKey, opID string) (string, error) {
			return s.instanceCreate(c, set, key, nil, opID)
		})
		if err != nil {
			return
		}
		for _, i := range r.Instances {
			if i.LastOperationId == op.OperationId {
				i.OrganizationalUnitId = desired[instanceKey{i.Account, i.Region}]
			}
		}
		_ = s.saveSet(c, r)
	case len(drop) > 0:
		retain := r.AutoDeployment.RetainStacksOnAccountRemoval
		_, _ = s.startOperation(c, r, "DELETE", drop, in, retain, func(set stackSetRecord, key instanceKey, _ string) (string, error) {
			return "", s.instanceDelete(c, set, key, retain)
		})
	}
}

func decodeSet(data []byte) (*stackSetRecord, bool) {
	var r stackSetRecord
	if json.Unmarshal(data, &r) != nil {
		return nil, false
	}
	return &r, true
}

type autoDeploymentTarget struct {
	OrganizationalUnitId string
	Regions              []string
}

type autoDeploymentTargets struct {
	Summaries []autoDeploymentTarget
	NextToken string `json:",omitempty"`
}

// listAutoDeploymentTargets lists the units and regions auto-deployment
// covers: the ones instances were created for.
func (s *Service) listAutoDeploymentTargets(ctx context.Context, in *listInputPaged) (*autoDeploymentTargets, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.findSet(protocol.CallerFrom(ctx), in.StackSetName)
	if err != nil {
		return nil, err
	}
	regions := map[string][]string{}
	for _, g := range r.Groups {
		for _, unit := range g.OrganizationalUnitIds {
			for _, region := range g.Regions {
				if !slices.Contains(regions[unit], region) {
					regions[unit] = append(regions[unit], region)
				}
			}
		}
	}
	var all []autoDeploymentTarget
	for _, unit := range sortedKeys(regions) {
		slices.Sort(regions[unit])
		all = append(all, autoDeploymentTarget{unit, regions[unit]})
	}
	items, next, err := page(all, in.NextToken, in.MaxResults)
	return &autoDeploymentTargets{items, next}, err
}
