package iamcheck

import (
	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	_ "embed"
	"encoding/json"
	"slices"
	"strings"
)

// Predefined roles and the permissions they carry, generated from Google's
// role reference into roles.json (go run ./pkg/gcp/iamcheck/genroles), kept to
// the permissions of the services gcp-local enforces IAM for. A role that
// isn't there grants nothing. Google has no
// reference page for the basic roles, so roleHas builds them from these.

//go:embed roles.json
var rolesJSON []byte

// rolePermissions are the predefined roles other than the basic ones.
var rolePermissions = func() map[string][]string {
	var f struct{ Roles map[string][]string }
	if err := json.Unmarshal(rolesJSON, &f); err != nil {
		panic("iamcheck: roles.json: " + err.Error())
	}
	return f.Roles
}()

// viewerRoles make up roles/viewer: each service's own viewer role, which
// shows metadata and never data (object contents, secret values, key use).
var viewerRoles = []string{"roles/storage.bucketViewer", "roles/secretmanager.viewer", "roles/cloudkms.viewer",
	"roles/cloudtasks.viewer", "roles/iam.serviceAccountViewer", "roles/pubsub.viewer", "roles/container.clusterViewer",
	"roles/run.viewer", "roles/cloudfunctions.viewer", "roles/datastore.viewer", "roles/spanner.viewer", "roles/bigtable.viewer",
	"roles/bigquery.dataViewer", "roles/bigquery.metadataViewer", "roles/compute.viewer", "roles/dns.reader", "roles/cloudscheduler.viewer",
	"roles/artifactregistry.reader", "roles/eventarc.viewer", "roles/logging.viewer", "roles/monitoring.viewer", "roles/redis.viewer",
	"roles/workflows.viewer", "roles/alloydb.viewer", "roles/dataproc.viewer", "roles/serviceusage.serviceUsageViewer",
	"roles/firebasehosting.viewer", "roles/firebaserules.viewer", "roles/firebasedatabase.viewer", "roles/firebaseextensions.viewer"}

// projectRead are the project permissions every basic role carries.
var projectRead = []string{"resourcemanager.projects.get", "resourcemanager.projects.list", "resourcemanager.projects.getIamPolicy"}

var viewerPermissions = func() map[string]bool {
	set := toSet(projectRead)
	set["iam.roles.get"], set["iam.roles.list"] = true, true
	for _, r := range viewerRoles {
		for _, p := range rolePermissions[r] {
			set[p] = true
		}
	}
	return set
}()

// roleSets is rolePermissions as sets, built once.
var roleSets = func() map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for role, ps := range rolePermissions {
		out[role] = toSet(ps)
	}
	return out
}()

func toSet(ps []string) map[string]bool {
	set := make(map[string]bool, len(ps))
	for _, p := range ps {
		set[p] = true
	}
	return set
}

// roleHas reports whether role grants permission. roles/owner grants every
// permission; roles/editor every permission gcp-local knows except setting
// IAM policies and changing the project itself; roles/viewer what
// viewerRoles carry and reading the project. Any other role grants what
// rolePermissions lists.
func roleHas(role, permission string) bool {
	switch role {
	case "roles/owner":
		return true
	case "roles/editor":
		if slices.Contains(projectRead, permission) {
			return true
		}
		if strings.HasPrefix(permission, "iam.roles.") || strings.HasPrefix(permission, "iam.denypolicies.") {
			return viewerPermissions[permission]
		}
		return Known(permission) && !strings.HasSuffix(permission, ".setIamPolicy") && !strings.HasPrefix(permission, "resourcemanager.")
	case "roles/viewer":
		return viewerPermissions[permission]
	}
	return roleSets[role][permission]
}

// Known reports whether gcp-local has a permission in its tables.
func Known(permission string) bool { return knownPermissions[permission] }

var knownPermissions = func() map[string]bool {
	set := map[string]bool{}
	for _, ps := range rolePermissions {
		for _, p := range ps {
			set[p] = true
		}
	}
	for _, m := range methods {
		set[m.Perm] = true
		for _, p := range m.ByCollection {
			set[p] = true
		}
	}
	for _, p := range storagePermissions {
		set[p] = true
	}
	return set
}()

func Permissions(service string) []string {
	var out []string
	for p := range knownPermissions {
		if p != "" && !strings.ContainsRune(p, '*') && (service == "" || strings.HasPrefix(p, service+".")) {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

func PredefinedRole(name string) *adminpb.Role {
	var permissions []string
	switch name {
	case "roles/owner", "roles/editor", "roles/viewer":
		for _, p := range Permissions("") {
			if roleHas(name, p) {
				permissions = append(permissions, p)
			}
		}
	default:
		if _, ok := rolePermissions[name]; !ok {
			return nil
		}
		permissions = slices.Clone(rolePermissions[name])
	}
	return &adminpb.Role{Name: name, Title: strings.TrimPrefix(name, "roles/"), Stage: adminpb.Role_GA, IncludedPermissions: permissions}
}

func PredefinedRoles(service string) []*adminpb.Role {
	names := []string{"roles/owner", "roles/editor", "roles/viewer"}
	for name := range rolePermissions {
		names = append(names, name)
	}
	slices.Sort(names)
	var out []*adminpb.Role
	for _, name := range names {
		role := PredefinedRole(name)
		if service == "" || slices.ContainsFunc(role.IncludedPermissions, func(p string) bool {
			return strings.HasPrefix(p, service+".")
		}) {
			out = append(out, role)
		}
	}
	return out
}
