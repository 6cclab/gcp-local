package organizations

import (
	"context"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/iam/policy"
)

type Authorization struct {
	Organization, Management, PrincipalPath, ResourcePath string
	SCP, RCP                                              [][]policy.Document
}

func (st *state) lineage(id string) []string {
	var nodes []string
	for id != "" {
		nodes = append(nodes, id)
		id = st.Parents[id]
	}
	slices.Reverse(nodes)
	return nodes
}

func (st *state) path(account string) string {
	if st.Accounts[account] == nil {
		return ""
	}
	nodes := st.lineage(account)
	return st.Organization.Id + "/" + strings.Join(nodes[:len(nodes)-1], "/") + "/"
}

func (st *state) controls(account, kind string) ([][]policy.Document, error) {
	if !st.Enabled[kind] || st.Accounts[account] == nil || account == st.Organization.MasterAccountId {
		return nil, nil
	}
	levels := make([][]policy.Document, 0)
	for _, id := range st.lineage(account) {
		var docs []policy.Document
		for _, pid := range keys(st.Attachments[id]) {
			p := st.Policies[pid]
			if p.PolicySummary.Type != kind {
				continue
			}
			doc, err := policy.Parse(p.Content)
			if err != nil {
				return nil, err
			}
			docs = append(docs, doc)
		}
		levels = append(levels, docs)
	}
	return levels, nil
}

// Authorization returns both sides from the same hierarchy revision.
func (s *Service) Authorization(ctx context.Context, principal, resource string) (Authorization, error) {
	st, err := s.read(ctx)
	if err != nil || st.Organization == nil {
		return Authorization{}, err
	}
	out := Authorization{Organization: st.Organization.Id, Management: st.Organization.MasterAccountId,
		PrincipalPath: st.path(principal), ResourcePath: st.path(resource)}
	out.SCP, err = st.controls(principal, scp)
	if err != nil {
		return Authorization{}, err
	}
	out.RCP, err = st.controls(resource, rcp)
	return out, err
}

// AuthorizationFields resolves the identifiers that the service reference
// describes as ARNs, including accounts in other OUs.
func (s *Service) AuthorizationFields(ctx context.Context, service string, fields map[string]any) error {
	st, err := s.read(ctx)
	if err != nil || st.Organization == nil {
		return err
	}
	if service == "account" {
		if id, ok := fields["AccountId"].(string); ok && id != "" {
			fields["ResourceArn"] = "arn:aws:account::" + st.Organization.MasterAccountId + ":account/" + st.Organization.Id + "/" + id
		}
		return nil
	}
	resources := []string{}
	for _, key := range []string{"RootId", "OrganizationalUnitId", "ParentId", "ChildId", "SourceParentId", "DestinationParentId", "AccountId", "PolicyId", "TargetId", "ResourceId"} {
		id, _ := fields[key].(string)
		if e, ok := st.target(id); ok {
			resources = append(resources, e.Arn)
		}
		if p := st.Policies[id]; p != nil {
			resources = append(resources, p.PolicySummary.Arn)
			fields["PolicyType"] = p.PolicySummary.Type
		}
	}
	if len(resources) > 0 {
		fields["ResourceArn"] = resources
	}
	return nil
}
