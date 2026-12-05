package vertexai

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

// schemaExample bounds recursive expansion and validates the generated example.
func schemaExample(schema object) (any, error) {
	data, err := json.Marshal(providerSchema(schema))
	if err != nil {
		return nil, err
	}
	var constraint jsonschema.Schema
	if err := json.Unmarshal(data, &constraint); err != nil {
		return nil, fmt.Errorf("invalid schema: %w", err)
	}
	resolved, err := constraint.Resolve(nil)
	if err != nil {
		return nil, fmt.Errorf("invalid schema: %w", err)
	}
	generator := exampleGenerator{root: schema, budget: 65536}
	value := generator.value(schema, 0)
	if generator.budget < 0 {
		return nil, fmt.Errorf("schema example exceeds the stub size limit")
	}
	if err := resolved.Validate(value); err != nil {
		return nil, fmt.Errorf("cannot generate an example for this schema: %w", err)
	}
	return value, nil
}

type exampleGenerator struct {
	root   object
	budget int
}

func (g *exampleGenerator) value(schema object, depth int) any {
	g.budget--
	if depth > 128 || g.budget < 0 {
		g.budget = -1
		return nil
	}
	if ref := str(schema["$ref"]); strings.HasPrefix(ref, "#/") {
		target := g.root
		for _, name := range strings.Split(ref[2:], "/") {
			target = obj(target[strings.NewReplacer("~1", "/", "~0", "~").Replace(name)])
		}
		return g.value(target, depth+1)
	}
	if v, ok := schema["const"]; ok {
		return v
	}
	if choices := list(schema["enum"]); len(choices) > 0 {
		return choices[0]
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		if choices := list(schema[key]); len(choices) > 0 {
			return g.value(obj(choices[0]), depth+1)
		}
	}
	kind := str(schema["type"])
	if choices := list(schema["type"]); len(choices) > 0 {
		kind = str(choices[0])
	}
	if kind == "" && schema["properties"] != nil {
		kind = "object"
	}
	switch strings.ToLower(kind) {
	case "object":
		value := object{}
		properties := obj(schema["properties"])
		for _, key := range list(schema["required"]) {
			name := str(key)
			child := obj(properties[name])
			if child == nil {
				child = obj(schema["additionalProperties"])
			}
			value[name] = g.value(child, depth+1)
		}
		for _, key := range sortedKeys(properties) {
			if len(value) >= schemaSize(schema["minProperties"]) || g.budget < 0 {
				break
			}
			if _, exists := value[key]; !exists {
				value[key] = g.value(obj(properties[key]), depth+1)
			}
		}
		return value
	case "array":
		count := schemaSize(schema["minItems"])
		if count > g.budget {
			g.budget = -1
			return nil
		}
		items := make([]any, count)
		for i := range items {
			if g.budget < 0 {
				break
			}
			items[i] = g.value(obj(schema["items"]), depth+1)
		}
		return items
	case "number", "integer":
		v := number(schema["minimum"])
		if schema["minimum"] == nil {
			v = min(0, number(schema["maximum"]))
		}
		if kind == "integer" || kind == "INTEGER" {
			v = math.Ceil(v)
		}
		return v
	case "boolean":
		return false
	case "null", "":
		return nil
	case "string":
		switch str(schema["format"]) {
		case "date":
			return "1970-01-01"
		case "date-time":
			return "1970-01-01T00:00:00Z"
		case "uuid":
			return "00000000-0000-4000-8000-000000000000"
		case "email":
			return "a@example.com"
		}
		length := schemaSize(schema["minLength"])
		g.budget -= length
		if g.budget < 0 {
			return nil
		}
		if pattern := str(schema["pattern"]); pattern != "" {
			if re, err := regexp.Compile(pattern); err == nil {
				for _, candidate := range []string{strings.Repeat("a", length), strings.Repeat("0", max(1, length))} {
					if re.MatchString(candidate) {
						return candidate
					}
				}
			}
		}
		return strings.Repeat("a", length)
	default:
		return nil
	}
}

func schemaSize(v any) int {
	if value := str(v); value != "" {
		var n float64
		_ = json.Unmarshal([]byte(value), &n)
		v = n
	}
	return int(min(65537, max(0, number(v))))
}
