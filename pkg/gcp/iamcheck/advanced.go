package iamcheck

import (
	"net/url"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	deny "cloud.google.com/go/iam/apiv2/iampb"

	"gcp-local/pkg/gcp/gcplocal"
	"gcp-local/pkg/gcp/iamcondition"
)

// DenyTarget extracts a project and optional policy ID from an IAM v2 name.
func DenyTarget(name string) (project, id string, ok bool) {
	name, err := url.PathUnescape(name)
	if err != nil {
		return "", "", false
	}
	name, ok = strings.CutPrefix(name, "policies/cloudresourcemanager.googleapis.com/projects/")
	if !ok {
		return "", "", false
	}
	project, id, ok = strings.Cut(name, "/denypolicies")
	if !ok || project == "" || strings.Contains(project, "/") {
		return "", "", false
	}
	if id != "" {
		id, ok = strings.CutPrefix(id, "/")
	}
	return project, id, ok && !strings.Contains(id, "/")
}

func denyPrincipal(p Principal, candidate string) bool {
	switch candidate {
	case "principalSet://goog/public:all":
		return true
	}
	if strings.HasPrefix(p.Member, "principal") {
		return candidate == p.Member || slices.Contains(p.Also, candidate)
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
	if kind == "Project" {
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

func (g *Guard) allowedOn(p Principal, permission, project string, attrs iamcondition.Attributes, policies ...*iampb.Policy) bool {
	if p.Admin {
		return true
	}
	if g.opts.DenyPolicies != nil && project != "" {
		denies, err := g.opts.DenyPolicies(project)
		if err != nil || deniedBy(p, permission, attrs, denies) {
			return false
		}
	}
	return g.evaluator().allowed(p, permission, attrs, policies...)
}
