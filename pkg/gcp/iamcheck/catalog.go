package iamcheck

import "slices"

// InCatalog reports whether a permission is in Google's role reference
// (roles.json), the catalog every derived permission is checked against.
func InCatalog(permission string) bool {
	for _, set := range roleSets {
		if set[permission] {
			return true
		}
	}
	return false
}

// MethodPermissions lists every permission a method may need (one is
// enough for most; a commit that deletes needs more than one), and whether
// the guard covers the method: a covered method with no permissions needs a
// caller only. Tests use it to check the permissions against the catalog.
func MethodPermissions(fullMethod string) (perms []string, covered bool) {
	mt, ok := lookup(fullMethod)
	if !ok {
		if service, name, found := splitMethod(fullMethod); found {
			if a := apiFor(service); a != nil && (a.over[name] == callerOnly || name == "TestIamPermissions") {
				return nil, true
			}
		}
		return nil, false
	}
	if mt.Perm != "" {
		perms = append(perms, mt.Perm)
	}
	for _, p := range mt.ByCollection {
		perms = append(perms, p)
	}
	perms = append(perms, mt.Possible...)
	slices.Sort(perms)
	return slices.Compact(perms), true
}

// APIServices lists the full names of the gRPC services whose permissions are
// derived (and the data services listed by hand), sorted.
func APIServices() []string {
	var out []string
	for s := range apis {
		out = append(out, s)
	}
	out = append(out, DataPlaneServices...)
	slices.Sort(out)
	return out
}

// IsComputeMethod reports whether a method is one of Compute Engine's.
func IsComputeMethod(fullMethod string) bool {
	service, _, _ := splitMethod(fullMethod)
	return apiFor(service) == computeAPI
}
