package iamcheck

import (
	"strings"

	"cloud.google.com/go/iam/apiv1/iampb"

	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
)

// Hierarchy lets the guard look above projects: at the folders and
// organization a project sits in, and at the groups a caller belongs to.
// Without one (Options.Hierarchy nil) a resource has only its own policies
// and its project's.
type Hierarchy interface {
	// Ancestors returns the folders and organization above a project
	// ("projects/ID") or a folder ("folders/1"), nearest first.
	Ancestors(resource string) []string
	// Policy returns the IAM policy of a folder or organization.
	Policy(name string) *iampb.Policy
	// Groups returns the emails, in lower case, of the groups a principal
	// such as "user:ana@example.com" belongs to, directly or through nested
	// groups.
	Groups(member string) []string
}

// isHierarchyResource reports whether a name is a folder or organization.
func isHierarchyResource(name string) bool {
	kind, id, ok := strings.Cut(name, "/")
	return ok && id != "" && !strings.Contains(id, "/") && (kind == "folders" || kind == "organizations")
}

// inherited returns the policies of the folders and organization above a
// project or folder, nearest first.
func (g *Guard) inherited(resource string) []*iampb.Policy {
	if g.opts.Hierarchy == nil {
		return nil
	}
	var out []*iampb.Policy
	for _, name := range g.opts.Hierarchy.Ancestors(resource) {
		out = append(out, g.opts.Hierarchy.Policy(name))
	}
	return out
}

// withGroups returns p with the groups it belongs to filled in.
func (g *Guard) withGroups(p Principal) Principal {
	if g.opts.Hierarchy != nil && p.Member != "" && p.groups == "" {
		p = p.WithGroups(g.opts.Hierarchy.Groups(p.Member))
	}
	return p
}

// checkHierarchy checks a permission on a folder or organization: its own
// policy, then those of the folders above it. Denies along the same chain
// are checked first.
func (g *Guard) checkHierarchy(p Principal, permission, resource string, change *policyChange) *Error {
	if g.opts.Hierarchy == nil {
		return denial(p, permission, resource)
	}
	policies := append([]*iampb.Policy{g.opts.Hierarchy.Policy(resource)}, g.inherited(resource)...)
	attrs := g.attributes(permission, resource)
	if change != nil {
		cur := policies[0]
		if cur == nil || change.request.GetPolicy() == nil {
			return denial(p, permission, resource)
		}
		attrs.ModifiedGrantsByRole = changedRoles(cur, change.request)
		iampolicy.RecordPolicyCheck(change.ctx, cur.Etag)
	}
	if !g.allowedOn(p, permission, resource, attrs, policies...) {
		return denial(p, permission, resource)
	}
	return nil
}
