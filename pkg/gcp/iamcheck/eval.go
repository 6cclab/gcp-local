// Package iamcheck is gcp-local's opt-in IAM enforcement ("iam": {"enforce":
// true}). It identifies the caller from the Authorization bearer token, maps
// each API method of the services it guards to the permission Google
// requires (by hand for the first six, derived from the method's name for the
// rest: derive.go), and evaluates the policies gcp-local stores for the
// resource and its ancestors. Creating a resource that runs as a service
// account also needs iam.serviceAccounts.actAs on it (actas.go).
package iamcheck

import (
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/gcp/iamcondition"

	"cloud.google.com/go/iam/apiv1/iampb"
)

// Principal is who is calling.
type Principal struct {
	// Member is the principal as policies write it ("user:ana@example.com",
	// "serviceAccount:ci@p.iam.gserviceaccount.com"); empty for an anonymous
	// caller, one that sent no token.
	Member string
	// Also lists the principalSet:// members that include the caller: a
	// federated identity is in one set for its pool and one for each of its
	// attributes and groups. Nil for every other caller.
	Also []string
	// groups are the emails of the Cloud Identity groups the caller belongs
	// to, directly or through nested groups, each between spaces. The guard
	// fills it in from Options.Hierarchy; group:EMAIL members match against
	// it. It's a string so a Principal stays comparable.
	groups string
	// Admin is gcp-local itself, and Terraform runs started by it: it passes
	// every check.
	Admin bool
}

// WithGroups returns p as a member of the groups with these emails.
func (p Principal) WithGroups(groups []string) Principal {
	p.groups = " " + strings.ToLower(strings.Join(groups, " ")) + " "
	return p
}

// InGroup reports whether p belongs to the group with this email (see
// WithGroups).
func (p Principal) InGroup(email string) bool {
	return strings.Contains(p.groups, " "+strings.ToLower(email)+" ")
}

// Anonymous reports whether the caller sent no credentials.
func (p Principal) Anonymous() bool { return p.Member == "" && !p.Admin }

// String names the caller in messages.
func (p Principal) String() string {
	switch {
	case p.Admin:
		return "gcp-local"
	case p.Member == "":
		return "Anonymous caller"
	case strings.HasPrefix(p.Member, "principal"):
		return p.Member
	}
	_, id, _ := strings.Cut(p.Member, ":")
	return id
}

// Evaluator decides whether a principal holds a permission under a chain of
// policies.
type Evaluator struct {
	// Project returns a project's IAM policy, for the legacy members
	// projectOwner:P, projectEditor:P and projectViewer:P. Nil means no
	// project has one.
	Project       func(project string) *iampb.Policy
	CustomRoleHas func(role, permission string) bool
}

// Allowed reports whether p holds permission under any of the policies (a
// resource's own and its ancestors', in any order: access is the union).
func (e Evaluator) Allowed(p Principal, permission string, policies ...*iampb.Policy) bool {
	return e.allowed(p, permission, iamcondition.Attributes{}, policies...)
}

func (e Evaluator) allowed(p Principal, permission string, attrs iamcondition.Attributes, policies ...*iampb.Policy) bool {
	if p.Admin {
		return true
	}
	for _, pol := range policies {
		for _, b := range pol.GetBindings() {
			role := b.GetRole()
			if !roleHas(role, permission) && !(strings.HasPrefix(role, "projects/") &&
				e.CustomRoleHas != nil && e.CustomRoleHas(role, permission)) {
				continue
			}
			for _, m := range b.GetMembers() {
				if e.matches(p, m) && (b.GetCondition() == nil || iamcondition.Match(b.GetCondition().GetExpression(), attrs, false)) {
					return true
				}
			}
		}
	}
	return false
}

// legacyRoles maps the legacy member prefixes to the project role that
// makes a principal one of them.
var legacyRoles = map[string]string{
	"projectOwner":  "roles/owner",
	"projectEditor": "roles/editor",
	"projectViewer": "roles/viewer",
}

// MatchesMember reports whether a direct IAM grantee includes p.
func (p Principal) MatchesMember(member string) bool {
	return (Evaluator{}).matches(p, member)
}

// matches reports whether a policy member includes the principal.
func (e Evaluator) matches(p Principal, member string) bool {
	switch member {
	case "allUsers":
		return true
	case "allAuthenticatedUsers":
		return !p.Anonymous()
	}
	kind, id, ok := strings.Cut(member, ":")
	if !ok || p.Anonymous() {
		return false
	}
	switch kind {
	case "user", "serviceAccount":
		return strings.EqualFold(member, p.Member)
	case "principal", "principalSet":
		// Workload identity federation: names are case-sensitive.
		return member == p.Member || slices.Contains(p.Also, member)
	case "group":
		return p.InGroup(id)
	case "domain":
		_, email, _ := strings.Cut(p.Member, ":")
		return strings.HasSuffix(strings.ToLower(email), "@"+strings.ToLower(id))
	case "projectOwner", "projectEditor", "projectViewer":
		if e.Project == nil {
			return false
		}
		// Only a direct binding of the basic role counts (no recursion
		// into the project policy's own legacy members).
		for _, b := range e.Project(id).GetBindings() {
			if b.GetRole() != legacyRoles[kind] || b.GetCondition() != nil {
				continue
			}
			for _, m := range b.GetMembers() {
				if strings.EqualFold(m, p.Member) || m == "allAuthenticatedUsers" || m == "allUsers" {
					return true
				}
			}
		}
	}
	return false
}
