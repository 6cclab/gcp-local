package iamcheck

import (
	"strings"
	"unicode"
)

// Permissions derived from method names.
//
// Google names a method's permission from the service, the kind of resource
// and the verb: google.cloud.run.v2.Services.GetService needs
// run.services.get. For the services in apis, Derive follows that rule, so no
// table lists their hundreds of methods: only the methods that break the
// convention have an entry (api.over), and a test (catalog_test.go) checks
// every derived permission against Google's role reference (roles.json).

// api describes how one service's methods map to permissions.
type api struct {
	// prefix is the permission's service: "run" gives run.services.get.
	prefix string
	// compute is Compute Engine's naming: the collection is the service's
	// name (Instances gives instances), Insert is create, and a request names
	// its project in the project field (policies are the project's only).
	compute bool
	// collections are the kinds of resource that keep their own IAM policy,
	// so a check looks at them as well as the project.
	collections []string
	// iam maps a collection to the prefix of its IAM policy permissions
	// ("services" to "run.services": run.services.getIamPolicy). A service's
	// own GetIamPolicy and SetIamPolicy methods use it, and so do the shared
	// google.iam.v1.IAMPolicy methods when the service's handler is guarded
	// with this api (see Guard.WrapAPI).
	iam map[string]string
	// over gives the permission of a method that breaks the convention, by
	// method name. "-" means the method needs a caller and no permission.
	over map[string]string
}

// callerOnly marks a method in api.over that needs no permission.
const callerOnly = "-"

// derive returns the permission for a method of service, and false when the
// method needs a caller and no permission.
func (a *api) derive(service, name string) (perm string, ok bool) {
	if a.compute {
		return a.deriveCompute(service, name)
	}
	if p, found := a.over[name]; found {
		return p, p != callerOnly
	}
	words := splitWords(name)
	verb, noun := words[0], strings.Join(words[1:], "")
	if noun == "" {
		return "", false
	}
	collection := plural(lowerFirst(noun))
	if verb == "List" {
		collection = lowerFirst(noun)
	}
	action := lowerFirst(verb)
	if verb == "Patch" {
		action = "update"
	}
	return a.prefix + "." + collection + "." + action, true
}

// deriveCompute is derive for Compute Engine, whose methods are verbs on the
// service's own resource: Instances.Insert is compute.instances.create.
func (a *api) deriveCompute(service, name string) (string, bool) {
	short := service[strings.LastIndex(service, ".")+1:]
	collection := lowerFirst(short)
	if c, found := computeCollections[collection]; found {
		collection = c
	}
	action := lowerFirst(name)
	switch name {
	case "Insert":
		action = "create"
	case "Patch", "Update":
		action = "update"
	case "AggregatedList":
		action = "list"
	}
	for _, key := range []string{short + "." + name, name} {
		if v, found := a.over[key]; found {
			if strings.Contains(v, ".") {
				return v, v != callerOnly
			}
			action = v
			break
		}
	}
	return a.prefix + "." + collection + "." + action, true
}

// computeCollections are the services whose permissions use another
// collection than their name.
var computeCollections = map[string]string{
	"regionNetworkEndpointGroups": "networkEndpointGroups",
	"regionInstanceGroupManagers": "instanceGroupManagers",
	"regionInstanceGroups":        "instanceGroups",
	"regionAutoscalers":           "autoscalers",
	"regionDisks":                 "disks",
	"regionInstanceTemplates":     "instanceTemplates",
}

// splitWords splits a CamelCase name: "RunJob" gives Run, Job.
func splitWords(name string) []string {
	var words []string
	start := 0
	for i, r := range name {
		if i > 0 && unicode.IsUpper(r) {
			words = append(words, name[start:i])
			start = i
		}
	}
	return append(words, name[start:])
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

// plural is the plural of a lower camel case noun, by English's rules.
func plural(noun string) string {
	switch {
	case strings.HasSuffix(noun, "Series"), strings.HasSuffix(noun, "Creds"):
		return noun
	case strings.HasSuffix(noun, "y") && len(noun) > 1 && !strings.ContainsRune("aeiou", rune(noun[len(noun)-2])):
		return noun[:len(noun)-1] + "ies"
	case strings.HasSuffix(noun, "s"), strings.HasSuffix(noun, "x"), strings.HasSuffix(noun, "ch"), strings.HasSuffix(noun, "sh"):
		return noun + "es"
	}
	return noun + "s"
}

// Derive is the permission a method needs, derived from its name by Google's
// convention, for a method of a service gcp-local derives permissions for.
// ok is false when the method needs only a caller (or isn't one of those
// services'). The IAM policy methods of the service's own are derived
// from the resource they name, so Derive returns "" for them.
func Derive(fullMethod string) (perm string, ok bool) {
	service, name, found := splitMethod(fullMethod)
	if !found {
		return "", false
	}
	a := apiFor(service)
	if a == nil {
		return "", false
	}
	if isIAMMethod(name) {
		return "", false
	}
	return a.derive(service, name)
}

func splitMethod(full string) (service, name string, ok bool) {
	i := strings.LastIndex(full, ".")
	if i < 0 {
		return "", "", false
	}
	return full[:i], full[i+1:], true
}

// isIAMMethod reports whether a method name is one of the IAM policy methods.
func isIAMMethod(name string) bool {
	return name == "GetIamPolicy" || name == "SetIamPolicy" || name == "TestIamPermissions"
}
