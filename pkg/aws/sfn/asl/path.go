// Package asl implements the JSONPath dialect of Amazon States Language.
package asl

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/ohler55/ojg/jp"
)

type Object = map[string]any

// splitPath separates the ASL context and variable roots from the JSONPath.
func splitPath(path string) (string, jp.Expr, error) {
	if !strings.HasPrefix(path, "$") {
		return "", nil, fmt.Errorf("invalid JSONPath %q", path)
	}
	pos := strings.IndexAny(path, ".[")
	if pos < 0 {
		pos = len(path)
	}
	root := path[:pos]
	if root != "$" && root != "$$" && !validVariable(root[1:]) {
		return "", nil, fmt.Errorf("invalid JSONPath root %q", root)
	}
	expr, err := jp.ParseString("$" + path[pos:])
	return root, expr, err
}

type Env struct {
	Input   any
	Context Object
	Vars    Object
	Random  func() float64
	UUID    func() string
}

func (e Env) Lookup(path string) (any, bool) {
	root, expr, err := splitPath(path)
	if err != nil {
		return nil, false
	}
	var value any
	switch root {
	case "$":
		value = e.Input
	case "$$":
		value = e.Context
	default:
		var ok bool
		value, ok = e.Vars[root[1:]]
		if !ok {
			return nil, false
		}
	}
	if len(expr) == 1 {
		return value, true
	}
	if expr.Normal() {
		return expr.FirstFound(value)
	}
	found := expr.Get(value)
	if found == nil {
		found = []any{}
	}
	return found, true
}

// Filter applies InputPath or OutputPath, including the null form.
func (e Env) Filter(fields Object, field string) (any, error) {
	path, ok := fields[field]
	if !ok {
		return e.Input, nil
	}
	if path == nil {
		return Object{}, nil
	}
	if expression, ok := path.(string); ok {
		if value, found := e.Lookup(expression); found {
			return value, nil
		}
	}
	return nil, fmt.Errorf("%s %v could not be applied", field, path)
}

// Merge applies ResultPath to the raw state input. Copy each ancestor of the
// updated node to keep shared inputs and values immutable.
func Merge(input, result any, fields Object) (any, error) {
	path, exists := fields["ResultPath"]
	if !exists {
		return result, nil
	}
	if path == nil {
		return input, nil
	}
	expression, _ := path.(string)
	root, parts, err := splitPath(expression)
	if err != nil || root != "$" || !parts.Normal() {
		return nil, fmt.Errorf("invalid ResultPath %q", expression)
	}
	return insert(input, result, parts[1:])
}

func insert(input, result any, parts jp.Expr) (any, error) {
	if len(parts) == 0 {
		return result, nil
	}
	switch part := parts[0].(type) {
	case jp.Nth:
		values, ok := input.([]any)
		index := int(part)
		if index < 0 {
			index += len(values)
		}
		if !ok || index < 0 || index >= len(values) {
			return nil, fmt.Errorf("ResultPath array index %d is unavailable", part)
		}
		values = slices.Clone(values)
		value, err := insert(values[index], result, parts[1:])
		values[index] = value
		return values, err
	case jp.Child:
		key := string(part)
		object, ok := input.(Object)
		if !ok {
			return nil, fmt.Errorf("ResultPath cannot write %q into %T", key, input)
		}
		object = maps.Clone(object)
		child, exists := object[key]
		if !exists {
			child = Object{}
		}
		value, err := insert(child, result, parts[1:])
		object[key] = value
		return object, err
	default:
		return nil, fmt.Errorf("ResultPath must be a reference path")
	}
}

func String(fields Object, key string) string { value, _ := fields[key].(string); return value }
func Number(value any) float64                { number, _ := value.(float64); return number }
func Objects(value any) []Object {
	values, _ := value.([]any)
	objects := make([]Object, len(values))
	for i, value := range values {
		objects[i], _ = value.(Object)
	}
	return objects
}
