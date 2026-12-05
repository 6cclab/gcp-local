package apigateway

import (
	"fmt"
	"strconv"
	"strings"
)

// patchOp is one operation of an UpdateX call.
type patchOp struct {
	Op    string  `json:"op"`
	Path  string  `json:"path"`
	Value *string `json:"value"`
	From  string  `json:"from"`
}

// patchSpec says what a resource's patch may touch and how its string values
// become typed ones: patch values are always strings on the wire.
type patchSpec struct {
	// Fields are the top-level members a patch may name. Empty allows any.
	Fields map[string]bool
	// Types is the type of a leaf by name: "bool", "int", "float".
	Types map[string]string
	// MapTypes is the type of the values in the map a member holds, by the
	// member's name: requestParameters holds bools on a method and strings
	// on an integration.
	MapTypes map[string]string
}

// listFields are the members whose values are lists of strings.
var listFields = map[string]bool{
	"binaryMediaTypes": true, "types": true, "vpcEndpointIds": true, "providerARNs": true,
	"stageKeys": true, "authorizationScopes": true, "cacheKeyParameters": true, "targetArns": true, "securityPolicies": true,
}

// applyPatch applies patch operations to d in order. Paths are JSON-pointer
// like: "/", "~1" for a slash and "~0" for a tilde inside a segment.
//
//   - replace and add set the member (a list member's value joins the list on
//     add and becomes the whole list on replace);
//   - remove deletes the member, or the named value from a list member;
//   - a path that ends inside a list ("/binaryMediaTypes/image~1png") names
//     the list item itself.
func applyPatch(d doc, ops []patchOp, spec patchSpec) error {
	for _, op := range ops {
		if err := applyOne(d, op, spec); err != nil {
			return err
		}
	}
	return nil
}

func splitPatchPath(path string) ([]string, error) {
	if !strings.HasPrefix(path, "/") {
		return nil, badRequest("Invalid patch path '%s' specified for op. Paths must start with '/'.", path)
	}
	parts := strings.Split(path[1:], "/")
	for i, p := range parts {
		p = strings.ReplaceAll(p, "~1", "/")
		parts[i] = strings.ReplaceAll(p, "~0", "~")
	}
	return parts, nil
}

func applyOne(d doc, op patchOp, spec patchSpec) error {
	switch op.Op {
	case "add", "replace", "remove":
	default:
		return badRequest("Invalid patch operation specified. Must be one of: [add, remove, replace]")
	}
	parts, err := splitPatchPath(op.Path)
	if err != nil {
		return err
	}
	if parts[0] == "" || len(spec.Fields) > 0 && !spec.Fields[parts[0]] {
		return badRequest("Invalid patch path '%s' specified for op '%s'. Please choose supported operations", op.Path, op.Op)
	}
	listItem := len(parts) >= 2 && listFields[parts[len(parts)-2]]
	if op.Op != "remove" && op.Value == nil && !listItem {
		return badRequest("Invalid patch value: the %s operation on '%s' needs a value.", op.Op, op.Path)
	}
	// Walk to the container of the last segment, making maps as needed.
	cur := d
	for i := 0; i < len(parts)-1; i++ {
		seg := parts[i]
		if listFields[seg] && i == len(parts)-2 {
			return patchList(cur, seg, parts[len(parts)-1], op)
		}
		next, ok := cur[seg].(map[string]any)
		if !ok {
			if op.Op == "remove" {
				return nil
			}
			next = map[string]any{}
			cur[seg] = next
		}
		cur = next
	}
	leaf := parts[len(parts)-1]
	if listFields[leaf] {
		return patchListValue(cur, leaf, op)
	}
	if op.Op == "remove" {
		if op.Value != nil {
			if list, ok := cur[leaf].([]any); ok {
				cur[leaf] = removeItem(list, *op.Value)
				return nil
			}
		}
		delete(cur, leaf)
		return nil
	}
	if list, ok := cur[leaf].([]any); ok && op.Op == "add" {
		cur[leaf] = appendUnique(list, *op.Value)
		return nil
	}
	cur[leaf] = coerce(*op.Value, leafType(spec, parts))
	return nil
}

// leafType finds the type of the member a path ends in.
func leafType(spec patchSpec, parts []string) string {
	leaf := parts[len(parts)-1]
	if len(parts) >= 2 {
		if t, ok := spec.MapTypes[parts[len(parts)-2]]; ok {
			return t
		}
	}
	return spec.Types[leaf]
}

// patchList handles a path that names a list item: /binaryMediaTypes/image~1png.
func patchList(parent doc, list, item string, op patchOp) error {
	cur, _ := parent[list].([]any)
	switch op.Op {
	case "add", "replace":
		parent[list] = appendUnique(cur, item)
	case "remove":
		parent[list] = removeItem(cur, item)
	}
	return nil
}

// patchListValue handles a path that names the list, with the item as value.
func patchListValue(parent doc, list string, op patchOp) error {
	cur, _ := parent[list].([]any)
	switch op.Op {
	case "add":
		parent[list] = appendUnique(cur, *op.Value)
	case "replace":
		parent[list] = []any{*op.Value}
	case "remove":
		if op.Value == nil {
			parent[list] = []any{}
		} else {
			parent[list] = removeItem(cur, *op.Value)
		}
	}
	return nil
}

func appendUnique(list []any, item string) []any {
	for _, x := range list {
		if x == item {
			return list
		}
	}
	return append(list, item)
}

func removeItem(list []any, item string) []any {
	out := make([]any, 0, len(list))
	for _, x := range list {
		if x != item {
			out = append(out, x)
		}
	}
	return out
}

func coerce(value, kind string) any {
	switch kind {
	case "bool":
		if b, err := strconv.ParseBool(value); err == nil {
			return b
		}
	case "int":
		if n, err := strconv.ParseInt(value, 10, 64); err == nil {
			return float64(n)
		}
	case "float":
		if f, err := strconv.ParseFloat(value, 64); err == nil {
			return f
		}
	}
	return value
}

// patchOps reads the patchOperations member of an UpdateX input.
func patchOps(in doc) ([]patchOp, error) {
	raw, _ := in["patchOperations"].([]any)
	ops := make([]patchOp, 0, len(raw))
	for _, r := range raw {
		m, ok := r.(map[string]any)
		if !ok {
			return nil, badRequest("Invalid patch operation: expected an object.")
		}
		op := patchOp{Op: str(m, "op"), Path: str(m, "path"), From: str(m, "from")}
		if v, ok := m["value"]; ok && v != nil {
			s := fmt.Sprint(v)
			op.Value = &s
		}
		ops = append(ops, op)
	}
	return ops, nil
}
