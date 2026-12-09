package iamcheck

import (
	"net/url"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	deny "cloud.google.com/go/iam/apiv2/iampb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcondition"
)

// DenyTarget extracts a project and optional policy ID from an IAM v2 name.
func DenyTarget(name string) (project, id string, ok bool) {
	attachment, id, ok := DenyAttachment(name)
	project, isProject := strings.CutPrefix(attachment, "projects/")
	return project, id, ok && isProject
}

// DenyAttachment extracts what a deny policy is attached to, as a resource
// name ("projects/p", "folders/123" or "organizations/9"), and the optional
// policy ID from an IAM v2 name such as
// policies/cloudresourcemanager.googleapis.com%2Ffolders%2F123/denypolicies/id.
func DenyAttachment(name string) (attachment, id string, ok bool) {
	name, err := url.PathUnescape(name)
	if err != nil {
		return "", "", false
	}
	name, ok = strings.CutPrefix(name, "policies/cloudresourcemanager.googleapis.com/")
	if !ok {
		return "", "", false
	}
	attachment, id, ok = strings.Cut(name, "/denypolicies")
	kind, target, _ := strings.Cut(attachment, "/")
	if !ok || target == "" || strings.Contains(target, "/") || (kind != "projects" && kind != "folders" && kind != "organizations") {
		return "", "", false
	}
	if id != "" {
		id, ok = strings.CutPrefix(id, "/")
	}
	return attachment, id, ok && !strings.Contains(id, "/")
}

func denyPrincipal(p Principal, candidate string) bool {
	switch candidate {
	case "principalSet://goog/public:all":
		return true
	}
	if strings.HasPrefix(p.Member, "principal") {
		return candidate == p.Member || slices.Contains(p.Also, candidate)
	}
	if group, ok := strings.CutPrefix(candidate, "principalSet://goog/group/"); ok {
		return p.InGroup(group)
	}
	kind, subject, _ := strings.Cut(p.Member, ":")
	switch kind {
	case "user":
		return strings.EqualFold(candidate, "principal://goog/subject/"+subject)
	case "serviceAccount":
		return strings.EqualFold(candidate, "principal://iam.googleapis.com/projects/-/serviceAccounts/"+subject)
	}
	return false
}

func serviceDomain(service string) string {
	if service == "resourcemanager" {
		return "cloudresourcemanager.googleapis.com"
	}
	return service + ".googleapis.com"
}

func deniedBy(p Principal, permission string, attrs iamcondition.Attributes, policies []*deny.Policy) bool {
	service, rest, _ := strings.Cut(permission, ".")
	domain := serviceDomain(service) + "/"
	collection, _, _ := strings.Cut(rest, ".")
	hasPermission := func(candidate string) bool {
		return candidate == domain+rest || candidate == domain+collection+".*" || candidate == domain+"*"
	}
	matches := func(candidate string) bool { return denyPrincipal(p, candidate) }
	for _, policy := range policies {
		for _, rule := range policy.GetRules() {
			d := rule.GetDenyRule()
			if !slices.ContainsFunc(d.GetDeniedPrincipals(), matches) ||
				slices.ContainsFunc(d.GetExceptionPrincipals(), matches) ||
				!slices.ContainsFunc(d.GetDeniedPermissions(), hasPermission) ||
				slices.ContainsFunc(d.GetExceptionPermissions(), hasPermission) {
				continue
			}
			if condition := d.GetDenialCondition(); condition == nil || iamcondition.Match(condition.Expression, attrs, true) {
				return true
			}
		}
	}
	return false
}

var resourceTypes = map[string]string{
	"projects": "Project", "buckets": "Bucket", "objects": "Object",
	"secrets": "Secret", "versions": "SecretVersion",
	"folders": "Folder", "organizations": "Organization",
	"topics": "Topic", "subscriptions": "Subscription", "snapshots": "Snapshot",
	"keyRings": "KeyRing", "cryptoKeys": "CryptoKey", "cryptoKeyVersions": "CryptoKeyVersion", "importJobs": "ImportJob",
	"queues": "Queue", "tasks": "Task", "serviceAccounts": "ServiceAccount", "keys": "ServiceAccountKey", "roles": "Role",
}

func (g *Guard) attributes(permission, resource string) iamcondition.Attributes {
	now := g.opts.Now
	if now == nil {
		now = time.Now
	}
	service, _, _ := strings.Cut(permission, ".")
	parts := strings.Split(resource, "/")
	kind := ""
	for i := 0; i+1 < len(parts); i += 2 {
		if t := resourceTypes[parts[i]]; t != "" {
			kind = t
		}
		if parts[i] == "objects" {
			break
		}
	}
	if kind == "Project" || kind == "Folder" || kind == "Organization" {
		service = "resourcemanager"
	} else if service == "secretmanager" && len(parts) > 1 {
		// Secret Manager's condition names use the project number.
		if id, ok := g.projectID(parts[1]); ok {
			parts[1] = gcplocal.ProjectNumber(id)
			resource = strings.Join(parts, "/")
		}
	}
	domain := serviceDomain(service)
	return iamcondition.Attributes{Time: now(), Name: resource, Type: domain + "/" + kind, Service: domain}
}

// allowedOn reports whether p holds permission under policies. scope is the
// project ("projects/ID"), folder or organization the resource is in: the
// deny policies attached to it and to everything above it are checked
// first, and any one of them denies. "" skips them.
func (g *Guard) allowedOn(p Principal, permission, scope string, attrs iamcondition.Attributes, policies ...*iampb.Policy) bool {
	if p.Admin {
		return true
	}
	p = g.withGroups(p)
	if g.opts.DenyPolicies != nil && scope != "" {
		attached := []string{scope}
		if g.opts.Hierarchy != nil {
			attached = append(attached, g.opts.Hierarchy.Ancestors(scope)...)
		}
		for _, name := range attached {
			// The deny policies of a project are looked up by its ID; those
			// of a folder or the organization by their name.
			denies, err := g.opts.DenyPolicies(strings.TrimPrefix(name, "projects/"))
			if err != nil || deniedBy(p, permission, attrs, denies) {
				return false
			}
		}
	}
	return g.evaluator().allowed(p, permission, attrs, policies...)
}
