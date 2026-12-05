package apigateway

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strings"
	"unicode/utf8"
)

// schemaResolver finds the schema a $ref names: "#/definitions/Pet" inside the
// document being checked, or a model of the API by its URL or name.
type schemaResolver func(ref string) (any, bool)

// validateSchema checks value against a JSON Schema (draft 4) and returns
// the first problem. It covers type, enum, properties, required,
// additionalProperties, items, minItems, maxItems, uniqueItems, minimum,
// maximum (with the exclusive forms), multipleOf, minLength, maxLength,
// pattern, allOf, anyOf, oneOf, not and $ref, which is what API Gateway
// request models use.
func validateSchema(schema, value any, root any, resolve schemaResolver) error {
	return validateAt(schema, value, "$", root, resolve, 0)
}

func validateAt(schema, value any, at string, root any, resolve schemaResolver, depth int) error {
	s, ok := schema.(map[string]any)
	if !ok {
		return nil // true-like: no constraints
	}
	if depth > 64 {
		return fmt.Errorf("%s: the schema nests too deeply", at)
	}
	fail := func(format string, args ...any) error {
		return fmt.Errorf("%s: "+format, append([]any{at}, args...)...)
	}
	if ref, ok := s["$ref"].(string); ok {
		target, found := lookupRef(ref, root, resolve)
		if !found {
			return fail("the schema refers to %s, which isn't defined", ref)
		}
		return validateAt(target, value, at, root, resolve, depth+1)
	}
	if t, ok := s["type"]; ok {
		types := []string{}
		switch t := t.(type) {
		case string:
			types = []string{t}
		case []any:
			for _, x := range t {
				if str, ok := x.(string); ok {
					types = append(types, str)
				}
			}
		}
		matched := false
		for _, want := range types {
			if isType(value, want) {
				matched = true
			}
		}
		if len(types) > 0 && !matched {
			return fail("expected %s, found %s", strings.Join(types, " or "), typeName(value))
		}
	}
	if enum, ok := s["enum"].([]any); ok {
		found := false
		for _, e := range enum {
			if jsonEqual(e, value) {
				found = true
			}
		}
		if !found {
			return fail("%s isn't one of the allowed values", jsonText(value))
		}
	}
	for _, kw := range []string{"allOf", "anyOf", "oneOf"} {
		subs, ok := s[kw].([]any)
		if !ok {
			continue
		}
		passed := 0
		var first error
		for _, sub := range subs {
			if err := validateAt(sub, value, at, root, resolve, depth+1); err == nil {
				passed++
			} else if first == nil {
				first = err
			}
		}
		switch kw {
		case "allOf":
			if passed != len(subs) {
				return first
			}
		case "anyOf":
			if passed == 0 && len(subs) > 0 {
				return fail("doesn't match any of the allowed schemas")
			}
		case "oneOf":
			if passed != 1 {
				return fail("matches %d of the oneOf schemas, not exactly one", passed)
			}
		}
	}
	if not, ok := s["not"]; ok {
		if validateAt(not, value, at, root, resolve, depth+1) == nil {
			return fail("matches a schema it must not match")
		}
	}
	switch v := value.(type) {
	case map[string]any:
		for _, name := range strList(s, "required") {
			if _, ok := v[name]; !ok {
				return fail("the required property %q is missing", name)
			}
		}
		props := obj(s, "properties")
		for _, name := range sortedKeys(v) {
			if sub, ok := props[name]; ok {
				if err := validateAt(sub, v[name], at+"."+name, root, resolve, depth+1); err != nil {
					return err
				}
				continue
			}
			matchedPattern := false
			for pattern, sub := range obj(s, "patternProperties") {
				if re, err := regexp.Compile(pattern); err == nil && re.MatchString(name) {
					matchedPattern = true
					if err := validateAt(sub, v[name], at+"."+name, root, resolve, depth+1); err != nil {
						return err
					}
				}
			}
			if matchedPattern {
				continue
			}
			switch extra := s["additionalProperties"].(type) {
			case bool:
				if !extra {
					return fail("the property %q isn't allowed", name)
				}
			case map[string]any:
				if err := validateAt(extra, v[name], at+"."+name, root, resolve, depth+1); err != nil {
					return err
				}
			}
		}
		if n := num(s, "minProperties"); n > 0 && float64(len(v)) < n {
			return fail("has fewer than %g properties", n)
		}
		if _, ok := s["maxProperties"]; ok && float64(len(v)) > num(s, "maxProperties") {
			return fail("has more than %g properties", num(s, "maxProperties"))
		}
	case []any:
		if n := num(s, "minItems"); n > 0 && float64(len(v)) < n {
			return fail("has fewer than %g items", n)
		}
		if _, ok := s["maxItems"]; ok && float64(len(v)) > num(s, "maxItems") {
			return fail("has more than %g items", num(s, "maxItems"))
		}
		if boolean(s, "uniqueItems") {
			for i := range v {
				for j := i + 1; j < len(v); j++ {
					if jsonEqual(v[i], v[j]) {
						return fail("items %d and %d are equal", i, j)
					}
				}
			}
		}
		switch items := s["items"].(type) {
		case map[string]any:
			for i, it := range v {
				if err := validateAt(items, it, fmt.Sprintf("%s[%d]", at, i), root, resolve, depth+1); err != nil {
					return err
				}
			}
		case []any:
			for i, it := range v {
				if i < len(items) {
					if err := validateAt(items[i], it, fmt.Sprintf("%s[%d]", at, i), root, resolve, depth+1); err != nil {
						return err
					}
				}
			}
		}
	case string:
		n := float64(utf8.RuneCountInString(v))
		if _, ok := s["minLength"]; ok && n < num(s, "minLength") {
			return fail("is shorter than %g characters", num(s, "minLength"))
		}
		if _, ok := s["maxLength"]; ok && n > num(s, "maxLength") {
			return fail("is longer than %g characters", num(s, "maxLength"))
		}
		if pattern := str(s, "pattern"); pattern != "" {
			re, err := regexp.Compile(pattern)
			if err != nil {
				return fail("the schema's pattern %q isn't valid: %v", pattern, err)
			}
			if !re.MatchString(v) {
				return fail("%q doesn't match the pattern %q", v, pattern)
			}
		}
	case float64:
		if _, ok := s["minimum"]; ok {
			if v < num(s, "minimum") || boolean(s, "exclusiveMinimum") && v == num(s, "minimum") {
				return fail("%g is below the minimum %g", v, num(s, "minimum"))
			}
		}
		if _, ok := s["maximum"]; ok {
			if v > num(s, "maximum") || boolean(s, "exclusiveMaximum") && v == num(s, "maximum") {
				return fail("%g is above the maximum %g", v, num(s, "maximum"))
			}
		}
		if m := num(s, "multipleOf"); m > 0 && math.Mod(v, m) != 0 {
			return fail("%g isn't a multiple of %g", v, m)
		}
	}
	return nil
}

func lookupRef(ref string, root any, resolve schemaResolver) (any, bool) {
	if strings.HasPrefix(ref, "#") {
		cur := root
		for _, part := range strings.Split(strings.TrimPrefix(strings.TrimPrefix(ref, "#"), "/"), "/") {
			if part == "" {
				continue
			}
			part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
			m, ok := cur.(map[string]any)
			if !ok {
				return nil, false
			}
			if cur, ok = m[part]; !ok {
				return nil, false
			}
		}
		return cur, true
	}
	if resolve != nil {
		return resolve(ref)
	}
	return nil, false
}

func isType(v any, t string) bool {
	switch t {
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "null":
		return v == nil
	case "number":
		_, ok := v.(float64)
		return ok
	case "integer":
		f, ok := v.(float64)
		return ok && f == math.Trunc(f)
	}
	return false
}

func typeName(v any) string {
	switch v := v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	case float64:
		if v == math.Trunc(v) {
			return "integer"
		}
	}
	return "number"
}

func jsonEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func jsonText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
