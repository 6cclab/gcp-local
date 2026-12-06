package iamcheck

import (
	"strings"

	"google.golang.org/protobuf/proto"
)

// AdminActivity identifies the administrative mutations in the IAM method map.
func AdminActivity(method string, in, out proto.Message) (service, resource string, ok bool) {
	mt, known := methods[method]
	if !known || in == nil {
		return "", "", false
	}
	resource = resourceName(in)
	perm := mt.permissionFor(resource)
	parts := strings.Split(perm, ".")
	if len(parts) < 3 {
		return "", "", false
	}
	switch parts[len(parts)-1] {
	case "create", "update", "delete", "undelete", "enable", "disable", "destroy", "restore", "add", "purge", "pause", "resume", "setIamPolicy":
	default:
		return "", "", false
	}
	if perm == "cloudtasks.tasks.create" || perm == "cloudtasks.tasks.delete" {
		return "", "", false
	}
	if out != nil {
		if name := resourceName(out); name != "" && !strings.Contains(name, "/operations/") {
			resource = name
		}
	}
	service = parts[0] + ".googleapis.com"
	return service, resource, strings.HasPrefix(resource, "projects/")
}
